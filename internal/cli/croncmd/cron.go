package croncmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/cronread"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	mcpserver "go.kenn.io/kata/internal/mcp"
	"go.kenn.io/kata/internal/timeparse"
	"go.kenn.io/kata/internal/uid"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// Cron commands are finite API clients. The daemon schedules recurring
// issue jobs; external adapters schedule execution and launch processes.
func NewCronCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "cron",
		Short: "manage recurring issues, shared jobs, workflows and run evidence",
		Long: `Store a project's shared job and workflow definitions and record run evidence.
The daemon schedules recurring issue jobs to create child issues and inbox
requests. External adapters schedule other jobs. Before each execution, they
read kata cron capabilities, record a fresh running observation with kata cron
run observe, and wait for admission before launching processes. They report
results on the same run.
Results are JSON; kata cron guide prints Markdown unless --json is set.
A job is configured work: its trigger, action, and execution settings.
A workflow is reusable command or prompt steps with dependencies.
A run is one execution and its reported status and results.
For request bodies, see kata cron job create --help or kata cron workflow create --help.
The full contract is in the Cron reference (docs/reference/cron.md).
Agents: run kata cron guide before writing a job.`,
		Example: `  kata cron capabilities --json
  kata cron job create --file job.json --json
  kata cron job list --json
  kata cron run observe <run-uid> --json-input observation.json --json`,
	}
	for _, resource := range []string{"job", "workflow"} {
		group := &cobra.Command{Use: resource, Short: "manage shared " + resource + " definitions"}
		switch resource {
		case "job":
			group.Short = "manage recurring issue and adapter job definitions"
			group.AddCommand(newCronOperationCmd(resource, "next"))
			group.Long = "Manage shared jobs. Enabled notify jobs with a per-run parent issue are delivered by the owning daemon; other jobs require an external adapter."
		case "workflow":
			group.Long = "Manage reusable command or prompt steps. For issue stages with human approval, see docs/workflows/gated-workflows.md."
		}
		for _, action := range []string{"list", "show", "create", "update", "edit", "delete", "restore", "history", "validate"} {
			group.AddCommand(newCronOperationCmd(resource, action))
		}
		if resource == "job" {
			group.AddCommand(newCronOperationCmd("job", "inputs"), newCronRequestWriteCmd(false), newCronOperationCmd(resource, "pause"), newCronOperationCmd(resource, "resume"))
		}
		command.AddCommand(group)
	}
	runs := &cobra.Command{Use: "run", Short: "list, show and record independent run observations"}
	for _, action := range []string{"list", "show", "observe", "stats"} {
		runs.AddCommand(newCronOperationCmd("run", action))
	}
	runs.AddCommand(newCronReapCmd(), newCronRequestWriteCmd(true), newCronUsageCmd(), newCronRunPruneCmd())
	requests := &cobra.Command{Use: "request", Short: "inspect advisory runtime requests"}
	requests.AddCommand(newCronRequestListCmd())
	command.AddCommand(requests)
	capabilities := newCronOperationCmd("capabilities", "show")
	capabilities.Use = "capabilities"
	capabilities.Short = "show local protocol support and execution policy"
	guide := &cobra.Command{
		Use:   "guide",
		Short: "print the cron authoring guide for this CLI version",
		Long: `Print the cron authoring guide matched to this CLI version, without
contacting a daemon. Default and --agent print Markdown; --json returns
{"guide": "<markdown>"}. MCP clients read the same page through
kata_skills {"name":"cron"}.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := mcpserver.CronGuide()
			if err != nil {
				return err
			}
			if cli.CurrentOutputMode() == cli.OutputJSON {
				return cli.EmitJSON(cmd.OutOrStdout(), map[string]string{"guide": body})
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), body)
			return err
		},
	}
	runtimes := &cobra.Command{Use: "runtime", Short: "report and check adapter status"}
	runtimes.AddCommand(newCronOperationCmd("runtime", "list"), newCronOperationCmd("runtime", "beat"))
	command.AddCommand(runs, runtimes, capabilities, newCronProjectPauseCmd(true), newCronProjectPauseCmd(false), newCronNewUIDCmd(), guide, newCronExportCmd(), newCronImportCmd(), newCronCopyCmd(), cronAccessCmd())
	return command
}

const cronParentIssueRequired = "--parent requires definition.issue of kind per-run"

type cronCLIOptions struct {
	resource, action                            string
	file, identity, expectedEventUID            string
	parent                                      string
	parentIncompatible                          bool
	count                                       int
	why                                         bool
	includeDeleted                              bool
	receipt                                     bool
	discardMissed                               bool
	limit                                       int64
	beforeUID, jobUID, reason                   string
	status                                      []string
	beforeEventUID                              string
	diff                                        bool
	author                                      *cronAuthorOptions
	from                                        string
	workflowUID, since, until, bucket, timezone string
	allProjects                                 bool
	issueUIDs, executorLabels, teammates        []string
	runQuery                                    db.CronRunList
	jobStatuses                                 []string
	// delivery requests the delivery view; only user-facing job show and list
	// set it, so internal reads (next, edit) keep working with older daemons.
	delivery bool
}

func (o cronCLIOptions) mutation() bool {
	return o.action != "list" && o.action != "show" && o.action != "inputs" && o.action != "history" && o.action != "edit" && o.action != "next" && o.action != "stats" && o.action != "validate"
}
func (o cronCLIOptions) definition() bool { return o.resource == "job" || o.resource == "workflow" }
func newCronOperationCmd(resource, action string) *cobra.Command {
	options := cronCLIOptions{resource: resource, action: action, limit: 100}
	takesUID := (resource == "job" || resource == "workflow" || resource == "run" || resource == "runtime") && action != "list" && action != "create" && action != "stats" && action != "validate"
	command := &cobra.Command{Use: action, Short: action + " " + resource, Args: cobra.NoArgs}
	command.Long, command.Example = cronOperationHelp(resource, action)
	if resource == "job" {
		command.Long += "\nEnabled recurring issue jobs create independent children and inbox requests on the owning hub. Other jobs use external adapters."
		if options.mutation() || action == "edit" {
			command.Long += "\nDirect spokes forward native recurring job writes synchronously when push is enabled. Otherwise, run the same command against the project's owning hub with --daemon <hub-name>."
		}
	}
	if resource == "job" && action == "show" {
		command.Flags().BoolVar(&options.why, "why", false, "explain live eligibility and the daemon's last dispatch decision")
		command.Long += "\n--why requires daemon API " + api.CronDispatchAPIMinVersion + ". Codes include due, idle, disabled, parent_closed, replica and external_adapter. Spokes answer replica; select --daemon <hub-name> for the hub's observation."
		command.Example += "\n  kata cron job show <uid> --why --json"
	}
	if takesUID {
		command.Use += " <uid>"
		command.Args = cobra.ExactArgs(1)
	}
	command.RunE = func(cmd *cobra.Command, args []string) error {
		if takesUID {
			options.identity = args[0]
		}
		return options.execute(cmd)
	}
	if options.mutation() {
		if resource == "run" || resource == "runtime" {
			command.Flags().StringVar(&options.file, "json-input", "", "JSON request file, or - for stdin")
		} else {
			command.Flags().StringVar(&options.file, "file", "", "JSON request body file, or - for stdin")
		}
		if options.definition() {
			if action == "create" {
				command.Flags().StringVar(&options.identity, "uid", "", "retained definition ULID (generated once and printed if absent)")
			} else {
				command.Flags().StringVar(&options.expectedEventUID, "expected-event-uid", "", "current definition event UID; must match the request body if present")
			}
		}
		if resource == "job" && (action == "create" || action == "update") {
			command.Flags().StringVar(&options.parent, "parent", "", "parent issue ref for a per-run job (stores the full UID)")
		}
	}
	if action == "validate" {
		command.Flags().StringVar(&options.file, "file", "", "JSON request body file, or - for stdin")
		command.Flags().StringVar(&options.identity, "uid", "", "existing definition ULID (optional)")
		command.Flags().StringVar(&options.expectedEventUID, "expected-event-uid", "", "current definition event UID; must match the request body if present")
		if resource == "job" {
			command.Flags().StringVar(&options.parent, "parent", "", "parent issue ref for a per-run job (stores the full UID)")
			command.Flags().IntVar(&options.count, "count", 5, "number of next fires (1-100)")
			command.Flags().StringVar(&options.from, "from", "", "RFC3339 preview start (defaults to daemon now)")
		}
	}
	if action == "list" && options.definition() {
		command.Flags().BoolVar(&options.includeDeleted, "include-deleted", false, "include tombstoned definitions")
	}
	if resource == "job" && action == "create" {
		options.author = &cronAuthorOptions{}
		options.author.register(command)
	}
	if action == "history" {
		command.Flags().Int64Var(&options.limit, "limit", 20, "maximum versions in one page (1-100)")
		command.Flags().StringVar(&options.beforeEventUID, "before-event-uid", "", "next_before_event_uid for the next live page")
		command.Flags().BoolVar(&options.diff, "diff", false, "compare name, definition and deletion state against the next older available version")
	}
	if resource == "job" && action == "resume" {
		command.Flags().BoolVar(&options.discardMissed, "discard-missed", false, "discard all undelivered scheduled occurrences through the resume cutoff (root only)")
	}
	if action == "list" && (resource == "job" || resource == "run") {
		options.addFleetFlags(command)
	}
	if resource == "run" && action == "list" {
		command.Flags().Int64Var(&options.limit, "limit", 100, "maximum results in one page (1-100)")
		command.Flags().StringVar(&options.beforeUID, "before-uid", "", "run UID cursor from next_before_uid")
		command.Flags().StringVar(&options.jobUID, "job-uid", "", "list only runs of this job")
		command.Flags().StringArrayVar(&options.status, "status", nil, "list only runs with any of these statuses (running, succeeded, failed, cancelled, unknown, skipped); repeat or comma-separate")
		command.Flags().StringVar(&options.reason, "reason", "", "list only runs with this reason code")
	}
	if resource == "job" && action == "next" {
		command.Short = "preview future occurrences of a saved job without changing it"
		command.Flags().Int64Var(&options.limit, "count", 3, "number of future occurrences (1–100)")
		command.Flags().StringVar(&options.from, "from", "", "RFC3339 lower bound (defaults to now)")
	}
	if resource == "run" && action == "stats" {
		command.Flags().StringVar(&options.jobUID, "job-uid", "", "filter by job UID")
		command.Flags().StringVar(&options.workflowUID, "workflow-uid", "", "filter by workflow UID")
		command.Flags().StringVar(&options.since, "since", "", "RFC3339 instant or duration such as 30d or 24h")
		command.Flags().StringVar(&options.until, "until", "", "RFC3339 exclusive end instant")
		command.Flags().StringVar(&options.bucket, "bucket", "", "none or day")
		command.Flags().StringVar(&options.timezone, "timezone", "", "IANA time zone for day buckets")
	}
	if resource == "job" && (action == "create" || action == "update" || action == "restore") {
		command.Flags().BoolVar(&options.receipt, "receipt", false, "return the saved response with an advisory schedule preview")
		command.Long += "\n--receipt returns versioned JSON. Saved changes survive a failed preview; --quiet skips the preview read."
	}
	return command
}

// cronOperationHelp returns Long and Example text for one generated command.
func cronOperationHelp(resource, action string) (string, string) {
	cmd := "kata cron " + resource + " " + action
	if resource == "runtime" {
		return cronRuntimeHelp(action)
	}
	deliveryHelp := ""
	if resource == "job" {
		deliveryHelp = "\n\nNative recurring jobs include a delivery object: state (active, behind, paused, error), how far delivery has reached, the next due time, and the newest child. On a spoke it is evaluated locally from replicated progress."
	}
	switch resource + " " + action {
	case "job next":
		return `Preview future times from a saved job and its delivery progress.
--from cannot rewind delivered progress. Adapter times are triggers and do not promise execution.`, "  " + cmd + " <job-uid> --count 3 --json\n  " + cmd + " <job-uid> --from 2026-11-08T12:00:00Z"
	case "capabilities show":
		return `Show whether the daemon supports shared cron and recurring child issues for
this project (cron_v1 covers cron and recurring child issues; cron_run_skipped_v1
means runs may be skipped; cron_run_summary_v2 covers structured run summaries),
plus its local execution policy.
Read before each execution, then record a fresh running observation and wait for
admission before launching. Reads only; creates no cron state.`, "  kata cron capabilities --json"
	case "run stats":
		return "Summarize retained runs over a bounded time window.", "  " + cmd + " --since 30d --bucket day --json"
	case "run list":
		return `List the project's recorded runs, newest first. --job-uid lists one job's runs; --status lists only runs with any of those statuses
(running, succeeded, failed, cancelled, unknown or skipped); repeat it or comma-separate values.
For the next page, pass the response's next_before_uid as --before-uid.`,
			"  " + cmd + " --json\n  " + cmd + " --status skipped --json\n  " + cmd + " --status failed,cancelled --json\n  " + cmd + " --job-uid <job-uid> --before-uid <run-uid> --json"
	case "job history", "workflow history":
		return "List locally retained " + resource + ` versions, newest first, with actor and time.
A baseline has no known editor; history can be incomplete.`, "  " + cmd + " <" + resource + "-uid> --diff --json\n  " + cmd + " <" + resource + "-uid> --limit 20 --before-event-uid <event-uid> --json"
	case "job inputs":
		return "Show a job’s declared inputs, resolved values, and errors.", "  " + cmd + " <job-uid> --json"
	case "run show":
		return "Show one recorded run.", "  " + cmd + " <run-uid> --json"
	case "run reap":
		return `Preview one run, or record an unknown outcome with --apply.
Reap does not stop a process.`, `  kata cron run reap <run-uid> --json
  kata cron run reap <run-uid> --apply --json`
	case "run observe":
		return `Record or update the observation for one run from a JSON file (--json-input,
or - for stdin). The adapter creates the run UID once and reuses it across
retries; an identical retry returns replayed: true and changes nothing. A new
run uses expected_revision 0; a changed one needs its current revision.
Each observation replaces the whole summary, so omitting sessions clears them.
To keep a run's sessions, send the same sessions (and sessions_incomplete) again
in every later observation; the returned run.summary shows what was kept.
An omitted JSON teammate inherits --teammate or KATA_TEAMMATE. Recording a run
never changes an issue's owner, dates, lease, or status.`,
			"  " + cmd + " <run-uid> --json-input observation.json --json"
	}
	switch action {
	case "validate":
		example := cronPromptRequestExample + "  kata cron job validate --file prompt.json --count 5"
		if resource == "workflow" {
			example = cronWorkflowRequestExample + "  kata cron workflow validate --file workflow.json"
		}
		return "Validate an unsaved " + resource + " without saving. Prints normalized definition, errors and warnings as JSON; invalid definitions exit 3. Jobs include hypothetical next fires. Use --uid and --expected-event-uid to check an edit.\n\n" + cronRequestHelp(resource), example
	case "list":
		return "List the project's " + resource + ` definitions. --include-deleted also lists
deleted (tombstoned) ones.` + deliveryHelp, "  " + cmd + " --json\n  " + cmd + " --include-deleted --json"
	case "show":
		return "Show one " + resource + ` definition. Its definition_event_uid is the value
update, delete, and restore require as --expected-event-uid.` + deliveryHelp, "  " + cmd + " <" + resource + "-uid> --json"
	case "create":
		long := "Create a " + resource + ` definition from a JSON request file (--file, or -
for stdin) holding a name and a definition. Pass --uid to choose its ULID;
otherwise one is generated and printed to stderr. Reuse that --uid when
retrying after an uncertain response. First inspect kata cron ` + resource + ` show
with that UID: an already-created definition conflicts on create and never
becomes an update.`
		if resource == "job" {
			long += `
Alternatively, author a common per-run job with typed flags. Explicit --name,
--title, --enabled (or --enabled=false), --catchup, and --overlap are required.
Choose exactly one of --cron, --every, or --once. --cron requires --timezone.
Choose exactly one: --notify with --parent and --recipient for native recurring children,
or --prompt with --adapter for an external adapter. Native jobs require
--overlap=allow and a cron or interval trigger; --once is adapter-only.
Typed authoring flags cannot be combined with --file. --uid works with either
route; --parent works with file input or typed native jobs.
Other actions, issue policies and advanced fields remain available through --file.`
			long += "\nCreating or enabling a native recurring issue job activates daemon delivery. Kata never launches a process."
			long += "\nUse --parent <ref> to set definition.issue.parent_uid from an issue ref."
		}
		return long + "\n\n" + cronRequestHelp(resource), cronRequestExamples(resource, action)
	case "edit":
		return "Edit an existing " + resource + ` in VISUAL, EDITOR, or vi (in that order).
Both stdin and stdout must be terminals. The buffer holds name and definition;
only its leading // header is ignored. Empty or unchanged bodies save nothing.
Validation errors reopen the draft. An unchanged invalid retry stops.
Saves use the definition_event_uid captured when the editor opened. A conflict
shows the other changes: delete the CONFLICT line to save over that revision.
Each further conflict requires acknowledgment. Failures print a retained draft
path and its expected-event-uid for manual recovery with update --file.
A new edit reads a new base; it does not resume a retained draft.`, "  " + cmd + " <" + resource + "-uid>"
	case "update":
		long := "Replace a " + resource + ` definition from a JSON request file. Pass the current
definition_event_uid from kata cron ` + resource + ` show as --expected-event-uid
(or as expected_event_uid in the file). If both are supplied they must match;
a stale value fails with a conflict. Re-read show before retrying an edit.
Send the complete name and definition, not a patch. The examples below use
the flag, so their JSON bodies also work for create.
For interactive changes, use kata cron ` + resource + ` edit.`
		if resource == "job" {
			long += "\nUse --parent <ref> to set definition.issue.parent_uid; an existing native parent binding cannot change."
		}
		return long + "\n\n" + cronRequestHelp(resource), cronRequestExamples(resource, action)
	case "pause":
		return `Pause a job without changing the rest of its definition. Without
--expected-event-uid, the write is guarded by the job's current revision; with
it, a stale revision fails with a conflict.`, "  " + cmd + " <job-uid> --json"
	case "resume":
		return `Resume a job without changing the rest of its definition. Without
--expected-event-uid, the write is guarded by the job's current revision; with
it, a stale revision fails with a conflict. A native job with catchup "all"
backfills the children missed while it was paused.`, "  " + cmd + " <job-uid> --json"
	case "delete":
		long := "Delete a " + resource + ` definition. Requires the current --expected-event-uid.
The definition stays readable and kata cron ` + resource + ` restore brings it back.`
		if resource == "workflow" {
			long += "\nRefused while a live job in the project uses the workflow."
		}
		return long, "  " + cmd + " <" + resource + "-uid> --expected-event-uid <event-uid> --json"
	case "restore":
		return "Restore a deleted " + resource + ` definition. Requires the current
--expected-event-uid.`, "  " + cmd + " <" + resource + "-uid> --expected-event-uid <event-uid> --json"
	}
	return "", ""
}

func cronCLIValidation(message string) error {
	return &cli.Error{Message: message, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
}
func normalizedCronCLIUID(value string) (string, error) {
	value, ok := uid.Normalize(value)
	if !ok {
		return "", cronCLIValidation("cron identity must be a 26-character ULID")
	}
	return value, nil
}
func (o *cronCLIOptions) execute(cmd *cobra.Command) error {
	if o.action == "edit" && !cli.CronEditTerminal(cmd) {
		return cronCLIValidation("edit needs a terminal; use kata cron " + o.resource + " show and update --file")
	}
	if cmd.Flags().Changed("parent") && strings.TrimSpace(o.parent) == "" {
		return cronCLIValidation("--parent must not be empty")
	}
	if o.action == "next" && o.identity == "" {
		return cronCLIValidation("cron identity must be a 26-character ULID")
	}
	if o.resource == "run" && o.action == "stats" {
		for _, filter := range []struct{ name, value string }{{"job-uid", o.jobUID}, {"workflow-uid", o.workflowUID}} {
			if cmd.Flags().Changed(filter.name) && strings.TrimSpace(filter.value) == "" {
				return cronCLIValidation("--" + filter.name + " must not be empty")
			}
		}
		var err error
		o.since, o.until, err = timeparse.Window(o.since, o.until, time.Now())
		if err != nil {
			return cronCLIValidation(err.Error())
		}
	}
	for _, value := range []*string{&o.identity, &o.beforeUID, &o.jobUID, &o.beforeEventUID, &o.workflowUID} {
		if *value != "" {
			normalized, err := normalizedCronCLIUID(*value)
			if err != nil {
				return err
			}
			*value = normalized
		}
	}
	if o.reason != "" && !cron.ValidReason(o.reason) {
		return cronCLIValidation("invalid reason code")
	}
	if o.limit < 1 || o.limit > 100 {
		if o.action == "next" {
			return cronCLIValidation("count must be between 1 and 100")
		}
		return cronCLIValidation("limit must be between 1 and 100")
	}
	from := time.Now().UTC()
	if o.action == "next" && cmd.Flags().Changed("from") {
		var err error
		from, err = time.Parse(time.RFC3339, o.from)
		if err != nil {
			return cronCLIValidation("from must be RFC3339")
		}
	}
	if err := o.checkFleetFlags(cmd); err != nil {
		return err
	}
	if o.resource == "job" && o.action == "list" && len(o.status) > 0 {
		var err error
		if o.jobStatuses, err = cronJobStatuses(o.status); err != nil {
			return cronCLIValidation(err.Error())
		}
	}
	if o.resource == "run" && o.action == "list" {
		var err error
		if o.runQuery, err = o.runList(cmd); err != nil {
			return err
		}
	}
	var body []byte
	if o.mutation() || o.action == "validate" {
		var err error
		body, err = o.requestBody(cmd)
		if err != nil {
			return err
		}
		if o.definition() && o.action == "create" {
			if o.identity == "" {
				o.identity, err = uid.New()
				if err != nil {
					return err
				}
			}
			if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "Definition UID: %s (reuse --uid on retry)\n", o.identity); err != nil {
				return err
			}
		}
	}
	daemon, err := cli.DialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	if o.resource == "job" && o.action == "inputs" {
		if err := cli.RequireDaemonAPIVersion(cmd.Context(), daemon.Client, daemon.BaseURL, cron.APIVersionJobInputs, "cron job inputs"); err != nil {
			return err
		}
	}
	if o.resource == "job" && o.action == "list" && len(o.jobStatuses) > 0 {
		if err := cli.RequireDaemonAPIVersion(cmd.Context(), daemon.Client, daemon.BaseURL, cron.APIVersionJobLastRun, "cron job list --status"); err != nil {
			return err
		}
	}
	if o.resource == "run" && o.action == "list" && len(o.status) > 0 {
		if err := cli.RequireDaemonAPIVersion(cmd.Context(), daemon.Client, daemon.BaseURL, cli.APIVersionCronRunStatusFilter, "cron run list --status"); err != nil {
			return err
		}
	}
	if o.allProjects {
		if err := cli.RequireDaemonAPIVersion(cmd.Context(), daemon.Client, daemon.BaseURL, cron.APIVersionFleetReads, "cross-project cron reads"); err != nil {
			return err
		}
	} else if o.resource == "run" && o.action == "list" && cronread.HasFleetRunFilters(o.runQuery.CronRunFilters) {
		if err := cli.RequireDaemonAPIVersion(cmd.Context(), daemon.Client, daemon.BaseURL, cron.APIVersionFleetReads, "cron run filters"); err != nil {
			return err
		}
	}
	var project cli.ProjectRef
	// Fleet reads skip project resolution, even in a bound workspace.
	if !o.allProjects {
		if o.parent != "" {
			project, body, err = o.applyParent(cmd, daemon, body)
		} else {
			project, err = resolveCronProject(cmd, daemon, o.mutation() || o.action == "edit")
		}
	}
	if err != nil {
		return err
	}
	if o.author.used(cmd) {
		var candidate api.PutCronJobBody
		if err := json.Unmarshal(body, &candidate); err != nil {
			return err
		}
		// Native validation needs the actual UID from the shared parent resolver.
		// File input keeps its established server-side validation behavior.
		if err := candidate.Definition.Native().Validate(); err != nil {
			return cronCLIValidation(err.Error())
		}
	}
	mutationClient := daemon.Client
	if o.mutation() {
		// A forwarded job write can spend the daemon's full 15-second
		// preflight-and-write budget. The default CLI request budget would cancel
		// a healthy forwarded mutation and turn its outcome uncertain.
		mutationClient, err = cli.LongRunningClientForResolved(cmd.Context(), daemon.Resolved)
		if err != nil {
			return err
		}
	}
	client, err := kataclient.NewWithHTTPClient(daemon.BaseURL, mutationClient)
	if err != nil {
		return err
	}
	if o.action == "edit" {
		return o.edit(cmd.Context(), cmd, daemon, client, project.ID)
	}
	if o.action == "next" {
		result, err := readCronNext(daemon, client, project.ID, o.identity, from, int(o.limit))
		if err != nil {
			return err
		}
		return emitCronNext(cmd, result)
	}
	// Discard may come from --discard-missed or from a --file body; both need
	// the capability check and a retained revision.
	var resume struct {
		DiscardMissed    bool   `json:"discard_missed"`
		ExpectedEventUID string `json:"expected_event_uid"`
	}
	if o.resource == "job" && o.action == "resume" && len(body) > 0 {
		if err := json.Unmarshal(body, &resume); err != nil {
			return err
		}
	}
	if resume.DiscardMissed {
		if _, err = cronDiscardCapabilities(cmd.Context(), client, project.ID, false); err != nil {
			return err
		}
		if o.expectedEventUID == "" && resume.ExpectedEventUID == "" {
			shown, showErr := client.ShowCronJob(cmd.Context(), &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: project.ID, CronUID: o.identity}})
			if showErr != nil {
				return showErr
			}
			if o.expectedEventUID, err = normalizedCronCLIUID(shown.Job.DefinitionEventUID); err != nil {
				return err
			}
		}
	}
	raw, err := o.call(daemon, client, project.ID, body)
	if err != nil {
		return err
	}
	if o.why {
		if err := cli.RequireDaemonAPIVersion(daemon.Ctx, daemon.Client, daemon.BaseURL, api.CronDispatchAPIMinVersion, "cron job show --why"); err != nil {
			return err
		}
		raw, err = o.withDispatch(daemon.Ctx, client, project.ID, raw)
		if err != nil {
			return err
		}
	}
	if o.action == "validate" {
		return emitCronValidation(cmd, raw, o.resource == "job", o.parentIncompatible)
	}
	if cli.Flags.Quiet && cli.CurrentOutputMode() != cli.OutputJSON {
		return nil
	}
	if o.receipt {
		return cli.EmitJSON(cmd.OutOrStdout(), buildCronReceipt(cmd.Context(), client, project.ID, o.action, raw, cli.Flags.Quiet))
	}
	return cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(raw))
}

// applyParent resolves the CLI ref while leaving the API and stored definition
// UID-only. Raw JSON objects preserve opaque fields and numbers when patched.
func (o *cronCLIOptions) applyParent(cmd *cobra.Command, daemon cli.DaemonAPI, raw []byte) (cli.ProjectRef, []byte, error) {
	var fields, definition, issue map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return cli.ProjectRef{}, nil, err
	}
	o.parentIncompatible = fields == nil || json.Unmarshal(fields["definition"], &definition) != nil || definition == nil || json.Unmarshal(definition["issue"], &issue) != nil || issue == nil
	kind, kindErr := cronStringField(issue, "kind")
	o.parentIncompatible = o.parentIncompatible || kindErr != nil || kind != "per-run"
	if o.parentIncompatible && o.action != "validate" {
		return cli.ProjectRef{}, nil, cronCLIValidation(cronParentIssueRequired)
	}
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, o.parent, !o.mutation())
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	project := cli.ProjectRef{ID: pid, Name: ref.ProjectName}
	start, err := cli.ResolveStartPath(cli.Flags.Workspace)
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	if strings.TrimSpace(cli.Flags.Project) != "" || cli.WorkspaceProjectName(start) != "" {
		selected, err := resolveCronProject(cmd, daemon, o.mutation())
		if err != nil {
			return cli.ProjectRef{}, nil, err
		}
		if selected.ID != project.ID {
			return cli.ProjectRef{}, nil, cronCLIValidation(fmt.Sprintf("job project %q and parent project %q must match", selected.Name, project.Name))
		}
	}
	// Validation forwards incomplete or incompatible documents unchanged so
	// their failures remain staged results. Parent patching applies to per-run jobs.
	if o.parentIncompatible {
		return project, raw, nil
	}
	client, err := kataclient.NewWithHTTPClient(baseURL, daemon.Client)
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	response, callErr := client.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: ref.RefForAPI}})
	if response == nil {
		return cli.ProjectRef{}, nil, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return cli.ProjectRef{}, nil, err
	}
	var parent struct {
		Issue struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(response.Body, &parent); err != nil {
		return cli.ProjectRef{}, nil, err
	}
	bodyUID, err := cronStringField(issue, "parent_uid")
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	if _, supplied := issue["parent_uid"]; supplied && bodyUID != parent.Issue.UID {
		return cli.ProjectRef{}, nil, cronCLIValidation(fmt.Sprintf("definition.issue.parent_uid %q and --parent UID %q must match", bodyUID, parent.Issue.UID))
	}
	if err := setCronStringField(issue, "parent_uid", parent.Issue.UID); err != nil {
		return cli.ProjectRef{}, nil, err
	}
	definition["issue"], err = json.Marshal(issue)
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	fields["definition"], err = json.Marshal(definition)
	if err != nil {
		return cli.ProjectRef{}, nil, err
	}
	patched, err := json.Marshal(fields)
	return project, patched, err
}

// cronDefinitionRequestLimit bounds a job or workflow request read by the CLI.
const cronDefinitionRequestLimit = 1 << 20

func (o *cronCLIOptions) requestBody(cmd *cobra.Command) ([]byte, error) {
	if o.action == "validate" {
		return o.validationRequestBody(cmd)
	}
	raw, err := o.readRequest(cmd)
	if err != nil {
		return nil, err
	}
	fields, err := o.decodeRequest(raw)
	if err != nil {
		return nil, err
	}
	if err := applyCronActor(cmd, fields); err != nil {
		return nil, err
	}
	if o.resource == "run" && o.action == "observe" {
		if err := applyCronTeammate(cmd, fields); err != nil {
			return nil, err
		}
	}
	if err := o.applyExpectedEventUID(fields); err != nil {
		return nil, err
	}
	if o.resource == "job" && o.action == "resume" && o.discardMissed {
		fields["discard_missed"] = jsontext.Value("true")
	}
	return json.Marshal(fields)
}

// readRequest selects bounded file input or a typed definition.
// Definition delete and restore may omit input and send an empty object.
func (o *cronCLIOptions) readRequest(cmd *cobra.Command) ([]byte, error) {
	if o.author.used(cmd) {
		if cmd.Flags().Changed("file") {
			return nil, cronCLIValidation("--file and typed authoring flags are mutually exclusive")
		}
		candidate, err := o.author.build(cmd, o.parent)
		if err != nil {
			return nil, err
		}
		// Validate enforces the definition size after parent resolution.
		return json.Marshal(candidate)
	}
	if o.file == "" {
		if o.definition() && o.action != "create" && o.action != "update" && o.action != "validate" {
			return []byte(`{}`), nil
		}
		if o.resource == "run" || o.resource == "runtime" {
			return nil, cronCLIValidation("--json-input is required; use --json-input - for stdin")
		}
		return nil, cronCLIValidation("--file is required; use --file - for stdin")
	}
	reader := cmd.InOrStdin()
	if o.file != "-" {
		file, err := os.Open(o.file)
		if err != nil {
			return nil, err
		}
		defer func() { _ = file.Close() }()
		reader = file
	}
	limit := int64(cronDefinitionRequestLimit)
	if o.resource == "run" {
		limit = db.CronObservationLimit
	}
	if o.resource == "runtime" {
		limit = cron.RuntimeBeatLimit
	}
	raw, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, cronCLIValidation("cron request exceeds its byte limit")
	}
	return raw, nil
}

// decodeRequest validates the public shape before defaults are added. Raw
// option and input objects stay intact, so unknown permission booleans or
// misspelled fields are refused rather than silently dropped.
func (o *cronCLIOptions) decodeRequest(raw []byte) (map[string]jsontext.Value, error) {
	fields := map[string]jsontext.Value{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, cronCLIValidation("invalid cron JSON: " + err.Error())
	}
	if fields == nil {
		return nil, cronCLIValidation("cron request must be a JSON object")
	}
	shape, err := o.requestShape()
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, shape, json.RejectUnknownMembers(true)); err != nil {
		return nil, cronCLIValidation("invalid cron request: " + err.Error())
	}
	return fields, nil
}

func (o *cronCLIOptions) requestShape() (any, error) {
	replace := o.action == "create" || o.action == "update"
	switch {
	case o.resource == "job" && replace:
		return &api.PutCronJobBody{}, nil
	case o.resource == "workflow" && replace:
		return &api.PutCronWorkflowBody{}, nil
	case o.resource == "run" && o.action == "observe":
		return &api.ObserveCronRunBody{}, nil
	case o.resource == "job" && o.action == "resume":
		return &api.CronJobResumeBody{}, nil
	case o.resource == "job" && o.action == "pause":
		return &api.CronJobEnabledActionBody{}, nil
	case o.resource == "runtime" && o.action == "beat":
		return &api.BeatCronRuntimeBody{}, nil
	case o.definition():
		return &api.CronDefinitionActionBody{}, nil
	default:
		return nil, cronCLIValidation("unsupported cron operation")
	}
}

func cronStringField(fields map[string]jsontext.Value, key string) (string, error) {
	var value string
	if raw, exists := fields[key]; exists {
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", cronCLIValidation(key + " must be a string")
		}
	}
	return value, nil
}

func setCronStringField(fields map[string]jsontext.Value, key, value string) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode cron request %s: %w", key, err)
	}
	fields[key] = encoded
	return nil
}

// applyCronActor fills an absent body actor from the resolved CLI actor and
// refuses a body actor that contradicts --as.
func applyCronActor(cmd *cobra.Command, fields map[string]jsontext.Value) error {
	actor, err := cronStringField(fields, "actor")
	if err != nil {
		return err
	}
	if actor == "" {
		actor, _ = cli.ResolveActor(cmd.Context(), cli.Flags.As, nil)
		return setCronStringField(fields, "actor", actor)
	}
	if cli.Flags.As != "" && actor != cli.Flags.As {
		return cronCLIValidation("body actor and --as must match")
	}
	return nil
}

// applyCronTeammate keeps observation attribution stable across retries.
// Explicit JSON, including null or an invalid empty identity, never inherits
// the environment; --teammate may only confirm it.
func applyCronTeammate(cmd *cobra.Command, fields map[string]jsontext.Value) error {
	raw, frozen := fields["teammate"]
	if !frozen {
		selected, err := cli.ResolveTeammate(cmd)
		if err != nil {
			return err
		}
		if selected == "" {
			return nil
		}
		return setCronStringField(fields, "teammate", selected)
	}
	if !cmd.Flags().Changed("teammate") {
		return nil
	}
	selected, err := cli.ResolveTeammate(cmd)
	if err != nil {
		return err
	}
	var body *string
	if err := json.Unmarshal(raw, &body); err != nil {
		return cronCLIValidation("teammate must be a string or null")
	}
	value := ""
	if body != nil {
		value = *body
	}
	if selected != value {
		return cronCLIValidation("body teammate and --teammate must match")
	}
	return nil
}

// applyExpectedEventUID reconciles the body precondition with
// --expected-event-uid and writes the normalized value back to the body.
func (o *cronCLIOptions) applyExpectedEventUID(fields map[string]jsontext.Value) error {
	if err := mergeCronUID(fields, "expected_event_uid", &o.expectedEventUID); err != nil {
		return err
	}
	return o.checkExpectedEventUID()
}

// mergeCronUID reconciles a body identity with its flag without allocating one.
func mergeCronUID(fields map[string]jsontext.Value, key string, flagValue *string) error {
	bodyUID, err := cronStringField(fields, key)
	if err != nil {
		return err
	}
	if bodyUID != "" {
		bodyUID, err = normalizedCronCLIUID(bodyUID)
		if err != nil {
			return err
		}
	}
	if *flagValue == "" {
		*flagValue = bodyUID
	} else {
		*flagValue, err = normalizedCronCLIUID(*flagValue)
		if err != nil {
			return err
		}
		if bodyUID != "" && bodyUID != *flagValue {
			return cronCLIValidation(key + " in body and flag must match")
		}
	}
	if *flagValue == "" {
		return nil
	}
	return setCronStringField(fields, key, *flagValue)
}

// checkExpectedEventUID requires a definition create to be unconditional and
// every other definition mutation to name the event it replaces.
func (o *cronCLIOptions) checkExpectedEventUID() error {
	if !o.definition() || o.action == "pause" || o.action == "resume" {
		return nil
	}
	if o.action == "create" && o.expectedEventUID != "" {
		return cronCLIValidation("create requires absent expected_event_uid; use update for replacement")
	}
	if o.action != "create" && o.expectedEventUID == "" {
		return cronCLIValidation("expected_event_uid is required for definition mutations")
	}
	return nil
}

// Validate the native public shape first; generated option maps preserve their
// opaque JSON values through JSONv2 and the SDK's precise-number decoders.
func decodeCronCLIRequest(raw []byte, value any) error {
	return json.Unmarshal(raw, value, json.RejectUnknownMembers(true))
}

func (o cronCLIOptions) call(a cli.DaemonAPI, c *kataclient.Client, projectID int64, raw []byte) ([]byte, error) {
	switch {
	case o.action == "validate":
		return o.callValidate(a, c, projectID, raw)
	case o.resource == "capabilities":
		return o.callCapabilities(a, c, projectID)
	case o.action == "history":
		if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionCronHistory, "cron definition history"); err != nil {
			return nil, err
		}
		return o.callHistory(a.Ctx, c, projectID)
	case o.action == "list" || o.action == "show" || o.action == "inputs" || o.action == "stats":
		o.delivery = o.resource == "job" && o.action != "inputs"
		return o.callRead(a, c, projectID)
	case o.action == "pause" || o.action == "resume":
		if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cron.APIVersionControls, "cron pause, discard, and runtime requests"); err != nil {
			return nil, err
		}
		return o.callLifecycle(a, c, projectID, raw)
	case o.action == "delete" || o.action == "restore":
		return o.callLifecycle(a, c, projectID, raw)
	default:
		return o.callWrite(a, c, projectID, raw)
	}
}

func (o cronCLIOptions) callRead(a cli.DaemonAPI, c *kataclient.Client, projectID int64) ([]byte, error) {
	if o.resource == "runtime" {
		response, err := c.ListCronRuntimesWithResponse(a.Ctx, &generated.ListCronRuntimesRequestOptions{PathParams: &generated.ListCronRuntimesPath{ProjectID: projectID}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	var include *string
	if o.delivery && !o.allProjects {
		err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionCronDelivery, "cron job delivery")
		if err == nil {
			include = new("delivery")
		} else if cliErr, ok := errors.AsType[*cli.Error](err); !ok || cliErr.Code != "daemon_api_too_old" {
			return nil, err
		}
	}
	switch {
	case o.resource == "run" && o.action == "stats":
		if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, api.CronRunStatsAPIVersion, "cron run stats"); err != nil {
			return nil, err
		}
		response, err := c.GetCronRunStatsWithResponse(a.Ctx, &generated.GetCronRunStatsRequestOptions{PathParams: &generated.GetCronRunStatsPath{ProjectID: projectID}, Query: &generated.GetCronRunStatsQuery{JobUID: &o.jobUID, WorkflowUID: &o.workflowUID, Since: &o.since, Until: &o.until, Bucket: &o.bucket, Timezone: &o.timezone}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	case o.resource == "job" && o.action == "list":
		return o.callJobList(a.Ctx, c, projectID, include)
	case o.resource == "job" && o.action == "inputs":
		response, err := c.GetCronJobInputsWithResponse(a.Ctx, &generated.GetCronJobInputsRequestOptions{PathParams: &generated.GetCronJobInputsPath{ProjectID: projectID, CronUID: o.identity}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	case o.resource == "job" && o.action == "show":
		response, err := c.ShowCronJobWithResponse(a.Ctx, &generated.ShowCronJobRequestOptions{PathParams: &generated.ShowCronJobPath{ProjectID: projectID, CronUID: o.identity}, Query: &generated.ShowCronJobQuery{Include: include}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	case o.resource == "workflow" && o.action == "list":
		response, err := c.ListCronWorkflowsWithResponse(a.Ctx, &generated.ListCronWorkflowsRequestOptions{PathParams: &generated.ListCronWorkflowsPath{ProjectID: projectID}, Query: &generated.ListCronWorkflowsQuery{IncludeDeleted: &o.includeDeleted}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	case o.resource == "workflow" && o.action == "show":
		response, err := c.ShowCronWorkflowWithResponse(a.Ctx, &generated.ShowCronWorkflowRequestOptions{PathParams: &generated.ShowCronWorkflowPath{ProjectID: projectID, CronUID: o.identity}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	case o.resource == "run" && o.action == "list":
		if o.reason != "" {
			if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, api.CronRunReasonAPIVersion, "cron run list --reason"); err != nil {
				return nil, err
			}
		}
		return o.callRunList(a.Ctx, c, projectID)
	case o.resource == "run" && o.action == "show":
		response, err := c.ShowCronRunWithResponse(a.Ctx, &generated.ShowCronRunRequestOptions{PathParams: &generated.ShowCronRunPath{ProjectID: projectID, RunUID: o.identity}})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	return nil, cronCLIValidation("unsupported cron operation")
}

func (o cronCLIOptions) callCapabilities(a cli.DaemonAPI, c *kataclient.Client, projectID int64) ([]byte, error) {
	response, err := c.GetCronCapabilitiesWithResponse(a.Ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: projectID}})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, err)
	}
	raw, err := cli.CronCLIResponse(response.StatusCode, response.Body, err)
	if err != nil {
		return nil, err
	}
	header := ""
	if response.Headers200 != nil {
		header = response.Headers200.XKataEventFeatures
	}
	return cronCapabilitiesCLIResponse(raw, header)
}

func (o cronCLIOptions) callWrite(a cli.DaemonAPI, c *kataclient.Client, projectID int64, raw []byte) ([]byte, error) {
	if o.resource == "runtime" {
		var body generated.BeatCronRuntimeBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		response, err := c.BeatCronRuntimeWithResponse(a.Ctx, &generated.BeatCronRuntimeRequestOptions{PathParams: &generated.BeatCronRuntimePath{ProjectID: projectID, RuntimeUID: o.identity}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	if o.resource == "run" && o.action == "observe" {
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, cronCLIValidation("invalid cron request: " + err.Error())
		}
		summary, err := cron.ParseSummary(fields["summary"])
		if err != nil {
			return nil, cronCLIValidation("invalid run summary: " + err.Error())
		}
		if summary.HasSessions() {
			if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cron.APIVersionRunSessions, "cron run sessions"); err != nil {
				return nil, err
			}
		}
		if summary.UsesV2() {
			if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cron.APIVersionRunSummaryV2, "structured cron run summaries"); err != nil {
				return nil, err
			}
		}
		var body generated.ObserveCronRunBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		response, err := c.ObserveCronRunWithResponse(a.Ctx, &generated.ObserveCronRunRequestOptions{PathParams: &generated.ObserveCronRunPath{ProjectID: projectID, RunUID: o.identity}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	if o.resource == "job" && (o.action == "create" || o.action == "update") {
		var body generated.PutCronJobBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		response, err := c.ReplaceCronJobWithResponse(a.Ctx, &generated.ReplaceCronJobRequestOptions{PathParams: &generated.ReplaceCronJobPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	if o.resource == "workflow" && (o.action == "create" || o.action == "update") {
		var envelope struct {
			Definition jsontext.Value `json:"definition"`
		}
		if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Definition) > 0 {
			if err := cron.CheckWorkflowNullShapes(envelope.Definition); err != nil {
				return nil, cronCLIValidation(err.Error())
			}
		}
		var body generated.PutCronWorkflowBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		response, err := c.ReplaceCronWorkflowWithResponse(a.Ctx, &generated.ReplaceCronWorkflowRequestOptions{PathParams: &generated.ReplaceCronWorkflowPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	return nil, cronCLIValidation("unsupported cron operation")
}

func (o cronCLIOptions) callLifecycle(a cli.DaemonAPI, c *kataclient.Client, projectID int64, raw []byte) ([]byte, error) {
	if o.resource == "job" && (o.action == "pause" || o.action == "resume") {
		var body generated.CronJobResumeBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		if o.expectedEventUID != "" {
			body.ExpectedEventUID = &o.expectedEventUID
		}
		if o.action == "pause" {
			response, err := c.PauseCronJobWithResponse(a.Ctx, &generated.PauseCronJobRequestOptions{PathParams: &generated.PauseCronJobPath{ProjectID: projectID, CronUID: o.identity}, Body: &generated.CronJobEnabledActionBody{Actor: body.Actor, ExpectedEventUID: body.ExpectedEventUID}})
			if response == nil {
				return nil, cli.ExternalCLITransportError(response, err)
			}
			return cli.CronCLIResponse(response.StatusCode, response.Body, err)
		}
		response, err := c.ResumeCronJobWithResponse(a.Ctx, &generated.ResumeCronJobRequestOptions{PathParams: &generated.ResumeCronJobPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, err)
		}
		return cli.CronCLIResponse(response.StatusCode, response.Body, err)
	}
	if o.definition() {
		var body generated.CronDefinitionActionBody
		if err := decodeCronCLIRequest(raw, &body); err != nil {
			return nil, err
		}
		switch {
		case o.resource == "job" && o.action == "delete":
			response, err := c.ArchiveCronJobWithResponse(a.Ctx, &generated.ArchiveCronJobRequestOptions{PathParams: &generated.ArchiveCronJobPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
			if response == nil {
				return nil, cli.ExternalCLITransportError(response, err)
			}
			return cli.CronCLIResponse(response.StatusCode, response.Body, err)
		case o.resource == "job" && o.action == "restore":
			response, err := c.RestoreCronJobWithResponse(a.Ctx, &generated.RestoreCronJobRequestOptions{PathParams: &generated.RestoreCronJobPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
			if response == nil {
				return nil, cli.ExternalCLITransportError(response, err)
			}
			return cli.CronCLIResponse(response.StatusCode, response.Body, err)
		case o.resource == "workflow" && o.action == "delete":
			response, err := c.ArchiveCronWorkflowWithResponse(a.Ctx, &generated.ArchiveCronWorkflowRequestOptions{PathParams: &generated.ArchiveCronWorkflowPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
			if response == nil {
				return nil, cli.ExternalCLITransportError(response, err)
			}
			return cli.CronCLIResponse(response.StatusCode, response.Body, err)
		case o.resource == "workflow" && o.action == "restore":
			response, err := c.RestoreCronWorkflowWithResponse(a.Ctx, &generated.RestoreCronWorkflowRequestOptions{PathParams: &generated.RestoreCronWorkflowPath{ProjectID: projectID, CronUID: o.identity}, Body: &body})
			if response == nil {
				return nil, cli.ExternalCLITransportError(response, err)
			}
			return cli.CronCLIResponse(response.StatusCode, response.Body, err)
		}
	}
	return nil, cronCLIValidation("unsupported cron operation")
}

func cronCapabilitiesCLIResponse(raw []byte, header string) ([]byte, error) {
	var body map[string]jsontext.Value
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, cronCLIValidation("cron discovery response must be a JSON object")
	}
	features := []string{}
	seen := map[string]bool{}
	for part := range strings.SplitSeq(header, ",") {
		feature := strings.TrimSpace(part)
		if feature != "" && !seen[feature] {
			features = append(features, feature)
			seen[feature] = true
		}
	}
	encoded, err := json.Marshal(features)
	if err != nil {
		return nil, err
	}
	body["event_features"] = encoded
	body["cli_features"] = jsontext.Value(`["` + feddb.CronRunSummaryV2Feature + `","` + feddb.CronRunSessionsEventFeature + `"]`)
	return json.Marshal(body)
}

// cronStatusValues splits each --status occurrence on commas; an empty
// element is kept so callers reject it.
func cronStatusValues(raw []string) []string {
	var values []string
	for _, occurrence := range raw {
		values = append(values, strings.Split(occurrence, ",")...)
	}
	return values
}

func cronJobStatuses(raw []string) ([]string, error) {
	trimmed := make([]string, 0, len(raw))
	for _, status := range cronStatusValues(raw) {
		trimmed = append(trimmed, strings.TrimSpace(status))
	}
	return cronread.JobStatuses[string](trimmed)
}

// withDispatch preserves the show response's opaque fields and JSON numbers.
func (o cronCLIOptions) withDispatch(ctx context.Context, c *kataclient.Client, projectID int64, raw []byte) ([]byte, error) {
	response, err := c.ExplainCronJobDispatchWithResponse(ctx, &generated.ExplainCronJobDispatchRequestOptions{PathParams: &generated.ExplainCronJobDispatchPath{ProjectID: projectID, CronUID: o.identity}})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, err)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, err); err != nil {
		return nil, err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, fmt.Errorf("cron job show response must be a JSON object")
	}
	fields["dispatch"] = jsontext.Value(response.Body)
	return json.Marshal(fields)
}
func cronRunStatuses(raw []string) ([]generated.ListCronRunsQueryStatus, error) {
	var out []generated.ListCronRunsQueryStatus
	for _, status := range cronStatusValues(raw) {
		value := generated.ListCronRunsQueryStatus(strings.TrimSpace(status))
		if err := value.Validate(); err != nil || value == "" {
			return nil, fmt.Errorf("--status %q must be one of running, succeeded, failed, cancelled, unknown, skipped", status)
		}
		if !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out, nil
}
