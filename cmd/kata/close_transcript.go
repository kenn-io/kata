package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
)

func prepareCloseTranscript(ctx context.Context, cmd *cobra.Command, baseURL string, pid int64, issue resolvedIssueRef, includeDeleted bool) client.CloseTranscript {
	cfg, err := config.ReadCloseTranscriptConfig()
	warn := func(message string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+message) }
	if err != nil {
		warn(fmt.Sprintf("configuration unavailable (%v); skipping attachment", err))
		return client.CloseTranscript{}
	}
	if !cfg.AnyEnabled() {
		return client.CloseTranscript{}
	}
	ref := closeTranscript(cmd, cfg)
	if ref == nil {
		return client.CloseTranscript{}
	}
	if len(cfg.Project) > 0 {
		issue, err = hydrateRefWithQualified(ctx, baseURL, pid, issue, includeDeleted)
		if err != nil {
			issue = resolvedIssueRef{}
			if cfg.ForceEnabled() {
				warn("project unavailable; a new close can record only the session identifier")
			} else {
				warn("project unavailable; a new close will omit the transcript")
			}
		}
	}
	candidate, err := client.SelectCloseTranscript(cfg, *ref, issue.CurrentProjectID, issue.ProjectName)
	if err != nil {
		warn("AgentsView URL invalid; attaching the session identifier only")
	}
	return candidate
}

func closeTranscript(cmd *cobra.Command, cfg config.CloseTranscriptConfig) *transcript.Transcript {
	warn := func(message string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+message) }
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
				warn("ambiguous current session; skipping attachment")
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
			warn(fmt.Sprintf("current session from %s invalid; skipping attachment", source))
		} else {
			warn("current session unavailable or invalid; skipping attachment")
		}
		return nil
	}
	return ref
}
