package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
	"go.kenn.io/kata/pkg/client/generated"
)

func prepareCloseTranscript(ctx context.Context, cmd *cobra.Command, baseURL string, pid int64, issue resolvedIssueRef, includeDeleted bool) (*transcript.Transcript, *api.TranscriptSelection, bool) {
	cfg, ref := discoverTranscript(cmd)
	if ref == nil {
		return nil, nil, false
	}
	target := cfg.Target(issue.ProjectName)
	var selection *api.TranscriptSelection
	unconfigured := false
	if len(cfg.Project) > 0 {
		hydrated, err := hydrateRefWithQualified(ctx, baseURL, pid, issue, includeDeleted)
		if err != nil {
			record := cfg.ForceEnabled()
			if record {
				warnTranscript(cmd, "project unavailable; a new close can record only the session identifier")
			} else {
				warnTranscript(cmd, "project unavailable; a new close will omit the transcript")
			}
			return ref, &api.TranscriptSelection{Record: record}, false
		}
		_, configured := cfg.Project[hydrated.ProjectName]
		unconfigured = !configured
		target = cfg.Target(hydrated.ProjectName)
		selection = &api.TranscriptSelection{ProjectID: hydrated.CurrentProjectID, Record: *target.Mode != config.CloseTranscriptOff}
	}
	if target.AgentsViewURL != "" && (selection == nil || selection.Record) {
		link, err := ref.Link(target.AgentsViewURL)
		if err != nil {
			warnTranscript(cmd, "AgentsView URL invalid; attaching the session identifier only")
		} else {
			ref.URL = link
		}
	}
	return ref, selection, unconfigured
}

func warnTranscript(cmd *cobra.Command, message string) {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), cmd.Name()+": transcript: "+message)
}

func discoverTranscript(cmd *cobra.Command) (config.CloseTranscriptConfig, *transcript.Transcript) {
	cfg, err := config.ReadCloseTranscriptConfig()
	if err != nil {
		warnTranscript(cmd, fmt.Sprintf("configuration unavailable (%v); skipping attachment", err))
		return cfg, nil
	}
	if !cfg.AnyEnabled() {
		return cfg, nil
	}
	return cfg, closeTranscript(cmd, cfg)
}

// Create and comment retries exclude the session from their fingerprint.
// Only send a session that the destination project may record.
func prepareEventTranscript(ctx context.Context, cmd *cobra.Command, project *projectMutation, issue *resolvedIssueRef, cfg config.CloseTranscriptConfig, ref *transcript.Transcript) (*generated.Transcript, *int64, error) {
	if ref == nil {
		return nil, nil, nil
	}
	a := project.api
	target := cfg.Target(project.name)
	var projectID *int64
	if issue != nil && len(cfg.Project) > 0 {
		current, err := hydrateRefWithQualified(ctx, a.baseURL, project.id, *issue, false)
		if err != nil || current.CurrentProjectID == 0 || current.ProjectName == "" {
			if !cfg.ForceEnabled() {
				warnTranscript(cmd, "project unavailable; skipping attachment")
				return nil, nil, nil
			}
			warnTranscript(cmd, "project unavailable; omitting the AgentsView URL")
			target.AgentsViewURL = ""
		} else {
			target = cfg.Target(current.ProjectName)
			projectID = &current.CurrentProjectID
		}
	}
	if *target.Mode == config.CloseTranscriptOff {
		if projectID == nil {
			return nil, nil, nil
		}
		if err := requireDaemonAPIVersion(ctx, a.client, a.baseURL, transcript.EventAPIVersion, cmd.Name()+" transcript"); err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if tooOld, ok := errors.AsType[*cliError](err); !ok || tooOld.Code != "daemon_api_too_old" {
				warnTranscript(cmd, "daemon availability check failed; skipping project guard")
			}
			return nil, nil, nil
		}
		return nil, projectID, nil
	}
	if err := requireDaemonAPIVersion(ctx, a.client, a.baseURL, transcript.EventAPIVersion, cmd.Name()+" transcript"); err != nil {
		tooOld, ok := errors.AsType[*cliError](err)
		if !ok || tooOld.Code != "daemon_api_too_old" {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			warnTranscript(cmd, "daemon availability check failed; skipping attachment")
			return nil, nil, nil
		}
		warnTranscript(cmd, tooOld.Message+"; skipping attachment")
		return nil, nil, nil
	}
	session := &generated.Transcript{Agent: generated.TranscriptAgent(ref.Agent), SessionID: ref.SessionID}
	if target.AgentsViewURL != "" {
		link, err := ref.Link(target.AgentsViewURL)
		if err != nil {
			warnTranscript(cmd, "AgentsView URL invalid; attaching the session identifier only")
		} else {
			session.URL = &link
		}
	}
	return session, projectID, nil
}

func closeTranscript(cmd *cobra.Command, cfg config.CloseTranscriptConfig) *transcript.Transcript {
	agent, id := os.Getenv("KATA_TRANSCRIPT_AGENT"), os.Getenv("KATA_TRANSCRIPT_SESSION_ID")
	var source string
	if agent == "" && id == "" {
		variables := []struct{ agent, name string }{
			{"claude", "CLAUDE_CODE_SESSION_ID"},
			{"codex", "CODEX_THREAD_ID"},
			{"codex", "CODEX_SESSION_ID"},
		}
		for configuredAgent, name := range cfg.SessionIDEnv {
			variables = append(variables, struct{ agent, name string }{configuredAgent, name})
		}
		for _, variable := range variables {
			value := os.Getenv(variable.name)
			if value == "" {
				continue
			}
			if id != "" && (agent != variable.agent || id != value) {
				warnTranscript(cmd, "ambiguous current session; skipping attachment")
				return nil
			}
			if id == "" {
				agent, id = variable.agent, value
				source = variable.name
			}
		}
	}
	if !cfg.AnyOn() && agent == "" && id == "" {
		return nil
	}
	ref := &transcript.Transcript{Agent: agent, SessionID: id}
	if err := ref.Validate(); err != nil {
		if source != "" {
			warnTranscript(cmd, fmt.Sprintf("current session from %s invalid; skipping attachment", source))
		} else {
			warnTranscript(cmd, "current session unavailable or invalid; skipping attachment")
		}
		return nil
	}
	return ref
}

// dropUnsupportedTranscript keeps provenance optional when a daemon predates
// the supplied transcript shape.
func dropUnsupportedTranscript(
	ctx context.Context, cmd *cobra.Command, client *http.Client, baseURL string, body map[string]any, unconfigured bool,
) error {
	ref, ok := body["transcript"].(*transcript.Transcript)
	if !ok || ref == nil {
		return nil
	}
	required := apiVersionOtherAgentCloseTranscript
	if ref.Agent == "claude" || ref.Agent == "codex" {
		required = apiVersionCloseTranscript
	}
	if body["transcript_selection"] != nil {
		err := requireDaemonAPIVersion(ctx, client, baseURL, apiVersionTranscriptSelection, "close transcript")
		if err == nil {
			return nil
		}
		tooOld, ok := errors.AsType[*cliError](err)
		if !ok || tooOld.Code != "daemon_api_too_old" {
			return err
		}
		if !unconfigured || !body["transcript_selection"].(*api.TranscriptSelection).Record {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+tooOld.Message+"; skipping attachment")
			delete(body, "transcript")
			delete(body, "transcript_selection")
			return nil
		}
		delete(body, "transcript_selection")
	}
	err := requireDaemonAPIVersion(ctx, client, baseURL, required, "close transcript")
	if err == nil {
		return nil
	}
	tooOld, ok := errors.AsType[*cliError](err)
	if !ok || tooOld.Code != "daemon_api_too_old" {
		return err
	}
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+tooOld.Message+"; skipping attachment")
	delete(body, "transcript")
	delete(body, "transcript_selection")
	return nil
}
