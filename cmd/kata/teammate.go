package main

import (
	"context"
	"os"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/hooks"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/internal/teammate/selection"
	"go.kenn.io/kata/internal/transcript"
)

type teammateResolutionKey struct{}
type teammateResolution struct {
	handle string
	err    error
}

// Multiple session IDs can identify the same harness. Only transcript
// attachment needs to select a particular session.
func inferredHarness() string {
	if os.Getenv("PI_SESSION_ID") != "" {
		return ""
	}
	var harness string
	for _, variable := range transcript.NativeSessionVariables {
		id := os.Getenv(variable.Name)
		if id == "" {
			continue
		}
		session := transcript.Transcript{Agent: variable.Agent, SessionID: id}
		if session.Validate() != nil || (harness != "" && harness != variable.Agent) {
			return ""
		}
		harness = variable.Agent
	}
	return harness
}

func inferenceAllowed(cmd *cobra.Command) bool {
	if os.Getenv(hooks.HookVersionEnv) != "" || isAgentFacingCommand(cmd) {
		return false
	}
	for cmd.HasParent() && cmd.Parent().HasParent() {
		cmd = cmd.Parent()
	}
	switch cmd.Name() {
	case "daemon", "tui":
		return false
	}
	return true
}

// resolveTeammate returns only the explicit handle for addressing and body
// fields. An inferred harness belongs solely to the request's display history.
func resolveTeammate(cmd *cobra.Command) (string, error) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if cached, ok := ctx.Value(teammateResolutionKey{}).(teammateResolution); ok {
		return cached.handle, cached.err
	}
	var override *string
	if cmd.Flags().Changed("teammate") {
		value, _ := cmd.Flags().GetString("teammate")
		override = &value
	}
	fallback, present := os.LookupEnv("KATA_TEAMMATE")
	value, err := teammate.Resolve(override, fallback)
	if err != nil {
		err = &cliError{Message: err.Error(), Kind: kindValidation, ExitCode: ExitValidation}
	}
	ctx = context.WithValue(ctx, teammateResolutionKey{}, teammateResolution{value, err})
	// Keep invalid defaults in the request so mutation transport rejects them.
	contribution := value
	if override == nil && !present && inferenceAllowed(cmd) {
		contribution = inferredHarness()
	}
	ctx = selection.WithRequest(ctx, contribution)
	cmd.SetContext(ctx)
	return value, err
}

func preflightCommentTeammate(cmd *cobra.Command, handle string) error {
	if handle == "" {
		return nil
	}
	a, err := dialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	return requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, "0.18.0", "comment teammate attribution")
}

// Resolve once before the primary mutation, preserving attribution on retries.
func prepareFollowupComment(cmd *cobra.Command) (string, string, error) {
	body, err := commentFromFlag(cmd)
	if err != nil || body == "" {
		return body, "", err
	}
	handle, err := resolveTeammate(cmd)
	if err != nil {
		return "", "", err
	}
	if err := preflightCommentTeammate(cmd, handle); err != nil {
		return "", "", err
	}
	return body, handle, nil
}
