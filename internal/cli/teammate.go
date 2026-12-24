package cli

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

func inferenceAllowed(cmd *cobra.Command) bool {
	if os.Getenv(hooks.HookVersionEnv) != "" || isAgentFacingCommand(cmd) {
		return false
	}
	for cmd.HasParent() && cmd.Parent().HasParent() {
		cmd = cmd.Parent()
	}
	return cmd.Name() != "tui"
}

// ResolveTeammate returns only the explicit handle for addressing and body fields.
// An inferred harness belongs solely to the request history.
func ResolveTeammate(cmd *cobra.Command) (string, error) {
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
		err = &Error{Message: err.Error(), Kind: KindValidation, ExitCode: ExitValidation}
	}
	ctx = context.WithValue(ctx, teammateResolutionKey{}, teammateResolution{value, err})
	// Keep invalid defaults in the request so mutation transport rejects them.
	contribution := value
	if override == nil && !present && inferenceAllowed(cmd) {
		contribution = transcript.InferHarness(os.Getenv)
	}
	ctx = selection.WithRequest(ctx, contribution)
	cmd.SetContext(ctx)
	return value, err
}

// PreflightCommentTeammate checks that the daemon can record a teammate on a
// comment.
func PreflightCommentTeammate(cmd *cobra.Command, handle string) error {
	if handle == "" {
		return nil
	}
	a, err := DialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	return RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, "0.18.0", "comment teammate attribution")
}

// PrepareFollowupComment reads the comment flags of cmd and its teammate.
// Resolve once before the primary mutation, preserving attribution on retries.
func PrepareFollowupComment(cmd *cobra.Command) (string, string, error) {
	body, err := commentFromFlag(cmd)
	if err != nil || body == "" {
		return body, "", err
	}
	handle, err := ResolveTeammate(cmd)
	if err != nil {
		return "", "", err
	}
	if err := PreflightCommentTeammate(cmd, handle); err != nil {
		return "", "", err
	}
	return body, handle, nil
}
