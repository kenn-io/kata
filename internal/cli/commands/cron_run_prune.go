package commands

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/timeparse"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func parseCronPruneAge(value string) (time.Duration, error) {
	age, err := timeparse.Duration(value)
	// Prune accepts whole days, while digest also accepts fractional days.
	if days, ok := strings.CutSuffix(value, "d"); ok && err == nil {
		_, err = strconv.ParseUint(days, 10, 64)
	}
	if err != nil || age < 24*time.Hour {
		return 0, cronCLIValidation("--older-than must be at least 24h; use a duration such as 720h or whole days such as 30d")
	}
	return age, nil
}

func newCronRunPruneCmd() *cobra.Command {
	var olderThan, job, workflow, confirm string
	var keep, limit int64
	var force bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "preview or remove old terminal run evidence on the owning hub",
		Long: `Preview one batch of old terminal runs.
Each job or workflow keeps its newest --keep runs across all statuses;
running runs and recently updated runs are always retained. Export history first.
Each nonempty deletion resets browser streams and federation replicas.
Counts describe this batch. Preview each batch before deleting it.`,
		Example: "  kata cron run prune --older-than 30d --keep 10\n  kata cron run prune --older-than 30d --force --confirm 'PRUNE example-project cron runs' --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			age, err := parseCronPruneAge(olderThan)
			if err != nil {
				return err
			}
			if keep < 1 || keep > 1000 || limit < 1 || limit > 20000 {
				return cronCLIValidation("--keep must be 1..1000 and --limit must be 1..20000")
			}
			if cmd.Flags().Changed("job") || job != "" {
				if job, err = normalizedCronCLIUID(job); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("workflow") || workflow != "" {
				if workflow, err = normalizedCronCLIUID(workflow); err != nil {
					return err
				}
			}
			a, err := cli.DialDaemon(cmd.Context())
			if err != nil {
				return err
			}
			project, err := resolveCronProject(cmd, a, force)
			if err != nil {
				return err
			}
			if force {
				expected := "PRUNE " + project.Name + " cron runs"
				confirm, err = cli.ResolveConfirm(cmd, confirm, expected, "Type "+expected+" to remove run evidence: ")
				if err != nil {
					return err
				}
			}
			actor, _ := cli.ResolveActor(cmd.Context(), cli.Flags.As, nil)
			// Pruning can run for up to 30 seconds.
			httpClient, err := cli.LongRunningClientForResolved(cmd.Context(), a.Resolved)
			if err != nil {
				return err
			}
			client, err := kataclient.NewWithHTTPClient(a.BaseURL, httpClient)
			if err != nil {
				return err
			}
			dryRun := !force
			response, err := client.PruneCronRunsWithResponse(cmd.Context(), &generated.PruneCronRunsRequestOptions{
				PathParams: &generated.PruneCronRunsPath{ProjectID: project.ID},
				Header:     &generated.PruneCronRunsHeaders{XKataConfirm: &confirm},
				Body: &generated.PruneCronRunsBody{
					Actor:       &actor,
					Before:      time.Now().Add(-age).UTC(),
					Keep:        &keep,
					Limit:       &limit,
					JobUID:      cli.OptionalString(job),
					WorkflowUID: cli.OptionalString(workflow),
					DryRun:      &dryRun,
				},
			})
			if response == nil {
				return cli.ExternalCLITransportError(response, err)
			}
			raw, err := cli.CronCLIResponse(response.StatusCode, response.Body, err)
			if err != nil {
				return err
			}
			var result db.CronRunPruneResult
			if err := json.Unmarshal(raw, &result); err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON || cli.CurrentOutputMode() == cli.OutputAgent {
				return cli.EmitJSON(cmd.OutOrStdout(), result)
			}
			if cli.Flags.Quiet {
				return nil
			}
			return renderCronRunPrune(cmd.OutOrStdout(), result)
		},
	}
	cmd.Flags().StringVar(&olderThan, "older-than", "", "minimum age, e.g. 30d or 720h (at least 24h)")
	_ = cmd.MarkFlagRequired("older-than")
	cmd.Flags().Int64Var(&keep, "keep", 10, "newest runs to retain per job or workflow (1..1000)")
	cmd.Flags().Int64Var(&limit, "limit", 5000, "maximum runs in this batch (1..20000)")
	cmd.Flags().StringVar(&job, "job", "", "select one job UID")
	cmd.Flags().StringVar(&workflow, "workflow", "", "select one workflow UID")
	cmd.MarkFlagsMutuallyExclusive("job", "workflow")
	cmd.Flags().BoolVar(&force, "force", false, "delete the selected batch instead of previewing")
	cmd.Flags().StringVar(&confirm, "confirm", "", "exact confirmation: PRUNE <project> cron runs")
	return cmd
}

func renderCronRunPrune(out io.Writer, result db.CronRunPruneResult) error {
	verb := "Pruned"
	if result.DryRun {
		verb = "Would prune"
	}
	if _, err := fmt.Fprintf(out, "%s %d runs (%d retained) and %d observation events (more: %t).\n", verb, result.Pruned, result.Retained, result.EventsDeleted, result.More); err != nil {
		return err
	}
	if result.ReplicasWillRebuild {
		if _, err := fmt.Fprintln(out, "Replicas will rebuild."); err != nil {
			return err
		}
	}
	if len(result.Groups) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "KIND\tUID\tNAME\tPRUNED\tRETAINED\tSUCCEEDED\tFAILED\tCANCELLED\tUNKNOWN\tSKIPPED\tOLDEST\tNEWEST"); err != nil {
		return err
	}
	for _, group := range result.Groups {
		var kind, id string
		switch {
		case group.JobUID != nil:
			kind, id = "job", *group.JobUID
		case group.WorkflowUID != nil:
			kind, id = "workflow", *group.WorkflowUID
		default:
			continue
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n",
			kind,
			textsafe.Line(id),
			textsafe.Line(group.Name),
			group.Pruned,
			group.Retained,
			group.Counts["succeeded"],
			group.Counts["failed"],
			group.Counts["cancelled"],
			group.Counts["unknown"],
			group.Counts["skipped"],
			group.OldestCreatedAt.UTC().Format(time.RFC3339Nano),
			group.NewestCreatedAt.UTC().Format(time.RFC3339Nano),
		); err != nil {
			return err
		}
	}
	return w.Flush()
}
