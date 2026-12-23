package issuecmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/tui/markdownrender"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/brief"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewShowCmd builds the `kata show` command.
func NewShowCmd() *cobra.Command {
	var render, planningDates bool
	var selectors commentref.Options
	var comments, comment string
	cmd := &cobra.Command{
		Use:   "show <issue-ref>",
		Short: "show issue + comments",
		Long: `Show an issue and its comments.

--render renders only description and comment Markdown when stdout is a terminal.
Redirects and pipelines, including "| less -R", keep plain output.`,
		Example: `  kata show abc4 --agent
  kata show example-project#abc4 --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runShow(cmd, args[0], "show", showRunOptions{
				Render: render, PlanningDates: planningDates, Selectors: selectors, Comments: comments, Comment: comment,
			})
		},
	}
	cmd.Flags().BoolVar(&planningDates, "planning-dates", false, "read native planning date values and resolved instants (requires --json)")
	cmd.Flags().StringVar(&selectors.Thread, "thread", "", "show a comment and its replies across this project (maximum 50)")
	cmd.Flags().StringVar(&selectors.Inbound, "inbound", "", "show replies to an author[/teammate] on this issue; omit actor for yourself")
	cmd.Flags().Lookup("inbound").NoOptDefVal = "@self"
	cmd.Flags().StringVar(&selectors.Kind, "kind", "", "filter thread or inbound by reply kind")
	cmd.Flags().StringVar(&selectors.Since, "since", "", "show comments strictly after a comment reference")
	cmd.MarkFlagsMutuallyExclusive("thread", "inbound")
	cmd.Flags().StringVar(&comments, "comments", "", "print comments in full, as an index of one row each, or not at all (all|index|none; default all)")
	cmd.Flags().StringVar(&comment, "comment", "", "show one comment without the description: a comment reference, or last for the newest")
	cmd.Flags().BoolVar(&render, "render", false, "render description and comment Markdown on a terminal")
	return cmd
}

type showRunOptions struct {
	Render        bool
	PlanningDates bool
	Selectors     commentref.Options
	// Comments is --comments: "", "all", "index" or "none".
	Comments string
	// Comment is --comment: a comment reference or "last".
	Comment string
}

// showView is what a show prints beyond the issue's own fields.
type showView struct {
	comments   string // "", "all", "index" or "none"
	oneComment bool   // --comment: the selected comment, without the body
	agent      cli.AgentOutputSettings
	next       string // agent output: the command that continues a capped thread
	// newest is the agent-output command that reads the newest comment; the
	// comment index offers it with a handle in place of "last".
	newest string
	// trailing is the size of what is printed after the record (the brief
	// section), counted toward the comment index threshold.
	trailing int
}

func runShow(cmd *cobra.Command, issueRef, agentOperation string, opts showRunOptions) error {
	if opts.PlanningDates && (cli.CurrentOutputMode() != cli.OutputJSON || opts.Render) {
		return &cli.Error{Message: "--planning-dates requires --json and cannot be combined with --render", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
	}
	if opts.Render && cli.CurrentOutputMode() != cli.OutputHuman {
		return &cli.Error{
			Message:  "kata show --render requires human output",
			Kind:     cli.KindUsage,
			ExitCode: cli.ExitUsage,
		}
	}
	if (opts.Comments != "" || opts.Comment != "") && cli.CurrentOutputMode() == cli.OutputJSON {
		return &cli.Error{Message: "--comments and --comment need human or agent output; --json always prints every comment", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
	}
	switch opts.Comments {
	case "", "all", "index", "none":
	default:
		return &cli.Error{Message: "--comments must be all, index or none", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
	}
	if opts.Comment == "" && cmd.Flags().Changed("comment") {
		return &cli.Error{Message: "--comment needs a comment reference, or last for the newest", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
	}
	if opts.Comment != "" {
		for _, other := range []string{"thread", "inbound", "kind", "since", "comments"} {
			if cmd.Flags().Changed(other) {
				return &cli.Error{Message: "--comment cannot be combined with --" + other, Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
		}
	}
	if opts.Comment != "" && opts.Comment != "last" {
		if _, err := commentref.Parse(opts.Comment); err != nil {
			return &cli.Error{Message: fmt.Sprintf("--comment %q: %v", opts.Comment, err), Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
		}
		// A thread read resolves every handle form show prints, other issues'
		// replies included, and always holds the comment it starts from.
		opts.Selectors.Thread = opts.Comment
	}
	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForCommand(cmd, issueRef)
	if err != nil {
		return err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	if opts.PlanningDates {
		c, err := kataclient.NewWithHTTPClient(baseURL, client)
		if err != nil {
			return err
		}
		response, err := c.IssuePlanningDatesWithResponse(ctx, &generated.IssuePlanningDatesRequestOptions{PathParams: &generated.IssuePlanningDatesPath{ProjectID: pid, Ref: ref.RefForAPI}})
		if response == nil {
			return cli.ExternalCLITransportError(response, err)
		}
		raw, err := cli.CronCLIResponse(response.StatusCode, response.Body, err)
		if err != nil {
			return err
		}
		return cli.EmitJSON(cmd.OutOrStdout(), jsontext.Value(raw))
	}
	if opts.Selectors != (commentref.Options{}) || agentOperation == "brief" {
		feature := "comment selectors"
		if agentOperation == "brief" {
			feature = "brief"
		}
		if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionCommentLinks, feature); err != nil {
			return err
		}
	}
	if opts.Selectors.Inbound == "@self" {
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
		var instance cli.InstanceStatusForCLI
		if err := cli.GetInstanceStatus(ctx, client, baseURL, &instance); err != nil {
			return err
		}
		if cli.Flags.As == "" && instance.Auth.Actor != "" {
			actor = instance.Auth.Actor
		}
		opts.Selectors.Inbound = actor
	}
	issue, bs, err := fetchMetaIssue(ctx, client, baseURL, pid, ref.RefForAPI, opts.Selectors)
	if ce, ok := errors.AsType[*cli.Error](err); ok && opts.Comment != "" && (ce.Code == "comment_not_found" || ce.Code == "ambiguous_comment") {
		ce.Message = fmt.Sprintf("--comment %q: %s", opts.Comment, ce.Message)
	}
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	// Best effort: a token that may not list recurrences still gets the issue.
	recurrence, _ := recurrenceclient.Active(ctx, apiClient.Client, issue.ProjectID, issue.RecurrenceID)
	setRestoreCommand(cmd, cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: client}, apiClient, recurrence, issue, pid, ref.ProjectName)
	var packet *brief.Context
	var displayRef string
	// displayProject is "" when the issue's current project could not be shown
	// and the ref fell back to the full UID.
	var displayProject string
	// Only brief shortens peer refs relative to the subject. Show refs must work in any workspace.
	var subjectProject string
	if agentOperation == "brief" {
		var identity struct {
			Issue cli.IssueIdentityForOutput `json:"issue"`
		}
		if err := json.Unmarshal(bs, &identity); err != nil {
			return err
		}
		displayRef, displayProject, err = cli.IssueRefAndProjectForOutput(cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: client}, pid, ref.ProjectName, identity.Issue)
		if err != nil {
			return err
		}
		subjectProject = displayProject
		if subjectProject == "" {
			subjectProject = ref.ProjectName
		}
		packet, err = buildBrief(ctx, apiClient, bs, displayProject, ref.ProjectName)
		if err != nil {
			return err
		}
	}
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		if recurrence != nil || packet != nil {
			if bs, err = withShowContext(bs, recurrenceForJSON(recurrence, issue), packet); err != nil {
				return err
			}
		}
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	var b showResponseForCLI
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	var responseFields map[string]jsontext.Value
	if err := json.Unmarshal(bs, &responseFields); err != nil {
		return err
	}
	_, hasCloseEvidence := responseFields["close_evidence"]
	if b.Issue.Status == "closed" && !hasCloseEvidence {
		b.CloseEvidence, err = optionalCloseEvidenceForShow(ctx, client, baseURL, pid, b.Issue.UID)
		if err != nil {
			return err
		}
	}
	if agentOperation == "brief" {
		b.Issue.ShortID = displayRef
	} else {
		b.Issue.ShortID, displayProject, err = cli.IssueRefAndProjectForOutput(cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: client}, pid, ref.ProjectName,
			cli.IssueIdentityForOutput{ProjectID: b.Issue.ProjectID, UID: b.Issue.UID, ShortID: b.Issue.ShortID})
		if err != nil {
			return err
		}
	}
	b.Recurrence = recurrence
	view := showView{comments: opts.Comments, oneComment: opts.Comment != ""}
	if view.oneComment {
		c, err := pickShowComment(b, ref.ProjectName, opts.Comment)
		if err != nil {
			return err
		}
		b.Comments, b.CommentsTruncated = []cliShowComment{c}, false
	}
	if mode == cli.OutputAgent {
		view.agent = cli.ResolveAgentOutput(func(message string) {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+message)
		})
		if b.CommentsTruncated && len(b.Comments) > 0 {
			commands, err := cli.RetryCommand(cmd, "show", []string{"--since", threadNextSince(b, ref.ProjectName, opts.Selectors.Thread)}, []string{"thread", "kind", "comments"})
			if err != nil {
				return err
			}
			view.next = commands.POSIX
			if runtime.GOOS == "windows" {
				view.next = commands.PowerShell
			}
		}
		// The daemon, project and workspace the user gave carry over, and the
		// issue is named with a project so the command finds it from any
		// directory (kata next has no issue argument of its own).
		set := []string{"--comment", "last"}
		target := cli.QualifiedIssueRef(b.Issue.ShortID, displayProject)
		if displayProject == "" {
			// No current project to name: repeat the ref this read resolved, in
			// the project it resolved through. A move can change the short ID,
			// so the current one may name another issue there; the parser
			// rejects project#<UID>, so a UID takes --project instead.
			target = cli.QualifiedIssueRef(ref.RefForAPI, ref.ProjectName)
			if parsed, err := shortid.Parse(ref.RefForAPI); err == nil && parsed.ULID != "" {
				target = ref.RefForAPI
				if !cmd.Flags().Changed("project") {
					set = append(set, "--project", ref.ProjectName)
				}
			}
		}
		commands, err := cli.RetryCommandArgs(cmd, "show", set, nil, []string{target})
		if err != nil {
			return err
		}
		view.newest = commands.POSIX
		if runtime.GOOS == "windows" {
			view.newest = commands.PowerShell
		}
		var trailing bytes.Buffer
		if err := printBrief(&trailing, packet, view.agent.LineWidth); err != nil {
			return err
		}
		view.trailing = trailing.Len()
		if err := printShowAgent(cmd.OutOrStdout(), b, subjectProject, agentOperation, view); err != nil {
			return err
		}
		_, err = trailing.WriteTo(cmd.OutOrStdout())
		return err
	}
	out := cmd.OutOrStdout()
	terminal, shouldRender := cli.OutputTerminal(out)
	if !opts.Render || !shouldRender {
		if err := printShowHuman(out, b, subjectProject, nil, view); err != nil {
			return err
		}
		return printBrief(out, packet, view.agent.LineWidth)
	}

	display, err := config.ReadDisplayConfig()
	if err != nil {
		return err
	}
	rows := cli.NewRowRenderer(out)
	width := cli.TerminalWidth(terminal)
	renderer := cli.ConfiguredShowMarkdownRenderer(display, rows)
	return renderAndPrintShowHuman(
		cmd.Context(), rows.Downsample(out), b, subjectProject, renderer, width, view,
	)
}

// pickShowComment returns --comment's comment: the newest for "last", else the
// one the reference names in the thread the daemon read for it.
func pickShowComment(b showResponseForCLI, project, input string) (cliShowComment, error) {
	if input == "last" {
		if len(b.Comments) == 0 {
			return cliShowComment{}, &cli.Error{Message: b.Issue.ShortID + " has no comments", Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound}
		}
		return b.Comments[len(b.Comments)-1], nil
	}
	if c, ok := shownComment(b, project, input); ok {
		return c, nil
	}
	return cliShowComment{}, &cli.Error{Message: fmt.Sprintf("--comment %q: comment not found", input), Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound}
}

// shownComment finds the comment a reference names among those the daemon
// returned, by the rules the daemon resolved it with. A reference qualified
// with a project already passed the daemon's project check, which compares it
// with the issue's current project, not the one the issue ref named.
func shownComment(b showResponseForCLI, project, input string) (cliShowComment, bool) {
	if parsed, err := commentref.Parse(input); err == nil && parsed.Project != "" {
		project = parsed.Project
	}
	records := make([]commentref.Record, len(b.Comments))
	for i, c := range b.Comments {
		records[i].UID = c.UID
		records[i].IssueUID = cmp.Or(c.IssueUID, b.Issue.UID)
		records[i].IssueShortID = c.IssueShortID
	}
	found, err := commentref.Resolve(records, b.Issue.UID, input, project)
	if err != nil {
		return cliShowComment{}, false
	}
	return b.Comments[slices.IndexFunc(b.Comments, func(c cliShowComment) bool { return c.UID == found.UID })], true
}

// threadNextSince is the --since reference that continues a capped thread:
// the last comment shown other than the thread's root, which the daemon keeps
// in the page even when its timestamp sorts it after replies it left out.
func threadNextSince(b showResponseForCLI, project, thread string) string {
	root, _ := shownComment(b, project, thread)
	last := b.Comments[len(b.Comments)-1]
	for _, c := range slices.Backward(b.Comments) {
		if c.UID != root.UID {
			last = c
			break
		}
	}
	return cmp.Or(commentref.HandleForIssue(last.Handle, last.IssueUID, last.IssueShortID, b.Issue.UID), last.UID)
}

func printShowHuman(
	out io.Writer,
	b showResponseForCLI,
	subjectProject string,
	rendered *renderedShowFields,
	view showView,
) error {
	status := b.Issue.Status
	if status == "closed" {
		status = cli.ClosedStatusLabel(b.Issue.ClosedReason, cli.SuccessorDisplay(b.Issue.Successor, subjectProject))
	}
	if _, err := fmt.Fprintf(out, "%s  %s  [%s]  by %s\n",
		b.Issue.ShortID,
		textsafe.Line(b.Issue.Title),
		status,
		textsafe.Line(authorname.Display(b.Issue.Author))); err != nil {
		return err
	}
	if attribution := showCreationAttribution(b.Issue.AttributionView, b.Issue.Author); attribution != "" {
		if _, err := fmt.Fprintln(out, "creation: "+attribution); err != nil {
			return err
		}
	}
	if b.Issue.Owner != nil && *b.Issue.Owner != "" {
		if _, err := fmt.Fprintf(out, "owner: %s%s\n", textsafe.Line(*b.Issue.Owner),
			assignmentExpiryTimeSuffix(b.Issue.AssignmentExpiresOn)); err != nil {
			return err
		}
	}
	if err := printShowClaimLines(out, b.Lease, b.PendingLeases, b.LeaseHubNow); err != nil {
		return err
	}
	if err := printShowClaimViolationLines(out, b.LeaseViolations); err != nil {
		return err
	}
	if b.Recurrence != nil {
		if _, err := fmt.Fprintln(out, recurrenceLine(b.Recurrence, b.Issue.UID, b.Issue.Status, b.Issue.ClosedReason)); err != nil {
			return err
		}
	}
	if b.Verification != nil {
		if _, err := fmt.Fprintln(out, "Verification: "+verificationSummary(*b.Verification)); err != nil {
			return err
		}
	}
	if b.Issue.Body != "" && !view.oneComment {
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
		if rendered != nil {
			for _, line := range rendered.body {
				if _, err := fmt.Fprintln(out, line); err != nil {
					return err
				}
			}
		} else {
			if _, err := fmt.Fprintln(out, textsafe.Block(b.Issue.Body)); err != nil {
				return err
			}
		}
	}
	if len(b.Comments) > 0 && view.comments == "index" {
		if _, err := fmt.Fprintln(out, "\n--- comment index ---"); err != nil {
			return err
		}
		for _, c := range b.Comments {
			identity := cmp.Or(commentref.HandleForIssue(c.Handle, c.IssueUID, c.IssueShortID, b.Issue.UID), c.UID)
			if _, err := fmt.Fprintf(out, "%s  %s  %s  %d bytes  %s\n", textsafe.Line(identity),
				textsafe.Line(authorname.Display(c.Author)), textsafe.Line(c.CreatedAt), len(c.Body), commentExcerpt(c.Body)); err != nil {
				return err
			}
		}
	}
	if len(b.Comments) > 0 && view.comments != "index" && view.comments != "none" {
		if _, err := fmt.Fprintln(out, "\n--- comments ---"); err != nil {
			return err
		}
		for i, c := range b.Comments {
			if attribution := showCreationAttribution(c.AttributionView, c.Author); attribution != "" {
				if _, err := fmt.Fprintln(out, "creation "+textsafe.Line(c.UID)+": "+attribution); err != nil {
					return err
				}
			}
			if err := printCommentAnnotations(out, c); err != nil {
				return err
			}
			prefix := showCommentPrefix(showCommentIdentity(c, b.Issue.UID), c.Author, db.CommentDisplayContribution(c.AttributedTeammate, c.Teammate))
			if rendered != nil {
				if err := writeRenderedPrefixedLines(out, prefix, rendered.comments[i]); err != nil {
					return err
				}
				continue
			}
			if _, err := fmt.Fprintf(out, "%s%s\n", prefix, textsafe.Block(c.Body)); err != nil {
				return err
			}
		}
	}
	if b.CommentsTruncated {
		if _, err := fmt.Fprintln(out, "Comments truncated at 50; narrow the thread with --kind or --since."); err != nil {
			return err
		}
	}
	if len(b.Labels) > 0 {
		if _, err := fmt.Fprintln(out, "\n--- labels ---"); err != nil {
			return err
		}
		parts := make([]string, 0, len(b.Labels))
		for _, l := range b.Labels {
			parts = append(parts, textsafe.Line(l.Label))
		}
		if _, err := fmt.Fprintln(out, strings.Join(parts, ", ")); err != nil {
			return err
		}
	}
	if len(b.Links) > 0 {
		if _, err := fmt.Fprintln(out, "\n--- links ---"); err != nil {
			return err
		}
		for _, l := range b.Links {
			label, other := linkLabelFromPOV(l.Type, b.Issue.UID, subjectProject, l.From, l.To)
			if _, err := fmt.Fprintf(out, "%s: %s\n", label, other); err != nil {
				return err
			}
		}
	}
	md := b.Issue.Metadata
	items := showChecklist(md)
	if len(items) > 0 {
		md = maps.Clone(md)
		delete(md, "checklist")
		// The IDs below feed guarded edits, so print the revision to pass to --if-match.
		if _, err := fmt.Fprintf(out, "\n--- checklist ---\nrevision: rev-%d\n", b.Issue.Revision); err != nil {
			return err
		}
		for _, item := range items {
			mark := " "
			if *item.Done {
				mark = "x"
			}
			if _, err := fmt.Fprintf(out, "[%s] %s %s\n", mark, item.ID, textsafe.Line(*item.Text)); err != nil {
				return err
			}
		}
	}
	if len(md) > 0 {
		if _, err := fmt.Fprintln(out, "\n--- metadata ---"); err != nil {
			return err
		}
		for _, kv := range sortedMetadata(md) {
			if _, err := fmt.Fprintf(out, "%s = %s\n",
				textsafe.Line(kv.key), textsafe.Line(kv.value)); err != nil {
				return err
			}
		}
	}
	return printShowAttachmentEvidence(out, b)
}

func writeRenderedPrefixedLines(w io.Writer, prefix string, lines []string) error {
	if len(lines) == 0 {
		_, err := fmt.Fprintln(w, prefix)
		return err
	}
	if _, err := fmt.Fprintln(w, prefix+lines[0]); err != nil {
		return err
	}
	indent := strings.Repeat(" ", ansi.StringWidth(prefix))
	for _, line := range lines[1:] {
		if _, err := fmt.Fprintln(w, indent+line); err != nil {
			return err
		}
	}
	return nil
}

// Malformed checklists stay visible as raw metadata.
func showChecklist(md map[string]jsontext.Value) []metadata.ChecklistItem {
	raw, ok := md["checklist"]
	if !ok {
		return nil
	}
	items, _ := metadata.ParseChecklist(raw)
	return items
}

// metadataKV is one rendered metadata entry: the flat key and its value as
// compact JSON (a string value renders with quotes, e.g. "feature/x").
type metadataKV struct {
	key   string
	value string
}

// sortedMetadata returns the metadata map's entries sorted by key for a stable
// render order, each value rendered as compact JSON.
func sortedMetadata(md map[string]jsontext.Value) []metadataKV {
	keys := make([]string, 0, len(md))
	for k := range md {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]metadataKV, 0, len(keys))
	for _, k := range keys {
		out = append(out, metadataKV{key: k, value: compactJSON(md[k])})
	}
	return out
}

// compactJSON renders raw as compact JSON, falling back to the verbatim bytes
// when compaction fails (raw is always valid JSON from the daemon, so the
// fallback is defensive).
func compactJSON(raw jsontext.Value) string {
	buf := raw.Clone()
	if err := buf.Compact(); err != nil {
		return string(raw)
	}
	return buf.String()
}

// showResponseForCLI is the show command's decode of the daemon's show
// response. It is shared by both the human and agent renderers; the
// federation lease fields are zero when the issue is not federated.
type showResponseForCLI struct {
	TimedClaimActor string           `json:"timed_claim_actor"`
	Verification    *db.Verification `json:"verification"`
	CloseEvidence   []db.Evidence    `json:"close_evidence"`
	Issue           struct {
		ProjectID    int64                `json:"project_id"`
		ShortID      string               `json:"short_id"`
		UID          string               `json:"uid"`
		Title        string               `json:"title"`
		Body         string               `json:"body"`
		Status       string               `json:"status"`
		Author       string               `json:"author"`
		ClosedReason *string              `json:"closed_reason"`
		Successor    *cli.SuccessorForCLI `json:"successor"`
		db.AttributionView
		Owner               *string                   `json:"owner"`
		AssignmentExpiresOn *time.Time                `json:"assignment_expires_on"`
		Priority            *int64                    `json:"priority"`
		Revision            int64                     `json:"revision"`
		ContentRevision     *int64                    `json:"content_revision"`
		Metadata            map[string]jsontext.Value `json:"metadata"`
	} `json:"issue"`
	Comments          []cliShowComment `json:"comments"`
	CommentsTruncated bool             `json:"comments_truncated"`
	Labels            []struct {
		Label string `json:"label"`
	} `json:"labels"`
	Links []struct {
		Type string             `json:"type"`
		From cli.LinkPeerForCLI `json:"from"`
		To   cli.LinkPeerForCLI `json:"to"`
	} `json:"links"`
	Lease           *claimForShowCLI       `json:"lease"`
	PendingLeases   []pendingClaimForCLI   `json:"pending_leases"`
	LeaseHubNow     *time.Time             `json:"lease_hub_now"`
	LeaseViolations []claimViolationForCLI `json:"lease_violations"`
	Recurrence      *recurrenceView        `json:"-"`
}

type cliShowComment struct {
	AttributedTeammate *string `json:"attributed_teammate,omitempty"`
	db.AttributionView
	UID                string            `json:"uid"`
	Author             string            `json:"author"`
	Body               string            `json:"body"`
	CreatedAt          string            `json:"created_at"`
	EditedAt           string            `json:"edited_at,omitempty"`
	Handle             string            `json:"handle,omitempty"`
	IssueUID           string            `json:"issue_uid,omitempty"`
	IssueShortID       string            `json:"issue_short_id,omitempty"`
	Reply              *commentref.Link  `json:"reply,omitempty"`
	Backlinks          []commentref.Link `json:"backlinks,omitempty"`
	BacklinksTruncated bool              `json:"backlinks_truncated,omitempty"`
}

func showCommentIdentity(c cliShowComment, issueUID string) string {
	if c.Handle == "" {
		return c.UID
	}
	h := commentref.HandleForIssue(c.Handle, c.IssueUID, c.IssueShortID, issueUID)
	return h + " (" + c.UID + ")"
}
func printCommentAnnotations(w io.Writer, c cliShowComment) error {
	if c.EditedAt != "" {
		if _, err := fmt.Fprintln(w, "  (edited)"); err != nil {
			return err
		}
	}
	if c.Reply != nil {
		r := c.Reply
		label := r.Handle
		if label == "" {
			label = "(" + r.Status + ")"
		}
		author := ""
		if r.Author != "" {
			author = " (" + commentAttribution(r.Author, db.CommentDisplayContribution(r.AttributedTeammate, r.Teammate)) + ")"
		}
		if r.Status != "" && r.Handle != "" {
			author += " (" + r.Status + ")"
		}
		if r.TargetEdited {
			author += " (target edited)"
		}
		if _, err := fmt.Fprintln(w, "  ↳ "+textsafe.Line(r.Kind+" "+label+author)); err != nil {
			return err
		}
	}
	if len(c.Backlinks) > 0 {
		labels := make([]string, 0, len(c.Backlinks))
		for _, r := range c.Backlinks {
			labels = append(labels, r.Kind+" "+r.Handle)
		}
		if _, err := fmt.Fprintln(w, "  ← "+textsafe.Line(strings.Join(labels, ", "))); err != nil {
			return err
		}
	}
	if c.BacklinksTruncated {
		if _, err := fmt.Fprintln(w, "  More replies may be available."); err != nil {
			return err
		}
	}
	return nil
}

type renderedShowFields struct {
	body     []string
	comments [][]string
}

func renderShowFields(
	ctx context.Context,
	response showResponseForCLI,
	renderer cli.ShowMarkdownRenderer,
	width int,
	view showView,
) (renderedShowFields, error) {
	fields := renderedShowFields{comments: make([][]string, len(response.Comments))}
	if response.Issue.Body != "" && !view.oneComment {
		rendered, err := renderer.Render(
			ctx, cli.MarkdownDescription, textsafe.Block(response.Issue.Body), width,
		)
		if err != nil {
			return renderedShowFields{}, err
		}
		fields.body = markdownrender.ANSIWrappedLines(rendered, width)
	}
	for i, comment := range response.Comments {
		if comment.Body == "" || view.comments == "index" || view.comments == "none" {
			continue
		}
		prefix := showCommentPrefix(showCommentIdentity(comment, response.Issue.UID), comment.Author, db.CommentDisplayContribution(comment.AttributedTeammate, comment.Teammate))
		fieldWidth := max(1, width-ansi.StringWidth(prefix))
		rendered, err := renderer.Render(
			ctx, cli.MarkdownComment, textsafe.Block(comment.Body), fieldWidth,
		)
		if err != nil {
			return renderedShowFields{}, err
		}
		fields.comments[i] = markdownrender.ANSIWrappedLines(rendered, fieldWidth)
	}
	return fields, nil
}

func renderAndPrintShowHuman(
	ctx context.Context,
	out io.Writer,
	response showResponseForCLI,
	subjectProject string,
	renderer cli.ShowMarkdownRenderer,
	width int,
	view showView,
) error {
	rendered, err := renderShowFields(ctx, response, renderer, width, view)
	if err != nil {
		return err
	}
	return printShowHuman(out, response, subjectProject, &rendered, view)
}

func showCommentPrefix(uid, author, teammate string) string {
	return textsafe.Line(uid) + " " + textsafe.Line(commentAttribution(author, teammate)) + ": "
}

// The daemon verifies stored receipts. Pending and legacy source labels never
// supply accountable identity, including responses with stray actor fields.
func showCreationAttribution(view db.AttributionView, author string) string {
	if view.Verification == "" {
		return ""
	}
	state := view.Verification
	if state != "verified" && state != "pending" {
		state = "legacy"
	}
	source := view.SourceActor
	if source == "" {
		source = author
	}
	value := "attribution=" + state + " source=" + textsafe.Line(commentAttribution(source, view.Teammate))
	if state == "verified" && view.AccountableActor != "" {
		value += " accountable=" + textsafe.Line(authorname.Display(view.AccountableActor))
	}
	return value
}

func commentAttribution(author, teammate string) string {
	author = authorname.Display(author)
	if teammate == "" {
		return author
	}
	return author + " / " + teammate
}

// printShowAgent writes the agent record. The fields and body go to head and
// everything after them to tail, so the comment index can go between them
// once the whole record's size is known.
func printShowAgent(out io.Writer, b showResponseForCLI, subjectProject, operation string, view showView) error {
	var head, tail bytes.Buffer
	var w io.Writer = &head
	if _, err := fmt.Fprintf(w, "OK %s %s\n", operation, cli.AgentValue(b.Issue.ShortID)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Issue: %s %s\n", cli.AgentValue(b.Issue.ShortID), cli.AgentValue(b.Issue.Title)); err != nil {
		return err
	}
	if b.Issue.Status != "" {
		if err := cli.WriteAgentField(w, "Status", cli.AgentValue(b.Issue.Status)); err != nil {
			return err
		}
	}
	if b.Issue.ClosedReason != nil && *b.Issue.ClosedReason != "" {
		if err := cli.WriteAgentField(w, "Reason", cli.AgentValue(*b.Issue.ClosedReason)); err != nil {
			return err
		}
	}
	if successor := cli.SuccessorDisplay(b.Issue.Successor, subjectProject); successor != "" {
		if err := cli.WriteAgentField(w, "Successor", cli.AgentValue(successor)); err != nil {
			return err
		}
	}
	if b.Issue.Owner != nil && *b.Issue.Owner != "" {
		if err := cli.WriteAgentField(w, "Owner", cli.AgentValue(*b.Issue.Owner)); err != nil {
			return err
		}
	}
	if b.Issue.AssignmentExpiresOn != nil {
		if err := cli.WriteAgentField(w, "Assignment-Expires-On",
			cli.AgentValue(b.Issue.AssignmentExpiresOn.UTC().Format(time.RFC3339Nano))); err != nil {
			return err
		}
	}
	if len(b.Labels) > 0 {
		labels := make([]string, 0, len(b.Labels))
		for _, l := range b.Labels {
			labels = append(labels, l.Label)
		}
		if err := cli.WriteAgentField(w, "Labels", cli.AgentValue(strings.Join(labels, ","))); err != nil {
			return err
		}
	}
	if b.Issue.Priority != nil {
		if err := cli.WriteAgentField(w, "Priority", fmt.Sprint(*b.Issue.Priority)); err != nil {
			return err
		}
	}
	if b.Recurrence != nil {
		if err := cli.WriteAgentField(w, "Repeat", cli.AgentValue(recurrenceLine(b.Recurrence, b.Issue.UID, b.Issue.Status, b.Issue.ClosedReason))); err != nil {
			return err
		}
	}
	if attribution := showCreationAttribution(b.Issue.AttributionView, b.Issue.Author); attribution != "" {
		if err := cli.WriteAgentField(w, "Creation", cli.AgentValue(attribution)); err != nil {
			return err
		}
	}
	if err := cli.WriteAgentField(w, "Revision", fmt.Sprint(b.Issue.Revision)); err != nil {
		return err
	}
	if revision := b.Issue.ContentRevision; revision != nil {
		if err := cli.WriteAgentField(w, "Content-Revision", fmt.Sprint(*revision)); err != nil {
			return err
		}
	}
	if b.Verification != nil {
		if _, err := fmt.Fprintln(w, "Verification: "+verificationSummary(*b.Verification)); err != nil {
			return err
		}
	}
	// Agent format v1 keeps the raw metadata row, even for an empty checklist.
	md := b.Issue.Metadata
	if len(md) > 0 {
		if _, err := fmt.Fprintln(w, "Metadata:"); err != nil {
			return err
		}
		for _, kv := range sortedMetadata(md) {
			if err := cli.WriteAgentKVRow(w,
				cli.AgentRowField("key", kv.key),
				cli.AgentRowField("value", kv.value),
			); err != nil {
				return err
			}
		}
	}
	if items := showChecklist(md); len(items) > 0 {
		if _, err := fmt.Fprintln(w, "Checklist:"); err != nil {
			return err
		}
		for _, item := range items {
			if err := cli.WriteAgentKVRow(w,
				cli.AgentRowField("id", item.ID),
				cli.AgentRowField("done", strconv.FormatBool(*item.Done)),
				cli.AgentRowField("text", *item.Text),
			); err != nil {
				return err
			}
		}
	}
	if err := printShowAttachmentEvidence(w, b); err != nil {
		return err
	}
	if err := printShowAgentLeaseLines(w, b.Lease, b.PendingLeases, b.LeaseHubNow); err != nil {
		return err
	}
	if err := printShowAgentLeaseViolationLines(w, b.LeaseViolations); err != nil {
		return err
	}
	if !view.oneComment {
		if _, err := fmt.Fprint(w, "Body:\n", cli.AgentFencedText(b.Issue.Body, view.agent.LineWidth)); err != nil {
			return err
		}
	}
	w = &tail
	if len(b.Comments) > 0 && view.comments != "index" && view.comments != "none" {
		if _, err := fmt.Fprintln(w, "Comments:"); err != nil {
			return err
		}
		for _, c := range b.Comments {
			fields := []cli.AgentField{
				cli.AgentRowField("uid", c.UID),
				cli.AgentRowField("author", authorname.Display(c.Author)),
			}
			if c.Handle != "" {
				fields = append(fields, cli.AgentRowField("handle", commentref.HandleForIssue(c.Handle, c.IssueUID, c.IssueShortID, b.Issue.UID)))
			}
			if c.IssueUID != "" {
				fields = append(fields, cli.AgentRowField("issue_uid", c.IssueUID), cli.AgentRowField("issue_short_id", c.IssueShortID))
			}
			if c.EditedAt != "" {
				fields = append(fields, cli.AgentRowField("edited_at", c.EditedAt))
			}
			if c.AttributedTeammate != nil {
				fields = append(fields, cli.AgentRowField("attributed_teammate", db.LegacyDisplayContribution(*c.AttributedTeammate)))
			}
			if c.Teammate != "" {
				fields = append(fields, cli.AgentRowField("teammate", c.Teammate))
			}
			if attribution := showCreationAttribution(c.AttributionView, c.Author); attribution != "" {
				fields = append(fields, cli.AgentRowField("creation", attribution))
			}
			fields = append(fields, cli.AgentRowField("created_at", c.CreatedAt))
			if c.BacklinksTruncated {
				fields = append(fields, cli.AgentRowField("backlinks_truncated", "true"))
			}
			fields = append(fields, cli.AgentRowField("author_filter", c.Author))
			if err := cli.WriteAgentKVRow(w, fields...); err != nil {
				return err
			}
			if c.Reply != nil {
				r := c.Reply
				if _, err := fmt.Fprint(w, "reply "); err != nil {
					return err
				}
				if err := cli.WriteAgentKVRow(w, cli.AgentRowField("kind", r.Kind), cli.AgentRowField("uid", r.UID), cli.AgentRowField("handle", r.Handle), cli.AgentRowField("author", authorname.Display(r.Author)), cli.AgentRowField("status", r.Status), cli.AgentRowField("target_edited", fmt.Sprint(r.TargetEdited))); err != nil {
					return err
				}
			}
			for _, r := range c.Backlinks {
				if _, err := fmt.Fprint(w, "backlink "); err != nil {
					return err
				}
				if err := cli.WriteAgentKVRow(w, cli.AgentRowField("kind", r.Kind), cli.AgentRowField("uid", r.UID), cli.AgentRowField("handle", r.Handle)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprint(w, cli.AgentFencedText(c.Body, view.agent.LineWidth)); err != nil {
				return err
			}
		}
	}
	if b.CommentsTruncated {
		if err := cli.WriteAgentField(w, "Comments truncated", "true"); err != nil {
			return err
		}
		if view.next != "" {
			if err := cli.WriteAgentField(w, "Next", view.next); err != nil {
				return err
			}
		}
	}
	if len(b.Links) > 0 {
		if _, err := fmt.Fprintln(w, "Links:"); err != nil {
			return err
		}
		for _, l := range b.Links {
			label, other := linkLabelFromPOV(l.Type, b.Issue.UID, subjectProject, l.From, l.To)
			if err := cli.WriteAgentKVRow(w,
				cli.AgentRowField("type", label),
				cli.AgentRowField("issue", other),
			); err != nil {
				return err
			}
		}
	}
	threshold := view.agent.IndexThreshold
	index := len(b.Comments) > 0 && !view.oneComment && (view.comments == "index" ||
		view.comments != "none" && threshold > 0 && head.Len()+tail.Len()+view.trailing > threshold)
	if _, err := head.WriteTo(out); err != nil {
		return err
	}
	if index {
		if err := writeAgentCommentIndex(out, b, view.newest); err != nil {
			return err
		}
	}
	_, err := tail.WriteTo(out)
	return err
}

// writeAgentCommentIndex lists the comments one row each, without bodies, so
// an agent whose harness cut a long record can fetch the one it needs with
// newest, the command that reads the newest comment.
func writeAgentCommentIndex(w io.Writer, b showResponseForCLI, newest string) error {
	if _, err := fmt.Fprintln(w, "Comment-Index:"); err != nil {
		return err
	}
	for _, c := range b.Comments {
		handle := commentref.HandleForIssue(c.Handle, c.IssueUID, c.IssueShortID, b.Issue.UID)
		fields := []cli.AgentField{
			cli.AgentOptionalRowField("handle", &handle),
			cli.AgentRowField("uid", c.UID),
			cli.AgentRowField("author", authorname.Display(c.Author)),
			cli.AgentRowField("created_at", c.CreatedAt),
			cli.AgentRowField("bytes", strconv.Itoa(len(c.Body))),
		}
		if c.Reply != nil {
			fields = append(fields, cli.AgentRowField("reply_kind", c.Reply.Kind), cli.AgentOptionalRowField("reply_to", &c.Reply.Handle))
		}
		excerpt := commentExcerpt(c.Body)
		fields = append(fields, cli.AgentOptionalRowField("excerpt", &excerpt), cli.AgentOptionalRowField("edited_at", &c.EditedAt))
		if c.Reply != nil && c.Reply.TargetEdited {
			fields = append(fields, cli.AgentRowField("target_edited", "true"))
		}
		if err := cli.WriteAgentKVRow(w, fields...); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "Hint: %s prints the issue's newest comment; put a handle from this index in place of last to read another\n", newest)
	return err
}

// commentExcerpt is the first 80 bytes of a comment's first line.
func commentExcerpt(body string) string {
	line, _, _ := strings.Cut(textsafe.Block(body), "\n")
	line = strings.TrimSpace(line)
	return line[:cli.RuneFloor(line, 80)]
}

func assignmentExpiryTimeSuffix(expiresOn *time.Time) string {
	if expiresOn == nil {
		return ""
	}
	return " until " + expiresOn.UTC().Format(time.RFC3339Nano)
}

func printShowAgentLeaseLines(
	w io.Writer,
	claim *claimForShowCLI,
	pending []pendingClaimForCLI,
	hubNow *time.Time,
) error {
	if claim != nil {
		if err := cli.WriteAgentKVRow(w,
			cli.AgentRowField("lease", "active"),
			cli.AgentRowField("holder", claim.Holder),
			cli.AgentRowField("holder_instance", claim.HolderInstanceUID),
			cli.AgentRowField("kind", showClaimKind(claim, hubNow)),
		); err != nil {
			return err
		}
	}
	for _, p := range pending {
		if err := cli.WriteAgentKVRow(w,
			cli.AgentRowField("lease", "pending"),
			cli.AgentRowField("holder", p.Holder),
		); err != nil {
			return err
		}
	}
	return nil
}

func printShowAgentLeaseViolationLines(w io.Writer, violations []claimViolationForCLI) error {
	for _, v := range violations {
		if err := cli.WriteAgentKVRow(w,
			cli.AgentRowField("lease_violation", v.At.UTC().Format(time.RFC3339)),
			cli.AgentRowField("event", v.OffendingEventType),
			cli.AgentRowField("actor", authorname.Display(v.Actor)),
			cli.AgentRowField("offending_instance", v.OffendingOriginInstanceUID),
			cli.AgentRowField("reason", v.Reason),
		); err != nil {
			return err
		}
	}
	return nil
}

type claimForShowCLI struct {
	Holder            string     `json:"holder"`
	HolderInstanceUID string     `json:"holder_instance_uid"`
	ClaimKind         string     `json:"claim_kind"`
	ExpiresAt         *time.Time `json:"expires_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type pendingClaimForCLI struct {
	Holder      string    `json:"holder"`
	RequestedAt time.Time `json:"requested_at"`
}

type claimViolationForCLI struct {
	OffendingEventType         string    `json:"offending_event_type"`
	OffendingOriginInstanceUID string    `json:"offending_origin_instance_uid"`
	Actor                      string    `json:"actor"`
	Reason                     string    `json:"reason"`
	At                         time.Time `json:"at"`
}

func printShowClaimLines(
	out interface {
		Write([]byte) (int, error)
	},
	claim *claimForShowCLI,
	pending []pendingClaimForCLI,
	hubNow *time.Time,
) error {
	if claim != nil {
		if _, err := fmt.Fprintf(out, "lease: %s from instance %s (%s)\n",
			textsafe.Line(claim.Holder),
			textsafe.Line(claim.HolderInstanceUID),
			showClaimKind(claim, hubNow)); err != nil {
			return err
		}
	}
	for _, p := range pending {
		if _, err := fmt.Fprintf(out, "lease: %s pending\n", textsafe.Line(p.Holder)); err != nil {
			return err
		}
	}
	return nil
}

func printShowClaimViolationLines(
	out interface {
		Write([]byte) (int, error)
	},
	violations []claimViolationForCLI,
) error {
	for _, v := range violations {
		if _, err := fmt.Fprintf(out, "lease violation: %s %s by %s from instance %s (%s)\n",
			v.At.UTC().Format(time.RFC3339),
			textsafe.Line(v.OffendingEventType),
			textsafe.Line(authorname.Display(v.Actor)),
			textsafe.Line(v.OffendingOriginInstanceUID),
			textsafe.Line(v.Reason)); err != nil {
			return err
		}
	}
	return nil
}

func showClaimKind(claim *claimForShowCLI, hubNow *time.Time) string {
	if claim.ClaimKind != "timed" || claim.ExpiresAt == nil {
		return "hard"
	}
	now := time.Now().UTC()
	if hubNow != nil && !hubNow.IsZero() {
		now = hubNow.UTC()
	}
	return fmt.Sprintf("timed, %s left", formatClaimTimeLeft(claim.ExpiresAt.Sub(now)))
}

func formatClaimTimeLeft(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= time.Hour:
		hours := int(d / time.Hour)
		minutes := int((d % time.Hour) / time.Minute)
		if minutes == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	default:
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
}

// peerRefForDisplay renders a peer's ref bare when its project is
// subjectProject, and qualified ("project#short_id") otherwise. An empty
// subjectProject qualifies every ref.
// QualifiedID embeds a project name — user-supplied data that can reach the
// DB unvalidated through crafted import envelopes — and this helper feeds
// human terminal sinks only (show link lines, create/edit echoes), so it
// sanitizes like every other user-authored field. JSON paths marshal the
// wire structs directly and keep the daemon's raw bytes.
func peerRefForDisplay(p linkPeerForCLI, subjectProject string) string {
	if p.Project != "" && p.Project != subjectProject {
		return textsafe.Line(p.QualifiedID)
	}
	return textsafe.Line(p.ShortID)
}

// linkLabelFromPOV returns the label and the OTHER endpoint's display ref,
// framed from the viewing issue's point of view. The display matches the
// relationship-flag vocabulary on `kata create` / `kata edit`: "parent" /
// "child" for the parent slot, "blocks" / "blocked-by" for the directed
// blocks edge, and "related" for the symmetric one. subjectProject
// is passed to peerRefForDisplay.
func linkLabelFromPOV(linkType, viewerUID, subjectProject string, from, to linkPeerForCLI) (label, other string) {
	if from.UID == viewerUID {
		switch linkType {
		case "parent":
			return "parent", cli.PeerRefForDisplay(to, subjectProject)
		case "blocks":
			return "blocks", cli.PeerRefForDisplay(to, subjectProject)
		case "related":
			return "related", cli.PeerRefForDisplay(to, subjectProject)
		default:
			return linkType, cli.PeerRefForDisplay(to, subjectProject)
		}
	}
	switch linkType {
	case "parent":
		return "child", cli.PeerRefForDisplay(from, subjectProject)
	case "blocks":
		return "blocked-by", cli.PeerRefForDisplay(from, subjectProject)
	case "related":
		return "related", cli.PeerRefForDisplay(from, subjectProject)
	default:
		return linkType, cli.PeerRefForDisplay(from, subjectProject)
	}
}

func verificationSummary(v db.Verification) string {
	parts := []string{}
	if v.Required {
		parts = append(parts, "required")
	}
	recordedConfirmation := false
	if len(v.Evidence) > 0 {
		recorded := make([]string, 0, len(v.Evidence))
		for _, e := range v.Evidence {
			recorded = append(recorded, e.Type+" "+textsafe.Line(e.Comment))
			recordedConfirmation = recordedConfirmation || e.Type == "confirmed"
		}
		parts = append(parts, "recorded at close: "+strings.Join(recorded, ", "))
	}
	if len(v.Confirmed) > 0 {
		handles := make([]string, 0, len(v.Confirmed))
		for _, c := range v.Confirmed {
			handles = append(handles, c.Comment)
		}
		noun := "confirmed claim"
		if len(handles) != 1 {
			noun += "s"
		}
		parts = append(parts, fmt.Sprintf("%d %s (%s)", len(handles), noun, textsafe.Line(strings.Join(handles, ", "))))
	}
	if recordedConfirmation && len(v.Confirmed) == 0 {
		parts = append(parts, "no current confirmed claims")
	}
	if len(v.OpenRefutations) > 0 {
		handles := make([]string, 0, len(v.OpenRefutations))
		for _, r := range v.OpenRefutations {
			handles = append(handles, r.Refutation+" -> "+r.Target)
		}
		noun := "open refutation"
		if len(handles) != 1 {
			noun += "s"
		}
		parts = append(parts, fmt.Sprintf("%d %s (%s)", len(handles), noun, textsafe.Line(strings.Join(handles, ", "))))
	}
	if len(parts) == 0 {
		return "no confirmed claims or open refutations"
	}
	return strings.Join(parts, "; ")
}

// Keep unrecognized daemon fields when enriching the raw show response.
func withShowContext(showBody []byte, rec *recurrenceView, packet *brief.Context) ([]byte, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(showBody, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = map[string]jsontext.Value{}
	}
	if rec != nil {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		fields["recurrence"] = encoded
	}
	if packet != nil {
		encoded, err := json.Marshal(packet)
		if err != nil {
			return nil, err
		}
		fields["context"] = encoded
	}
	return json.Marshal(fields, json.Deterministic(true))
}
