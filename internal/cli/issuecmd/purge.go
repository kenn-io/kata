package issuecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
)

// NewPurgeCmd returns the cobra.Command for `kata purge`.
//
// Spec §3.5 step 5: purge is irreversible and gated by --force plus an
// X-Kata-Confirm header whose value is the exact string "PURGE <ref>". The
// interactive friction is intentionally higher than delete — the prompt
// requires typing the full "PURGE <ref>" string, not just the ref.
func NewPurgeCmd() *cobra.Command {
	var force bool
	var confirm string
	var reason string
	cmd := &cobra.Command{
		Use:   "purge <issue-ref>",
		Short: "irreversibly remove an issue + all its rows",
		Long: `Permanently remove an issue and all its rows. Cannot be undone. Requires
--force and, for non-interactive calls, --confirm "PURGE <qualified-id>";
--reason is optional. Agents: never run without explicit user authorization
for this exact ref.`,
		Example: `  kata purge example-project#abc4 --force --confirm "PURGE example-project#abc4" --reason "user asked to remove leaked secret"`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !force {
				return &cli.Error{
					Message: "purge requires --force; this is irreversible",
					Code:    "validation",
					Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
				}
			}
			ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
			if err != nil {
				return err
			}
			// Resolve to the qualified display form so X-Kata-Confirm
			// works whether the user passed a ULID or a short_id.
			requestedProject := issue.ProjectName
			issue, err = cli.HydrateRefWithQualified(ctx, baseURL, pid, issue, true)
			if err != nil {
				return err
			}
			expected := fmt.Sprintf("PURGE %s", issue.QualifiedID)
			confirm, err = cli.ResolveConfirm(cmd, confirm, expected,
				fmt.Sprintf("Type %q to confirm: ", expected))
			if err != nil {
				return err
			}
			var extra map[string]any
			if reason != "" {
				extra = map[string]any{"reason": reason}
			}
			return runDestructive(ctx, cmd, baseURL, pid, issue.RefForAPI, issue.QualifiedID, requestedProject, "purge", confirm, extra)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "required to perform the purge")
	cmd.Flags().StringVar(&confirm, "confirm", "", `exact confirmation string ("PURGE <qualified-id>")`)
	cmd.Flags().StringVar(&reason, "reason", "", "free-text reason recorded in purge_log.reason")
	return cmd
}
