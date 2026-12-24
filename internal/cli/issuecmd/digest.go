package issuecmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/timeparse"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewDigestCmd builds the `kata digest` command.
func NewDigestCmd() *cobra.Command {
	var (
		sinceStr     string
		untilStr     string
		projectIDArg int64
		allProjects  bool
		actors       []string
	)
	cmd := &cobra.Command{
		Use:   "digest",
		Short: "summarize recent activity by actor",
		Long: `kata digest reads the event stream over a time window and prints a
human-readable changelog grouped by actor. Use --since with a duration
(e.g. 24h, 7d) or an RFC3339 timestamp; --until defaults to now.

By default, digest is scoped to the current workspace's project. Use
--project-id to scope to a specific project, or --all for a
cross-project digest.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if allProjects && strings.TrimSpace(cli.Flags.Workspace) != "" {
				return &cli.Error{Message: "--all and --workspace are mutually exclusive", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if allProjects && projectIDArg != 0 {
				return &cli.Error{
					Message:  "--all and --project-id are mutually exclusive",
					Kind:     cli.KindUsage,
					ExitCode: cli.ExitUsage,
				}
			}
			if strings.TrimSpace(cli.Flags.Project) != "" && (allProjects || projectIDArg != 0) {
				return &cli.Error{
					Message:  "--project cannot be combined with --all or --project-id",
					Kind:     cli.KindUsage,
					ExitCode: cli.ExitUsage,
				}
			}
			if strings.TrimSpace(sinceStr) == "" {
				return &cli.Error{
					Message:  "--since is required (e.g. --since 24h)",
					Kind:     cli.KindUsage,
					ExitCode: cli.ExitUsage,
				}
			}
			now := time.Now().UTC()
			since, err := timeparse.Since(sinceStr, now)
			if err != nil {
				return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			var until time.Time
			if untilStr == "" {
				until = now
			} else {
				until, err = timeparse.Since(untilStr, now)
				if err != nil {
					return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			if !until.After(since) {
				return &cli.Error{
					Message:  "--until must be strictly after --since",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}

			ctx := cmd.Context()
			ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
			if err != nil {
				return err
			}
			client, err := cli.HTTPClientFor(ctx, baseURL)
			if err != nil {
				return err
			}
			for i, actor := range actors {
				actors[i] = strings.TrimSpace(actor)
			}
			bs, err := fetchDigest(ctx, client, baseURL, digestURLOpts{
				ProjectIDArg: projectIDArg,
				AllProjects:  allProjects,
				Since:        since,
				Until:        until,
				Actors:       slices.DeleteFunc(actors, func(actor string) bool { return actor == "" }),
			})
			if err != nil {
				return err
			}

			mode := cli.CurrentOutputMode()
			if mode == cli.OutputJSON {
				var buf bytes.Buffer
				if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
					return err
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
				return err
			}
			if mode == cli.OutputAgent {
				return printDigestAgent(cmd, bs)
			}
			return printDigestHuman(cmd, bs)
		},
	}
	cmd.Flags().StringVar(&sinceStr, "since", "", "window start (duration like 24h or RFC3339)")
	cmd.Flags().StringVar(&untilStr, "until", "", "window end (default: now)")
	cmd.Flags().Int64Var(&projectIDArg, "project-id", 0, "scope to a specific project id")
	cmd.Flags().BoolVar(&allProjects, "all", false, "summarize all projects")
	cmd.Flags().StringArrayVar(&actors, "actor", nil, "limit to one actor (repeat for multiple actors)")
	return cmd
}

type digestURLOpts struct {
	ProjectIDArg int64
	AllProjects  bool
	Since        time.Time
	Until        time.Time
	Actors       []string
}

func fetchDigest(ctx context.Context, client *http.Client, baseURL string, opts digestURLOpts) ([]byte, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return nil, err
	}
	// Keep subsecond precision so the window includes events just emitted.
	since, until := opts.Since.UTC().Format(time.RFC3339Nano), opts.Until.UTC().Format(time.RFC3339Nano)
	if opts.AllProjects {
		response, callErr := apiClient.DigestGlobalWithResponse(ctx, &generated.DigestGlobalRequestOptions{Query: &generated.DigestGlobalQuery{Since: since, Until: &until, Actor: opts.Actors}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return nil, err
		}
		return response.Body, nil
	}
	pid := opts.ProjectIDArg
	if pid == 0 {
		start, err := cli.ResolveStartPath(cli.Flags.Workspace)
		if err != nil {
			return nil, err
		}
		pid, err = cli.ResolveProjectID(ctx, baseURL, start)
		if err != nil {
			return nil, err
		}
	}
	response, callErr := apiClient.DigestProjectWithResponse(ctx, &generated.DigestProjectRequestOptions{PathParams: &generated.DigestProjectPath{ProjectID: pid}, Query: &generated.DigestProjectQuery{Since: since, Until: &until, Actor: opts.Actors}})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return nil, err
	}
	return response.Body, nil
}

func printDigestHuman(cmd *cobra.Command, bs []byte) error {
	var b generated.DigestResponseBody
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	b.Actors = authorname.GroupDigest(b.Actors)
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "digest %s → %s  (%d events)\n",
		b.Since.Format(time.RFC3339), b.Until.Format(time.RFC3339), b.EventCount); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out,
		"  totals: created=%d closed=%d reopened=%d commented=%d unblocked=%d\n",
		b.Totals.Created, b.Totals.Closed, b.Totals.Reopened, b.Totals.Commented, b.Totals.Unblocked); err != nil {
		return err
	}
	if len(b.Actors) == 0 {
		_, err := fmt.Fprintln(out, "  (no activity)")
		return err
	}
	for _, a := range b.Actors {
		if _, err := fmt.Fprintf(out,
			"\n%s — created=%d closed=%d reopened=%d commented=%d unblocked=%d\n",
			textsafe.Line(a.Actor), a.Totals.Created, a.Totals.Closed,
			a.Totals.Reopened, a.Totals.Commented, a.Totals.Unblocked); err != nil {
			return err
		}
		for _, iss := range a.Issues {
			prefix := iss.IssueShortID
			// On cross-project digests, prefix the project name so the
			// reader can disambiguate colliding short_ids.
			if b.ProjectID == 0 && iss.ProjectName != "" {
				prefix = fmt.Sprintf("%s#%s", textsafe.Line(iss.ProjectName), iss.IssueShortID)
			}
			if _, err := fmt.Fprintf(out, "  %-14s %s\n",
				prefix, textsafe.Line(strings.Join(iss.Actions, ", "))); err != nil {
				return err
			}
		}
	}
	return nil
}

func printDigestAgent(cmd *cobra.Command, bs []byte) error {
	var b generated.DigestResponseBody
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	filters := authorname.DigestFilters(b.Actors)
	b.Actors = authorname.GroupDigest(b.Actors)
	count := 0
	for _, a := range b.Actors {
		count += len(a.Issues)
	}
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "OK digest count=%d events=%d since=%s until=%s\n",
		count, b.EventCount,
		cli.AgentValue(b.Since.Format(time.RFC3339)),
		cli.AgentValue(b.Until.Format(time.RFC3339))); err != nil {
		return err
	}
	for _, a := range b.Actors {
		encoded, err := json.Marshal(filters[a.Actor])
		if err != nil {
			return err
		}
		for _, iss := range a.Issues {
			fields := []cli.AgentField{
				cli.AgentRowField("actor", a.Actor),
				cli.AgentRowField("issue", iss.IssueShortID),
				cli.AgentRowListField("actions", iss.Actions),
			}
			if iss.ProjectName != "" {
				fields = append(fields, cli.AgentRowField("project", iss.ProjectName))
			}
			fields = append(fields, cli.AgentRowField("actor_filters", string(encoded)))
			if err := cli.WriteAgentKVRow(out, fields...); err != nil {
				return err
			}
		}
	}
	return nil
}
