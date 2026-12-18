package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
)

// pushClosedTranscript uploads the session a successful close recorded with
// `agentsview push` to the project's AgentsView. It reads
// the session from the close response, so a close that recorded none (a dry
// run, a rejected close, missing context, or an older daemon) never uploads.
// A failed push leaves the recorded link and never fails the close.
// AgentsView bounds the upload itself.
func pushClosedTranscript(ctx context.Context, cmd *cobra.Command, target *config.CloseTranscriptTarget, response []byte) {
	if target == nil {
		return
	}
	ref := recordedCloseTranscript(response)
	if ref == nil {
		return
	}
	report := func(message string) { _, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: transcript: "+message) }
	if ref.URL == "" {
		report("AgentsView push skipped (the close recorded no session link); only the session identifier is recorded")
		return
	}
	// A keyed retry replays the original link. Push only where that link
	// points at this entry's AgentsView, so its token never reaches another.
	if link, err := ref.Link(target.AgentsViewURL); err != nil || link != ref.URL {
		report("AgentsView push skipped (the recorded link names another AgentsView); only the session link is recorded")
		return
	}
	path, err := exec.LookPath("agentsview")
	if err != nil {
		report("AgentsView push skipped (agentsview is not on PATH); only the session link is recorded")
		return
	}
	args := []string{"push", ref.ArchiveID(), "--agent", ref.Agent, "--to", target.AgentsViewURL}
	if target.PushTokenFile != "" {
		args = append(args, "--token-file", target.PushTokenFile)
	}
	var stderr bytes.Buffer
	push := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: agentsview from PATH with Kata-built arguments; no shell.
	push.Stderr = &stderr
	if err := push.Run(); err != nil {
		reason, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if reason == "" {
			reason = err.Error()
		}
		report(fmt.Sprintf("AgentsView push failed (%s); only the session link is recorded", reason))
		return
	}
	report("pushed the session to AgentsView")
}

// recordedCloseTranscript reads the transcript stored on the close event; a
// keyed retry reports the original event.
func recordedCloseTranscript(response []byte) *transcript.Transcript {
	var receipt api.MutationResponse
	if json.Unmarshal(response, &receipt.Body) != nil {
		return nil
	}
	event := receipt.Body.OriginalEvent
	if event == nil {
		event = receipt.Body.Event
	}
	if event == nil || event.Type != "issue.closed" {
		return nil
	}
	var payload struct {
		Transcript *transcript.Transcript `json:"transcript"`
	}
	if json.Unmarshal([]byte(event.Payload), &payload) != nil || payload.Transcript == nil || payload.Transcript.Validate() != nil {
		return nil
	}
	return payload.Transcript
}
