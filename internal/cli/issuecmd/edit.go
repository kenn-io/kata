package issuecmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewEditCmd builds the `kata edit` command.
func NewEditCmd() *cobra.Command {
	var (
		title                   string
		src                     cli.BodySources
		owner                   string
		priority                string
		expectedContentRevision int64

		parentRefSlice       []string
		blocks               []string
		blockedBy            []string
		related              []string
		removeParentRefSlice []string
		removeBlocks         []string
		removeBlockedBy      []string
		removeRelated        []string
	)
	cmd := &cobra.Command{
		Use:   "edit <issue-ref>",
		Short: "edit issue title/body/owner/priority and relationships",
		Long: `Change title, body, owner, or priority, and add or remove relationships.
The new body comes from one of --body, --body-file, or --body-stdin.
Relationships read from this issue's point of view:
  --blocks X      this issue must finish before X (gates X in kata ready)
  --blocked-by X  X must finish before this issue
  --parent X      this issue is a sub-task of X (does not gate readiness)
  --related X     context only
--remove-parent must name the current parent; other --remove-* flags are
idempotent. Labels use kata label; metadata uses kata meta.`,
		Example: `  kata edit abc4 --blocked-by d4ex --agent
  kata edit abc4 --title "fix login race in Safari" --priority 1 --agent
  kata edit abc4 --remove-blocks d4ex --related j7m2 --agent
  kata edit abc4 --body-file body.md --agent
  kata edit abc4 --body-stdin --agent <<-'EOF'
	Safari 18 fires the callback twice.
	EOF`,
		Args: cobra.ExactArgs(1),
	}
	cmd.Flags().Int64Var(&expectedContentRevision, "expected-content-revision", 0, "require the content revision read before editing (daemon API 0.53.0+)")
	cmd.Flags().StringVar(&title, "title", "", "new title")
	cmd.Flags().StringVar(&src.Body, "body", "", "new body")
	cmd.Flags().StringVar(&src.File, "body-file", "", "read body from file")
	cmd.Flags().BoolVar(&src.Stdin, "body-stdin", false, "read body from stdin")
	cmd.Flags().StringVar(&owner, "owner", "", "set owner; makes a timed claim permanent, even if the owner is unchanged")
	cmd.Flags().StringVar(&priority, "priority", "",
		"new priority (0..4; 0 = highest). Pass '-' to clear.")

	// --parent and --remove-parent are at-most-one. We accept them as
	// StringSliceVar so duplicate flags are visible to collapseSingletonRef
	// rather than silently last-winning under cobra's StringVar.
	cmd.Flags().Var(cli.NewRefSliceValue(&parentRefSlice), "parent",
		"set parent to <ref> (replaces existing; containment only; does not gate readiness; ≤1; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&blocks), "blocks",
		"this issue blocks <ref> (this must finish before <ref> can; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&blockedBy), "blocked-by",
		"this issue is blocked by <ref> (<ref> must finish before this; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&related), "related",
		"this issue is related to <ref> (symmetric, no ordering; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&removeParentRefSlice), "remove-parent",
		"remove parent (strict: ref must equal the current parent or 409; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&removeBlocks), "remove-blocks",
		"remove blocks→<ref> (idempotent: no error if no such link or <ref> is missing; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&removeBlockedBy), "remove-blocked-by",
		"remove blocked-by←<ref> (idempotent; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&removeRelated), "remove-related",
		"remove related↔<ref> (idempotent; repeatable; "+cli.IssueRefHelp+")")
	cli.AddCommentFlag(cmd)

	// RunE is set after flag registration so we can reference cmd.Flags().Changed.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		comment, handle, err := cli.PrepareFollowupComment(cmd)
		if err != nil {
			return err
		}
		payload := map[string]any{}
		if cmd.Flags().Changed("title") {
			if strings.TrimSpace(title) == "" {
				return &cli.Error{
					Message:  "--title must not be empty (omit the flag to keep the existing title)",
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			payload["title"] = title
		}
		src.BodySet = cmd.Flags().Changed("body")
		src.FileSet = cmd.Flags().Changed("body-file")
		if src.BodySet || src.FileSet || src.Stdin {
			body, err := cli.ResolveBody(src, cmd.InOrStdin())
			if err != nil {
				return err
			}
			if body == "" && !src.BodySet {
				return &cli.Error{
					Message:  `body from --body-file or --body-stdin is empty; to clear the body pass --body ""`,
					Kind:     cli.KindValidation,
					ExitCode: cli.ExitValidation,
				}
			}
			payload["body"] = body
		}
		if cmd.Flags().Changed("owner") {
			payload["owner"] = owner
		}

		if cmd.Flags().Changed("priority") {
			v, cleared, err := parseEditPriority(priority)
			if err != nil {
				return err
			}
			if cleared {
				payload["clear_priority"] = true
			} else {
				payload["set_priority"] = *v
			}
		}

		// Relationship checks need canonical identity before submission.
		// Ordinary edits resolve the project inside the mutation instead.
		withLinks := len(parentRefSlice)+len(removeParentRefSlice)+len(blocks)+len(blockedBy)+len(related)+len(removeBlocks)+len(removeBlockedBy)+len(removeRelated) > 0
		project, issue, err := cli.PrepareIssueMutation(cmd, args[0], withLinks)
		if err != nil {
			return err
		}
		ctx, baseURL, pid := project.API.Ctx, project.API.BaseURL, project.ID
		if cmd.Flags().Changed("expected-content-revision") {
			if expectedContentRevision < 0 {
				return &cli.Error{Message: "--expected-content-revision must be non-negative", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			if err := cli.RequireDaemonAPIVersion(ctx, project.API.Client, baseURL, "0.53.0", "--expected-content-revision"); err != nil {
				return err
			}
		}

		// --parent and --remove-parent are at-most-one but accept any of
		// short_id, qualified ("other#abc4"), or ULID. SingletonRefToWire
		// rejects only when distinct refs resolve to *different* issues, so
		// equivalent forms (e.g. `--parent abc4 --parent kata#abc4`) succeed.
		// issue.ProjectName is the URL issue's canonical project. Bare refs resolve
		// against it; a qualified ref names the target project explicitly; ULIDs
		// resolve globally. The daemon enforces archived/existence rules.
		var parentRef, removeParentRef string
		if cmd.Flags().Changed("parent") {
			parentRef, err = cli.SingletonRefToWire(parentRefSlice, "--parent", issue.ProjectName)
			if err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("remove-parent") {
			removeParentRef, err = cli.SingletonRefToWire(removeParentRefSlice, "--remove-parent", issue.ProjectName)
			if err != nil {
				return err
			}
		}
		linksDelta, err := buildLinksDelta(ctx, cmd, baseURL, issue.ProjectName, pid,
			parentRef, blocks, blockedBy, related,
			removeParentRef, removeBlocks, removeBlockedBy, removeRelated)
		if err != nil {
			return err
		}
		if linksDelta != nil {
			payload["links_delta"] = linksDelta
		}

		// At least one mutation must be present, mirroring the daemon's check
		// but surfaced client-side so an empty edit doesn't waste a roundtrip.
		// `actor` is added below and doesn't count toward "real" mutations.
		hasMutation := len(payload) > 0
		if !hasMutation {
			return &cli.Error{
				Message: "pass at least one of --title, --body, --body-file, --body-stdin, --owner, --priority, " +
					"--parent, --blocks, --blocked-by, --related, " +
					"--remove-parent, --remove-blocks, --remove-blocked-by, --remove-related",
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
		if cmd.Flags().Changed("expected-content-revision") {
			payload["expected_content_revision"] = expectedContentRevision
		}
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
		payload["actor"] = actor
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		var request generated.EditIssueBody
		if err := json.Unmarshal(encoded, &request); err != nil {
			return err
		}
		apiClient, err := project.GeneratedClient()
		if err != nil {
			return err
		}
		var edited *generated.EditIssueResponseBody
		bs, err := project.Send(func() (*http.Response, []byte, error) {
			response, callErr := apiClient.EditIssueWithResponse(ctx, &generated.EditIssueRequestOptions{
				PathParams: &generated.EditIssuePath{ProjectID: project.Selector, Ref: issue.RefForAPI}, Body: &request,
			})
			if response == nil {
				return nil, nil, callErr
			}
			edited = response.JSON200
			return response.HTTPResponse, response.Body, callErr
		})
		if err != nil {
			return err
		}
		commentErr := project.Comment(bs, actor, comment, handle)
		hints := blockingCycleHints(cmd, project, edited)
		if commentErr != nil {
			if len(hints) == 0 {
				return commentErr
			}
			// Report one failure, retaining the committed edit's recovery advice
			// in the error envelope even when the comment error wraps a cli.Error.
			failure := *cli.ErrorFor(commentErr, true)
			if transport, ok := errors.AsType[*cli.DaemonTransportError](commentErr); ok && transport.MutationOutcomeUnknown() {
				// The POST may have landed. Keep the transport diagnostic
				// instead of suggesting a potentially duplicate comment.
				failure.Message = "edit succeeded but could not confirm --comment: " + failure.Message
			} else {
				failure.Message = commentErr.Error()
			}
			if cli.CurrentOutputMode() == cli.OutputJSON || !cli.Flags.Quiet {
				for _, hint := range hints {
					failure.Hint = strings.TrimSpace(failure.Hint + " " + hint.Message)
				}
			}
			return &failure
		}
		bs, hintErr := cli.ReportHint(cmd, bs, hints...)
		return errors.Join(hintErr, cli.PrintMutationWithApplied(cmd, bs, nil, project.Name))
	}
	return cmd
}

// A full issue UID still needs a project and the original daemon. Prefer a
// catalog name to exposing the caller's directory for a workspace-selected daemon.
func blockingCycleScope(cmd *cobra.Command, project *cli.ProjectMutation) map[string]string {
	scope := map[string]string{"project": project.Name}
	target := project.API.Resolved
	switch {
	case cmd.Flags().Changed("workspace"):
		scope["workspace"] = project.Start
	case target.Name != "":
		scope["daemon"] = target.Name
	case target.Source == client.DaemonSourceLocalConfig || target.Source == client.DaemonSourceLocalRuntime:
		scope["workspace"] = project.Start
	}
	return scope
}

func blockingCycleHints(cmd *cobra.Command, project *cli.ProjectMutation, edited *generated.EditIssueResponseBody) []cli.Hint {
	if edited == nil {
		return nil
	}
	var hints []cli.Hint
	scope := blockingCycleScope(cmd, project)
	for _, cycle := range edited.BlockingCycles {
		path := cycle.Path
		if len(path) < 2 {
			continue
		}
		flag, peer := "--remove-blocks", path[1].UID
		if path[0].UID != edited.Issue.UID {
			if path[1].UID != edited.Issue.UID {
				continue
			}
			flag, peer = "--remove-blocked-by", path[0].UID
		}
		var next string
		if !cmd.Flags().Changed("as") || strings.IndexFunc(cli.Flags.As, unicode.IsControl) < 0 {
			commands, err := cli.RetryCommandWithScope(cmd, "edit", []string{flag, peer}, []string{"as", "teammate"}, scope, []string{edited.Issue.UID})
			if err == nil {
				next = commands.POSIX
				if runtime.GOOS == "windows" {
					next = commands.PowerShell
				}
			}
		}
		refs := make([]string, 0, len(path)+1)
		for _, ref := range path {
			refs = append(refs, textsafe.Line(ref.QualifiedID))
		}
		refs = append(refs, refs[0])
		message := fmt.Sprintf("open blocking cycle %s, so none of these can become ready", strings.Join(refs, " → "))
		if next != "" {
			message += "; undo with: " + next
		}
		hints = append(hints, cli.Hint{Code: "blocking_cycle", Message: message, Next: next})
	}
	return hints
}

// buildLinksDelta translates the edit command's link flags into a wire-format
// links_delta map. Returns nil when no link flag was passed. Resolves every
// ref (short_id, qualified, or ULID) to its wire ref string before building
// the payload, then runs client-side conflict checks to catch obvious same-project
// contradictions early; foreign refs (qualified or ULID naming another project)
// resolve to "" in the subject-scoped GET and are skipped here — the daemon's
// own validation catches cross-project overlaps.
//
// currentProject is the canonical name of the URL issue's project. Bare refs
// resolve against it; a qualified `<other>#abc4` ref names the target project
// explicitly and is forwarded to the daemon verbatim; ULIDs resolve globally.
// The daemon enforces archived/existence rules for all forms.
func buildLinksDelta(
	ctx context.Context,
	cmd *cobra.Command,
	baseURL, currentProject string, projectID int64,
	parentRef string,
	blocks, blockedBy, related []string,
	removeParentRef string,
	removeBlocks, removeBlockedBy, removeRelated []string,
) (map[string]any, error) {
	parentSet := cmd.Flags().Changed("parent")
	parentRm := cmd.Flags().Changed("remove-parent")
	if !parentSet && !parentRm &&
		len(blocks) == 0 && len(blockedBy) == 0 && len(related) == 0 &&
		len(removeBlocks) == 0 && len(removeBlockedBy) == 0 && len(removeRelated) == 0 {
		return nil, nil
	}
	if parentSet && parentRm {
		return nil, &cli.Error{
			Message:  "--parent and --remove-parent cannot be used in the same call",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}

	// parentRef / removeParentRef arrived already resolved from the
	// at-most-one collapse helper. Multi-valued flags resolve here
	// (each entry independently). Errors short-circuit the whole edit
	// so a malformed ref never lands a partial mutation.
	var (
		blocksRefs, blockedByRefs, relatedRefs                   []string
		removeBlocksRefs, removeBlockedByRefs, removeRelatedRefs []string
		err                                                      error
	)
	if blocksRefs, err = cli.RefsToWire(blocks, "--blocks", currentProject); err != nil {
		return nil, err
	}
	if blockedByRefs, err = cli.RefsToWire(blockedBy, "--blocked-by", currentProject); err != nil {
		return nil, err
	}
	if relatedRefs, err = cli.RefsToWire(related, "--related", currentProject); err != nil {
		return nil, err
	}
	// Add and remove flags share pure ref parsing. The daemon owns existence,
	// soft-delete tolerance, and the idempotent-remove contract.
	if removeBlocksRefs, err = cli.RefsToWire(removeBlocks, "--remove-blocks", currentProject); err != nil {
		return nil, err
	}
	if removeBlockedByRefs, err = cli.RefsToWire(removeBlockedBy, "--remove-blocked-by", currentProject); err != nil {
		return nil, err
	}
	if removeRelatedRefs, err = cli.RefsToWire(removeRelated, "--remove-related", currentProject); err != nil {
		return nil, err
	}

	// Conflict checks compare canonical UIDs so equivalent forms of the
	// same ref (short_id vs ULID, qualified vs bare) collide even when
	// the user spells them differently. Each pair is canonicalized only
	// when both sides are non-empty, so the common case (one of the two
	// flags set) skips the extra daemon roundtrips entirely.
	if conflict, err := firstResolvedOverlap(ctx, baseURL, projectID,
		blocksRefs, removeBlocksRefs); err != nil {
		return nil, err
	} else if conflict != "" {
		return nil, &cli.Error{
			Message:  fmt.Sprintf("--blocks and --remove-blocks both target %s", conflict),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if conflict, err := firstResolvedOverlap(ctx, baseURL, projectID,
		blockedByRefs, removeBlockedByRefs); err != nil {
		return nil, err
	} else if conflict != "" {
		return nil, &cli.Error{
			Message:  fmt.Sprintf("--blocked-by and --remove-blocked-by both target %s", conflict),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if conflict, err := firstResolvedOverlap(ctx, baseURL, projectID,
		relatedRefs, removeRelatedRefs); err != nil {
		return nil, err
	} else if conflict != "" {
		return nil, &cli.Error{
			Message:  fmt.Sprintf("--related and --remove-related both target %s", conflict),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}

	delta := map[string]any{}
	if parentSet {
		delta["set_parent"] = parentRef
	}
	if parentRm {
		delta["remove_parent"] = removeParentRef
	}
	if len(blocksRefs) > 0 {
		delta["add_blocks"] = blocksRefs
	}
	if len(blockedByRefs) > 0 {
		delta["add_blocked_by"] = blockedByRefs
	}
	if len(relatedRefs) > 0 {
		delta["add_related"] = relatedRefs
	}
	if len(removeBlocksRefs) > 0 {
		delta["remove_blocks"] = removeBlocksRefs
	}
	if len(removeBlockedByRefs) > 0 {
		delta["remove_blocked_by"] = removeBlockedByRefs
	}
	if len(removeRelatedRefs) > 0 {
		delta["remove_related"] = removeRelatedRefs
	}
	if len(delta) == 0 {
		return nil, nil
	}
	return delta, nil
}

// firstResolvedOverlap canonicalizes every ref in adds and removes to its
// issue's UID (via a daemon GET) and returns the first ref in `removes`
// whose canonical UID also appears in `adds`. Used by buildLinksDelta to
// catch contradictory delta pairs like `--blocks abc4 --remove-blocks
// 01HZ…` where the ULID resolves to abc4 — string-equality alone would
// miss the conflict and let an obviously contradictory mutation reach
// the daemon.
//
// Refs that fail to resolve are skipped: foreign refs (qualified or ULID
// naming another project) resolve to "" because the subject-scoped GET 404s
// them by design, and the daemon backstops with its own 400/409 for
// cross-project overlaps. Same-project refs that genuinely don't exist are
// also skipped — idempotent removes tolerate that, and a typo on the add side
// surfaces through the daemon's validation. The canonical wire string (passed
// back from the add side) is returned as the conflict label so error messages
// match what the user typed.
func firstResolvedOverlap(ctx context.Context, baseURL string, projectID int64, adds, removes []string) (string, error) {
	if len(adds) == 0 || len(removes) == 0 {
		return "", nil
	}
	addUIDs, err := refsToUIDs(ctx, baseURL, projectID, adds)
	if err != nil {
		return "", err
	}
	removeUIDs, err := refsToUIDs(ctx, baseURL, projectID, removes)
	if err != nil {
		return "", err
	}
	if len(addUIDs) == 0 || len(removeUIDs) == 0 {
		return "", nil
	}
	have := make(map[string]string, len(addUIDs))
	for ref, uid := range addUIDs {
		if uid != "" {
			have[uid] = ref
		}
	}
	for ref, uid := range removeUIDs {
		if uid == "" {
			continue
		}
		if _, ok := have[uid]; ok {
			return ref, nil
		}
	}
	return "", nil
}

// refsToUIDs resolves every ref to its issue's UID via a daemon GET.
// Refs that fail to resolve (404, soft-deleted under the default
// include filter) map to an empty string so callers can treat them as
// "could not canonicalize, skip from conflict checks". Network errors
// (other than not-found) propagate so the caller doesn't silently
// proceed with an inconsistent view.
func refsToUIDs(ctx context.Context, baseURL string, projectID int64, refs []string) (map[string]string, error) {
	out := make(map[string]string, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return nil, err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		if _, seen := out[ref]; seen {
			continue
		}
		response, callErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{
			PathParams: &generated.ShowIssuePath{ProjectID: projectID, Ref: ref},
		})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, callErr)
		}
		status, bs := response.StatusCode, response.Body
		if status == http.StatusNotFound {
			out[ref] = ""
			continue
		}
		if err := cli.ExternalCLIResponseError(status, bs, callErr); err != nil {
			return nil, err
		}
		var body struct {
			Issue struct {
				UID string `json:"uid"`
			} `json:"issue"`
		}
		if err := json.Unmarshal(bs, &body); err != nil {
			return nil, err
		}
		out[ref] = body.Issue.UID
	}
	return out, nil
}

// parseEditPriority interprets the --priority value: "-" clears, an integer
// 0..4 sets. Returns (value, cleared, err).
func parseEditPriority(raw string) (*int64, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "-" {
		return nil, true, nil
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return nil, false, &cli.Error{
			Message:  "--priority must be an integer 0..4 or '-' to clear",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if n < 0 || n > 4 {
		return nil, false, &cli.Error{
			Message:  "--priority must be between 0 and 4",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	return &n, false, nil
}
