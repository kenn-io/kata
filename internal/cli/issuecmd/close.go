package issuecmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewCloseCmd builds the `kata close` command.
func NewCloseCmd() *cobra.Command {
	var (
		reason         string
		message        string
		evidence       []string
		dryRun         bool
		idempotencyKey string
		ifMatch        string

		sugarDone          bool
		sugarWontfix       bool
		sugarAuditNoChange bool
		sugarDuplicateOf   string
		sugarSupersededBy  string
		sugarConfirmed     []string
		sugarRefuted       []string
		sugarCommit        []string
		sugarPR            []string
		sugarTest          []string
		sugarReviewed      []string
		sugarFile          []string
		sugarDocbank       []string
	)
	cmd := &cobra.Command{
		Use:   "close <issue-ref>",
		Short: "close finished work with a reason, message, and evidence",
		Long: `Closing an issue asserts that the work it describes is complete.
This is a stronger claim than a comment. Provide evidence and a
substantive message.

Close each issue as soon as its work is verified, not in a batch at
the end. By default the daemon allows sibling close bursts when each
close has valid evidence and a substantive message. Operators can enable
stricter burst/prose throttling via
[close.throttle] enabled = true in <KATA_HOME>/config.toml.
Each successful CLI close prints a reminder that the close is a completion
claim and that the message and evidence should be specific to the issue.

If you have not completed and tested this work, or its PR is open and
not merged, do not close it. Instead, leave it open, update work.attention
and work.attention_msg with what remains, and add the needs-review label.
Closing removes the needs-review label.

Post a completion claim comment, then ask another teammate or author to
confirm or refute it. --confirmed c:<claim> is valid only with --done.
--refuted c:<claim> is valid only with --wontfix, --duplicate-of, or
--superseded-by. Cite the claim, not the verdict reply. Contested claims
support neither type. verify.required=true requires an explicit --confirmed
citation on --done.

The close message has a minimum length that depends on the reason:
    --done, --audit-no-change           at least 40 characters
    --duplicate-of, --superseded-by     at least 20 characters
    --wontfix                           at least 60 characters`,
		Example: `  kata close abc4 --done -m "Fixed Safari double-submit; go test ./auth passes." --commit <sha> --agent
  kata close abc4 --done -m "Docs updated and link check passes for the guide." --pr <url> --test "make docs-check" --agent
  kata close abc4 --done -m "Wrote and tested the restore runbook against a backup." --file docs:restore.md --agent
  kata close abc4 --duplicate-of d4ex -m "Same Safari race as d4ex." --agent`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("idempotency-key") && strings.TrimSpace(idempotencyKey) == "" {
				return &cli.Error{
					Message:  "--idempotency-key must not be blank",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			if err := cli.ValidateMetaIfMatchFlag(cmd, ifMatch); err != nil {
				return err
			}
			// Resolve sugar -> reason (with conflict checks). Multiple sugar
			// flags are mutually exclusive: a sequential switch would silently
			// keep the first match and drop the rest (`--done --wontfix` would
			// close as done without flagging the conflict).
			sugarSet := []string{}
			if sugarDone {
				sugarSet = append(sugarSet, "done")
			}
			if sugarWontfix {
				sugarSet = append(sugarSet, "wontfix")
			}
			if sugarAuditNoChange {
				sugarSet = append(sugarSet, "audit-no-change")
			}
			if sugarDuplicateOf != "" {
				sugarSet = append(sugarSet, "duplicate")
			}
			if sugarSupersededBy != "" {
				sugarSet = append(sugarSet, "superseded")
			}
			if len(sugarSet) > 1 {
				return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage,
					Message: fmt.Sprintf("flag conflict: multiple reason sugar flags set: %s", strings.Join(sugarSet, ", "))}
			}
			sugarReason := ""
			if len(sugarSet) == 1 {
				sugarReason = sugarSet[0]
			}
			if sugarReason != "" && reason != "" {
				return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage,
					Message: fmt.Sprintf("flag conflict: --reason=%s and corresponding sugar flag both set", reason)}
			}
			if sugarReason != "" {
				reason = sugarReason
			}
			if reason == "" {
				return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage,
					Message: "close needs a reason: --done (with --commit, --pr, --test, --reviewed, --file, or --docbank), --wontfix, --duplicate-of <ref>, --superseded-by <ref>, or --audit-no-change"}
			}

			// Resolve sugar -> evidence (appended to user-supplied --evidence values).
			for _, handle := range sugarConfirmed {
				evidence = append(evidence, "confirmed:"+handle)
			}
			for _, handle := range sugarRefuted {
				evidence = append(evidence, "refuted:"+handle)
			}
			for _, sha := range sugarCommit {
				evidence = append(evidence, "commit:"+sha)
			}
			for _, url := range sugarPR {
				evidence = append(evidence, "pr:"+url)
			}
			for _, command := range sugarTest {
				evidence = append(evidence, "test:"+command)
			}
			for _, p := range sugarReviewed {
				evidence = append(evidence, "reviewed-paths:"+p)
			}
			for _, file := range sugarFile {
				evidence = append(evidence, "file:"+file)
			}
			if sugarDuplicateOf != "" {
				evidence = append(evidence, "duplicate-of:"+sugarDuplicateOf)
			}
			if sugarSupersededBy != "" {
				evidence = append(evidence, "superseded-by:"+sugarSupersededBy)
			}

			parsed, err := parseEvidenceFlags(evidence)
			if err != nil {
				return err
			}
			if dup := findDuplicateEvidence(parsed); dup != "" {
				return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage,
					Message: fmt.Sprintf("flag conflict: duplicate evidence item %s (provided more than once via canonical and/or sugar)", dup)}
			}

			parsed, err = prepareCloseAttachments(cmd, args[0], reason, message, parsed, sugarDocbank, dryRun)
			if err != nil {
				return err
			}

			extra := map[string]any{
				"reason":   reason,
				"message":  message,
				"evidence": parsed,
				"dry_run":  dryRun,
			}
			// Route the dry-run banner to stderr only in human mode so
			// machine-parseable output modes stay unprefixed.
			if dryRun && cli.CurrentOutputMode() == cli.OutputHuman && !cli.Flags.Quiet {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "close: dry-run (no mutations will occur)")
			}
			headers := map[string]string{}
			if idempotencyKey != "" {
				headers["Idempotency-Key"] = idempotencyKey
			}
			if strings.TrimSpace(ifMatch) != "" {
				etag, err := cli.NormalizeMetaIfMatch(ifMatch)
				if err != nil {
					return err
				}
				headers["If-Match"] = etag
			}
			return runActionWithHeaders(cmd, args[0], "close", extra, headers)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "",
		"one of: done, wontfix, duplicate, superseded, audit-no-change")
	cmd.Flags().StringVarP(&message, "message", "m", "",
		"substantive message describing scope and verification")
	// StringArrayVar (not StringSliceVar) so commas inside a single
	// --evidence value survive intact: no-change-audit:<text> and
	// test:<cmd> often carry prose or shell snippets with commas, and
	// StringSliceVar would shred them into broken sub-items.
	cmd.Flags().StringArrayVar(&evidence, "evidence", nil,
		"typed evidence, repeatable: commit:<sha>, pr:<url>, test:<cmd>, "+
			"reviewed-paths:<path>, external:<account>, no-change-audit:<text>, "+
			"duplicate-of:<N>, superseded-by:<N>, confirmed:c:<claim>, refuted:c:<claim>, "+
			"attachment:<id-or-suffix>, file:<source>:<path>")
	cli.RegisterDryRunFlags(cmd, &dryRun,
		"validate without mutating; reports the would-be close event")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "",
		"send Idempotency-Key header for safe retry")
	cmd.Flags().StringVar(&ifMatch, "if-match", "",
		"expected issue revision (N or rev-N)")

	cmd.Flags().BoolVar(&sugarDone, "done", false, "sugar for --reason done")
	cmd.Flags().BoolVar(&sugarWontfix, "wontfix", false, "sugar for --reason wontfix")
	cmd.Flags().BoolVar(&sugarAuditNoChange, "audit-no-change", false, "sugar for --reason audit-no-change")
	cmd.Flags().StringVar(&sugarDuplicateOf, "duplicate-of", "", "sugar for --reason duplicate --evidence duplicate-of:<ref>")
	cmd.Flags().StringVar(&sugarSupersededBy, "superseded-by", "", "sugar for --reason superseded --evidence superseded-by:<ref>")
	cmd.Flags().StringArrayVar(&sugarConfirmed, "confirmed", nil, "cite an independently confirmed claim comment, repeatable")
	cmd.Flags().StringArrayVar(&sugarRefuted, "refuted", nil, "cite an independently refuted claim for wontfix, duplicate, or superseded, repeatable")
	cmd.Flags().StringArrayVar(&sugarCommit, "commit", nil, "sugar for --evidence commit:<sha>, repeatable")
	cmd.Flags().StringArrayVar(&sugarPR, "pr", nil, "sugar for --evidence pr:<url>, repeatable")
	cmd.Flags().StringArrayVar(&sugarTest, "test", nil, "sugar for --evidence test:<command>, repeatable")
	cmd.Flags().StringArrayVar(&sugarReviewed, "reviewed", nil, "sugar for --evidence reviewed-paths:<path>, repeatable")
	cmd.Flags().StringArrayVar(&sugarFile, "file", nil, "cite a file under a configured daemon root as <source>:<relative-path>, repeatable")
	cmd.Flags().StringArrayVar(&sugarDocbank, "docbank", nil, "link a Docbank node id or absolute path as done evidence, repeatable")
	cli.AddCommentFlag(cmd)
	cmd.Flags().SetNormalizeFunc(normalizeCloseBodyFlag)
	return cmd
}

// parseEvidenceFlags turns CLI strings like "commit:abc1234" into the wire
// shape expected by the daemon. reviewed-paths repeats are merged into a
// single evidence item with a paths array, per spec §3.3.
func parseEvidenceFlags(raw []string) ([]api.Evidence, error) {
	var out []api.Evidence
	var reviewedPaths []string
	seenReviewedPath := map[string]struct{}{}
	for _, s := range raw {
		before, after, ok := strings.Cut(s, ":")
		if !ok {
			return nil, evidenceValueError("evidence %q: expected <type>:<value>", s)
		}
		kind, value := api.EvidenceType(before), after
		switch kind {
		case api.EvidenceFile:
			source, path, ok := strings.Cut(value, ":")
			if !ok {
				return nil, evidenceValueError("file evidence requires source:path")
			}
			ref := db.FileEvidenceRef{Source: source, Path: path}
			if err := ref.ValidateRequest(); err != nil {
				return nil, evidenceValueError("%s", err)
			}
			out = append(out, api.Evidence{Type: api.EvidenceFile, File: &ref})
		case api.EvidenceConfirmed, api.EvidenceRefuted:
			out = append(out, api.Evidence{Type: kind, Comment: value})
		case api.EvidenceAttachment:
			if strings.TrimSpace(value) == "" {
				return nil, evidenceValueError("attachment requires an id or unique suffix")
			}
			out = append(out, api.Evidence{Type: kind, AttachmentID: value})
		case api.EvidenceCommit:
			out = append(out, api.Evidence{Type: kind, SHA: value})
		case api.EvidencePR:
			out = append(out, api.Evidence{Type: kind, URL: value})
		case api.EvidenceTest:
			out = append(out, api.Evidence{Type: kind, Command: value})
		case api.EvidenceReviewedPaths:
			if _, dup := seenReviewedPath[value]; dup {
				return nil, &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage,
					Message: fmt.Sprintf("evidence reviewed-paths:%s: duplicate path (provided more than once via canonical and/or sugar)", value)}
			}
			seenReviewedPath[value] = struct{}{}
			reviewedPaths = append(reviewedPaths, value)
		case api.EvidenceExternal:
			out = append(out, api.Evidence{Type: kind, Account: value})
		case api.EvidenceNoChangeAudit:
			out = append(out, api.Evidence{Type: kind, Rationale: value})
		case api.EvidenceDuplicateOf:
			if value == "" {
				return nil, evidenceValueError("evidence duplicate-of: expected issue ref, got empty value")
			}
			out = append(out, api.Evidence{Type: kind, IssueRef: value})
		case api.EvidenceSupersededBy:
			if value == "" {
				return nil, evidenceValueError("evidence superseded-by: expected issue ref, got empty value")
			}
			out = append(out, api.Evidence{Type: kind, IssueRef: value})
		default:
			return nil, evidenceValueError("evidence %q: unknown type %q", s, kind)
		}
	}
	if len(reviewedPaths) > 0 {
		out = append(out, api.Evidence{Type: api.EvidenceReviewedPaths, Paths: reviewedPaths})
	}
	return out, nil
}

func evidenceValueError(format string, args ...any) *cli.Error {
	return &cli.Error{
		Message:  fmt.Sprintf(format, args...),
		Kind:     cli.KindValidation,
		ExitCode: cli.ExitValidation,
	}
}

// runAction is shared by close and reopen. It resolves the issue reference,
// resolves the project, merges extra fields into the request body, and calls
// the daemon action endpoint. If --comment was passed on the command, the
// comment is appended in a separate POST after the action succeeds.
func runAction(cmd *cobra.Command, raw, action string, extra map[string]any) error {
	return runActionWithHeaders(cmd, raw, action, extra, nil)
}

func runActionWithHeaders(
	cmd *cobra.Command, raw, action string, extra map[string]any, headers map[string]string,
) error {
	comment, handle, err := cli.PrepareFollowupComment(cmd)
	if err != nil {
		return err
	}
	ctx, baseURL, pid, issue, err := cli.ResolveIssueRefForWrite(cmd, raw, extra["dry_run"] == true)
	if err != nil {
		return err
	}
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	body := map[string]any{"actor": actor}
	maps.Copy(body, extra)
	if action == "close" && len(headers) > 0 {
		body["retry_protocol"] = api.CloseRetryProtocol
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	if action == "close" {
		unconfigured := false
		if evidence, ok := body["evidence"].([]api.Evidence); ok && len(evidence) > 0 {
			ref, selection, noEntry := prepareCloseTranscript(ctx, cmd, baseURL, pid, issue, headers["Idempotency-Key"] != "")
			unconfigured = noEntry
			if ref != nil {
				body["transcript"] = ref
				if selection != nil {
					body["transcript_selection"] = selection
				}
			}
		}
		if err := dropUnrecordedTranscript(ctx, cmd, client, baseURL, body, unconfigured, headers["Idempotency-Key"] != ""); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var bs []byte
	var parent *generated.IssueRef
	var hints []cli.Hint
	switch action {
	case "close":
		var payload generated.CloseIssueBody
		if err := json.Unmarshal(encoded, &payload); err != nil {
			return err
		}
		options := &generated.CloseIssueRequestOptions{
			PathParams: &generated.CloseIssuePath{ProjectID: pid, Ref: issue.RefForAPI}, Body: &payload,
			Header: &generated.CloseIssueHeaders{},
		}
		if value, ok := headers["Idempotency-Key"]; ok {
			options.Header.IdempotencyKey = &value
		}
		if value, ok := headers["If-Match"]; ok {
			options.Header.IfMatch = &value
		}
		if cli.ReportsCLIUse(cmd) {
			options.Header.XKataSurface = new("cli")
		}
		response, callErr := apiClient.CloseIssueWithResponse(ctx, options)
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
		if body := response.JSON200; body != nil {
			parent = body.ParentReady
			if body.Successor != nil {
				for _, dep := range body.Unblocked {
					hints = append(hints, cli.Hint{Code: "dependent_unblocked", Message: fmt.Sprintf("this close unblocks %s; %s doesn't block it", dep.QualifiedID, body.Successor.QualifiedID)})
				}
			}
			// A repeat close succeeds but saves nothing. A replayed receipt saved
			// the first time, and a dry run never saves.
			if !body.Changed && (body.Reused == nil || !*body.Reused) && extra["dry_run"] != true {
				message, _ := extra["message"].(string)
				evidence, _ := extra["evidence"].([]api.Evidence)
				hint, err := alreadyClosedHint(cmd, raw, message, len(evidence) > 0)
				if err != nil {
					return err
				}
				hints = append(hints, hint)
			}
		}
		if result := response.JSON200; result != nil && result.Changed {
			closed := result.Issue
			if closed.RecurrenceID != nil && closed.ClosedReason != nil && *closed.ClosedReason != "done" {
				// Best effort: a token that may not list recurrences still closes the issue.
				if rec, err := recurrenceclient.Active(ctx, apiClient.Client, closed.ProjectID, closed.RecurrenceID); err == nil {
					if hint, ok := recurrenceStoppedHint(cmd, raw, rec, closed); ok {
						hints = append(hints, hint)
					}
				}
			}
		}
	case "reopen":
		var payload generated.ReopenIssueBody
		if err := json.Unmarshal(encoded, &payload); err != nil {
			return err
		}
		response, callErr := apiClient.ReopenIssueWithResponse(ctx, &generated.ReopenIssueRequestOptions{
			PathParams: &generated.ReopenIssuePath{ProjectID: pid, Ref: issue.RefForAPI}, Body: &payload,
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		bs = response.Body
	default:
		return fmt.Errorf("unknown issue action %q", action)
	}
	finish := func(commentErr error) error {
		if commentErr != nil && parent == nil && len(hints) == 0 {
			return commentErr
		}
		body, err := cli.ReportHint(cmd, bs, hints...)
		if err != nil {
			return errors.Join(commentErr, err)
		}
		return errors.Join(commentErr, cli.PrintMutationWithApplied(cmd, body, nil, issue.ProjectName))
	}
	if extra["dry_run"] == true {
		return finish(nil)
	}
	commentKey := ""
	if key := headers["Idempotency-Key"]; key != "" {
		commentKey = "close-comment:" + key
	}
	commentProjectID, commentIssueRef := pid, issue.RefForAPI
	if comment != "" && commentKey != "" {
		var response api.MutationResponse
		if err := json.Unmarshal(bs, &response.Body); err != nil {
			return fmt.Errorf("decode close response for follow-up comment: %w", err)
		}
		if response.Body.Issue.ProjectID <= 0 || response.Body.Issue.UID == "" {
			return fmt.Errorf("close response is missing the issue identity for the follow-up comment")
		}
		commentProjectID = response.Body.Issue.ProjectID
		commentIssueRef = response.Body.Issue.UID
		original := response.Body.OriginalEvent
		if original == nil {
			original = response.Body.Event
		}
		var contribution struct {
			Teammate string `json:"attributed_teammate"`
		}
		// A retry inherits a decodable committed value, including its absence.
		if original == nil && response.Body.Reused || original != nil && json.Unmarshal([]byte(original.Payload), &contribution) == nil {
			ctx = kataclient.WithTeammate(ctx, contribution.Teammate)
		}
	}
	commentErr := cli.PostFollowupCommentWithKey(
		ctx, client, baseURL, commentProjectID, commentIssueRef, actor, comment, handle, commentKey, bs,
	)
	if parent != nil && (!cli.Flags.Quiet || cli.CurrentOutputMode() == cli.OutputJSON) {
		blockers := parentBlockers(ctx, apiClient, pid, issue.ProjectName, parent)
		hints = append([]cli.Hint{parentReadyHint(parent.QualifiedID, blockers)}, hints...)
	}
	return finish(commentErr)
}

func recurrenceStoppedHint(cmd *cobra.Command, raw string, rec *recurrenceView, closed generated.Issue) (cli.Hint, bool) {
	if rec == nil || !rec.Stopped(closed.UID, closed.Status, closed.ClosedReason) {
		return cli.Hint{}, false
	}
	commands, err := cli.RetryCommandArgs(cmd, "reopen", nil, nil, []string{raw})
	if err != nil {
		return cli.Hint{}, false
	}
	command := commands.POSIX
	if runtime.GOOS == "windows" {
		command = commands.PowerShell
	}
	return cli.Hint{Code: "recurrence_stopped", Message: fmt.Sprintf("no next task was created for %s, because only closing as done continues the series. To resume it, run `%s`, then close the task with --done and evidence (such as --commit, --pr, or --reviewed) when the work is finished", textsafe.Line(*rec.NextOccurrenceKey), command)}, true
}

// alreadyClosedHint names only what the caller passed as unsaved.
func alreadyClosedHint(cmd *cobra.Command, raw, message string, hasEvidence bool) (cli.Hint, error) {
	lost := "this command did not close it"
	switch {
	case message != "" && hasEvidence:
		lost = "the message and evidence from this command were not saved"
	case message != "":
		lost = "the message from this command was not saved"
	case hasEvidence:
		lost = "the evidence from this command was not saved"
	}
	text := fmt.Sprintf("%s was already closed, so %s", textsafe.Line(raw), lost)
	// --docbank links its files before the close, so they outlast it.
	if cmd.Flags().Changed("docbank") {
		text += ". Files linked with --docbank stay attached"
	}
	if message != "" {
		commands, err := cli.RetryCommandArgs(cmd, "comment", []string{"--body", "<message>"}, []string{"as", "teammate"}, []string{raw})
		if err != nil {
			return cli.Hint{}, err
		}
		command := commands.POSIX
		if runtime.GOOS == "windows" {
			command = commands.PowerShell
		}
		// An earlier close whose reply was lost may have saved it.
		text += fmt.Sprintf(". Unless an earlier close saved the message, add it with `%s`", command)
	}
	return cli.Hint{Code: "already_closed", Message: text}, nil
}

// The close has already succeeded. If the graph is unavailable, keep the
// review hint without making any claim about outstanding dependencies.
func parentBlockers(ctx context.Context, client *kataclient.Client, pid int64, project string, parent *generated.IssueRef) []string {
	if name := strings.TrimSuffix(parent.QualifiedID, "#"+parent.ShortID); name != project {
		result, err := client.ReadProjectByName(ctx, &generated.ReadProjectByNameRequestOptions{Query: &generated.ReadProjectByNameQuery{Name: name}})
		if err != nil {
			return nil
		}
		pid = result.Project.ID
	}
	graph, err := client.ReachableIssueGraph(ctx, &generated.ReachableIssueGraphRequestOptions{
		PathParams: &generated.ReachableIssueGraphPath{ProjectID: pid, Ref: parent.UID},
		Query:      &generated.ReachableIssueGraphQuery{Depth: new("1"), HideDone: new(true)},
	})
	if err != nil {
		return nil
	}
	incoming := make(map[string]bool)
	for _, edge := range graph.Edges {
		if edge.Kind == generated.ReachableGraphEdgeKindBlocks && edge.ToUID == parent.UID {
			incoming[edge.FromUID] = true
		}
	}
	var refs []string
	for _, node := range graph.Nodes {
		if incoming[node.UID] {
			refs = append(refs, node.QualifiedID)
		}
	}
	return refs
}

func parentReadyHint(ref string, blockers []string) cli.Hint {
	message := "parent " + ref + " has no open children"
	if len(blockers) > 0 {
		message += " and is still blocked by " + strings.Join(blockers, ", ")
	}
	quoted := cli.ShellQuote(ref)
	if project, short, ok := strings.Cut(ref, "#"); ok && cli.ShellQuote(project) == project && cli.ShellQuote(short) == short {
		quoted = ref
	}
	show := "kata show" + cli.DaemonScopeFlags() + " " + quoted
	return cli.Hint{Code: "parent_ready", Message: message + ". Review it with " + show}
}

// findDuplicateEvidence returns the first duplicate "type:value" pair, or
// "" if none. Detects user-error like `--duplicate-of 7 --evidence duplicate-of:7`.
func findDuplicateEvidence(items []api.Evidence) string {
	seen := map[string]struct{}{}
	for _, e := range items {
		key := fmt.Sprintf("%s:%v", e.Type, evidencePayloadKey(e))
		if _, dup := seen[key]; dup {
			return key
		}
		seen[key] = struct{}{}
	}
	return ""
}

func evidencePayloadKey(e api.Evidence) string {
	switch e.Type {
	case api.EvidenceFile:
		if e.File != nil {
			return e.File.Source + ":" + e.File.Path
		}
	case api.EvidenceConfirmed, api.EvidenceRefuted:
		return e.Comment
	case api.EvidenceAttachment:
		return e.AttachmentID
	case api.EvidenceCommit:
		return e.SHA
	case api.EvidencePR:
		return e.URL
	case api.EvidenceTest:
		return e.Command
	case api.EvidenceExternal:
		return e.Account
	case api.EvidenceNoChangeAudit:
		return e.Rationale
	case api.EvidenceDuplicateOf, api.EvidenceSupersededBy:
		return e.IssueRef
	case api.EvidenceReviewedPaths:
		return strings.Join(e.Paths, ",")
	}
	return ""
}

// normalizeCloseBodyFlag makes --body an alias of --message, so the text flag
// from `kata comment` also sets the close message here. --comment still posts
// a separate follow-up comment.
func normalizeCloseBodyFlag(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	if name == "body" {
		return "message"
	}
	return pflag.NormalizedName(name)
}
