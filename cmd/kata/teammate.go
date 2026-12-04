package main

import (
	"os"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/teammate"
)

// resolveTeammate keeps an explicitly empty flag distinct from inheritance.
func resolveTeammate(cmd *cobra.Command) (string, error) {
	var override *string
	if cmd.Flags().Changed("teammate") {
		value, _ := cmd.Flags().GetString("teammate")
		override = &value
	}
	value, err := teammate.Resolve(override, os.Getenv("KATA_TEAMMATE"))
	if err != nil {
		return "", &cliError{Message: err.Error(), Kind: kindValidation, ExitCode: ExitValidation}
	}
	return value, nil
}

func preflightCommentTeammate(a daemonAPI, handle string) error {
	if handle == "" {
		return nil
	}
	return requireDaemonAPIVersion(a.ctx, a.client, a.baseURL, "0.18.0", "comment teammate attribution")
}

// newFollowupComment validates --comment and its teammate once, before the
// primary mutation, so retries keep the same attribution.
func newFollowupComment(cmd *cobra.Command) (followupComment, error) {
	body, err := commentFromFlag(cmd)
	if err != nil || body == "" {
		return followupComment{body: body}, err
	}
	teammate, err := resolveTeammate(cmd)
	return followupComment{body: body, teammate: teammate}, err
}
