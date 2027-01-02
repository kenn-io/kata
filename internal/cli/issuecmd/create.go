package issuecmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/teammate"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewCreateCmd builds the `kata create` command.
func NewCreateCmd() *cobra.Command {
	var src cli.BodySources
	var (
		labels         []string
		parentRefSlice []string
		blocks         []string
		blockedBy      []string
		related        []string
		owner          string
		priority       string
		meta           []string
	)
	cmd := &cobra.Command{
		Use:   "create <title>",
		Short: "create an issue (search first; use --idempotency-key)",
		Long: `Create an issue in the bound project (or --project). Search first.
--idempotency-key makes retries safe for seven days: the same key returns
the original issue; the same key with different fields fails with conflict (exit 5). Use a
key that is stable for this piece of work, such as "<task>-<date>".
A title and body that look like an open or closed issue may be refused with
the matching refs and their status (conflict, exit 5); pass --force-new only
after reading them.
Relationship flags take refs. --parent groups work and does not gate
readiness; --blocked-by does. --meta key=value stores a string.
--someday parks the new issue with no date, so ready and next skip it.
When --priority is omitted, [create].default_priority in the invoking client's
<KATA_HOME>/config.toml supplies the priority. Without either setting, priority
stays unset.
--agent prints "OK create <ref>"; --json has .issue.short_id.`,
		Example: `  kata create "fix login race" --body "Safari double-submits the callback." --idempotency-key login-race-2026-10-09 --agent
  kata create "write retry test" --parent abc4 --blocked-by d4ex --idempotency-key retry-test-abc4 --agent
  kata create "audit tokens" --label security --priority 1 --meta work.branch=audit-tokens --agent`,
		Args: cobra.ExactArgs(1),
	}
	var idempotencyKey string
	var forceNew, boilerplateBody, someday bool
	var lookalikeExcludeLabels []string
	var lookalikes string
	cmd.Flags().StringVar(&src.Body, "body", "", "issue body")
	cmd.Flags().StringVar(&src.File, "body-file", "", "read body from file")
	cmd.Flags().BoolVar(&src.Stdin, "body-stdin", false, "read body from stdin")
	cmd.Flags().StringSliceVar(&labels, "label", nil, "initial label (repeatable)")
	// --parent is at-most-one. We accept it as a slice so duplicate flags
	// produce a parseable error (singletonRefValue) instead of cobra's
	// silent last-wins on StringVar; collapseSingletonRef rejects multiple
	// distinct values explicitly.
	cmd.Flags().Var(cli.NewRefSliceValue(&parentRefSlice), "parent",
		"initial parent (containment only; does not gate readiness; ≤1; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&blocks), "blocks",
		"this issue blocks <ref> (this must finish before <ref> can; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&blockedBy), "blocked-by",
		"this issue is blocked by <ref> (<ref> must finish before this; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().Var(cli.NewRefSliceValue(&related), "related",
		"this issue is related to <ref> (symmetric, no ordering; repeatable; "+cli.IssueRefHelp+")")
	cmd.Flags().StringVar(&owner, "owner", "", "initial owner")
	cmd.Flags().StringVar(&priority, "priority", "", "initial priority (0..4; 0 = highest; none = unset); defaults to [create].default_priority when omitted")
	cmd.Flags().StringArrayVar(&meta, "meta", nil,
		"initial metadata key=value (repeatable; value stored as a JSON string)")
	cmd.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "send Idempotency-Key header for safe retry")
	cmd.Flags().BoolVar(&someday, "someday", false, "park the new issue with no date, out of ready and next")
	cmd.Flags().BoolVar(&forceNew, "force-new", false, "bypass look-alike soft-block (idempotency still wins)")
	cmd.Flags().BoolVar(&boilerplateBody, "boilerplate-body", false, "the body is fixed client text: compare titles only when checking for look-alikes")
	cmd.Flags().StringSliceVar(&lookalikeExcludeLabels, "lookalike-exclude-label", nil, "leave issues with this label out of the look-alike check (repeatable)")
	cmd.Flags().StringVar(&lookalikes, "lookalikes", "", "report: create anyway and list look-alikes instead of refusing")

	// RunE is set after flag registration so we can reference cmd.Flags().Changed.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		src.BodySet = cmd.Flags().Changed("body")
		src.FileSet = cmd.Flags().Changed("body-file")

		title := args[0]
		if strings.TrimSpace(title) == "" {
			return &cli.Error{Message: "title must not be empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		if cmd.Flags().Changed("lookalikes") {
			if lookalikes != "report" {
				return &cli.Error{Message: "--lookalikes must be report", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if forceNew {
				return &cli.Error{Message: "--force-new and --lookalikes report are mutually exclusive", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
		}
		if err := validateCreateLabels(labels); err != nil {
			return err
		}
		metaMap, err := parseCreateMeta(meta)
		if err != nil {
			return err
		}
		var initialPriority *int64
		if cmd.Flags().Changed("priority") {
			if priority != "none" {
				value, err := strconv.ParseInt(priority, 0, strconv.IntSize)
				if err != nil {
					return &cli.Error{Message: "--priority must be an integer or none", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
				}
				if value < 0 || value > 4 {
					return &cli.Error{Message: "--priority must be between 0 and 4, or none", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
				initialPriority = &value
			}
		} else {
			defaults, err := config.ReadCreateConfig()
			if err != nil {
				if _, ok := errors.AsType[*os.PathError](err); ok {
					return err
				}
				return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			initialPriority = defaults.DefaultPriority
		}

		handle, err := cli.ResolveTeammate(cmd)
		if err != nil {
			return err
		}
		initialMetadata, err := teammate.Stamp(metaMap, handle)
		if err != nil {
			return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
		}
		if _, exists := initialMetadata[api.MetadataKeySomeday]; someday && !exists {
			initialMetadata[api.MetadataKeySomeday] = true
		}
		ctx := cmd.Context()
		start, err := cli.ResolveStartPath(cli.Flags.Workspace)
		if err != nil {
			return err
		}
		a, err := cli.DialDaemon(ctx)
		if err != nil {
			return err
		}
		if boilerplateBody || len(lookalikeExcludeLabels) > 0 || lookalikes != "" {
			if err := cli.RequireDaemonAPIVersion(a.Ctx, a.Client, a.BaseURL, cli.APIVersionLookalikeOptions, "create look-alike options"); err != nil {
				return err
			}
		}
		// Read the body before the project lookup, which can ask to run
		// kata init on the same stdin.
		body, err := cli.ResolveBody(src, cmd.InOrStdin())
		if err != nil {
			return err
		}
		withLinks := len(parentRefSlice)+len(blocks)+len(blockedBy)+len(related) > 0
		project, err := cli.PrepareProjectMutation(cmd, a, start, withLinks)
		if err != nil {
			return err
		}
		projectName := project.Name
		actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)

		req := &generated.CreateIssueBody{Actor: &actor, Title: title, Body: &body, Priority: initialPriority}
		if cmd.Flags().Changed("owner") {
			req.Owner = &owner
		}
		if len(labels) > 0 {
			req.Labels = labels
		}
		if len(initialMetadata) > 0 {
			req.Metadata = maps.Clone(initialMetadata)
		}
		// Resolve every link-target ref to its wire ref string before
		// building the payload. Refs accept the same forms as `kata show`:
		// bare short_id, qualified ("kata#abc4"), or full ULID. The daemon
		// resolves each ref against the project at request time.
		var links []generated.CreateInitialLinkBody
		var parentRef string
		if cmd.Flags().Changed("parent") {
			r, err := cli.SingletonRefToWire(parentRefSlice, "--parent", projectName)
			if err != nil {
				return err
			}
			parentRef = r
			links = append(links, generated.CreateInitialLinkBody{Type: "parent", ToRef: r})
		}
		blocksRefs, err := cli.RefsToWire(blocks, "--blocks", projectName)
		if err != nil {
			return err
		}
		for _, r := range blocksRefs {
			links = append(links, generated.CreateInitialLinkBody{Type: "blocks", ToRef: r})
		}
		blockedByRefs, err := cli.RefsToWire(blockedBy, "--blocked-by", projectName)
		if err != nil {
			return err
		}
		for _, r := range blockedByRefs {
			links = append(links, generated.CreateInitialLinkBody{Type: "blocks", ToRef: r, Incoming: new(true)})
		}
		relatedRefs, err := cli.RefsToWire(related, "--related", projectName)
		if err != nil {
			return err
		}
		for _, r := range relatedRefs {
			links = append(links, generated.CreateInitialLinkBody{Type: "related", ToRef: r})
		}
		if len(links) > 0 {
			req.Links = links
		}
		if forceNew {
			req.ForceNew = &forceNew
		}
		if boilerplateBody {
			req.LookalikeBody = new(generated.Ignore)
		}
		req.LookalikeExcludeLabels = lookalikeExcludeLabels
		if lookalikes != "" {
			req.Lookalikes = new(generated.Report)
		}
		apiClient, err := project.GeneratedClient()
		if err != nil {
			return err
		}
		options := &generated.CreateIssueRequestOptions{
			PathParams: &generated.CreateIssuePath{ProjectID: project.Selector}, Body: req,
			Header: &generated.CreateIssueHeaders{},
		}
		if idempotencyKey != "" {
			options.Header.IdempotencyKey = &idempotencyKey
		}
		if cli.ReportsCLIUse(cmd) {
			options.Header.XKataSurface = new("cli")
		}
		bs, err := project.Send(func() (*http.Response, []byte, error) {
			response, callErr := apiClient.CreateIssueWithResponse(ctx, options)
			if response == nil {
				return nil, nil, callErr
			}
			return response.HTTPResponse, response.Body, callErr
		})
		if err != nil {
			return createRequestError(err, forceNew)
		}
		// The /issues create response doesn't carry a `changes` block (it
		// lives on the PATCH path). Synthesize one from the resolved
		// initial-link refs so human-mode `kata create` echoes a
		// `links: +parent <ref>, +blocks <ref>, ...` summary, mirroring
		// the per-link diff a `kata edit` PATCH produces. Reverse
		// direction (`--blocked-by` adding to `blocked_by_added` rather
		// than `blocks_added`) preserves the user's POV.
		applied := initialLinksAsChanges(parentRef, blocksRefs, blockedByRefs, relatedRefs)
		return cli.PrintMutationWithApplied(cmd, bs, applied, project.Name)
	}
	return cmd
}

func createRequestError(err error, forceNew bool) error {
	if err == nil {
		return err
	}
	transportErr, selectedDaemon := errors.AsType[*cli.DaemonTransportError](err)
	if selectedDaemon && !transportErr.MutationOutcomeUnknown() {
		return err
	}
	reason := ""
	switch {
	case requestTimedOut(err):
		reason = "request timed out"
	case errors.Is(err, context.Canceled):
		reason = "request canceled before the response arrived"
	case responseBodyWasCut(err):
		reason = "the response was cut off before it completed"
	case connectionDroppedBeforeResponse(err):
		reason = "the connection dropped before the response arrived"
	default:
		return err
	}
	message := "create outcome unknown: " + reason +
		"; check whether the issue was created before retrying"
	if !forceNew {
		message += "; use --force-new only after confirming no issue exists"
	}
	kind := cli.KindInternal
	exitCode := cli.ExitInternal
	if selectedDaemon {
		kind = cli.KindDaemonUnavail
		exitCode = cli.ExitDaemonUnavail
	}
	return &cli.Error{
		Message:  message,
		Kind:     kind,
		Code:     "create_outcome_unknown",
		ExitCode: exitCode,
	}
}

func requestTimedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	// netErr != nil is guaranteed when errors.As returns true; the explicit
	// check exists to satisfy NilAway (same idiom as internal/federation).
	return errors.As(err, &netErr) && netErr != nil && netErr.Timeout()
}

func responseBodyWasCut(err error) bool {
	var readErr *cli.ResponseBodyReadError
	return errors.As(err, &readErr)
}

func connectionDroppedBeforeResponse(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		cli.ConnDroppedErrno(err)
}

// initialLinksAsChanges builds a synthetic MutationChanges from the
// resolved initial-link refs so create's human output can mirror
// edit's `links: +parent <ref>` diff format. parentRef is "" when no
// `--parent` was passed; the other slices may be nil/empty. Returns
// nil when no link flags were used.
//
// Dedupes each slice before storing so a request like
// `--blocks abc4 --blocks abc4` summarizes as a single `+blocks abc4`,
// matching the daemon's CreateIssue path which dedupes initial links
// before persisting. Without this, the human-mode summary would
// over-report what actually landed.
func initialLinksAsChanges(parentRef string, blocks, blockedBy, related []string) *cli.MutationChanges {
	if parentRef == "" && len(blocks) == 0 && len(blockedBy) == 0 && len(related) == 0 {
		return nil
	}
	c := &cli.MutationChanges{}
	if parentRef != "" {
		c.ParentSet = &cli.LinkPeerForCLI{ShortID: parentRef}
	}
	c.BlocksAdded = stringSliceToPeers(dedupeStrings(blocks))
	c.BlockedByAdded = stringSliceToPeers(dedupeStrings(blockedBy))
	c.RelatedAdded = stringSliceToPeers(dedupeStrings(related))
	return c
}

// dedupeStrings returns a copy of in with duplicate entries dropped,
// preserving first-occurrence order. Returns nil for empty input so
// the caller's omitempty JSON tags do the right thing.
func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// stringSliceToPeers wraps each ref into a LinkPeerForCLI with ShortID set;
// used by initialLinksAsChanges so create's synthetic changes shape matches
// the daemon's edit-response shape. The create path passes wire refs that are
// already qualified when cross-project (e.g. "spoke-project#abc4"), so they
// render correctly even without project/qualified_id being set — PeerRefForDisplay
// falls back to ShortID when Project is empty.
func stringSliceToPeers(refs []string) []cli.LinkPeerForCLI {
	if len(refs) == 0 {
		return nil
	}
	out := make([]cli.LinkPeerForCLI, 0, len(refs))
	for _, r := range refs {
		out = append(out, cli.LinkPeerForCLI{ShortID: r})
	}
	return out
}

// parseCreateMeta turns repeatable --meta key=value flags into a metadata map
// for the create body. Each entry must contain "=" (first "=" splits) with a
// non-empty key; the value is sent as a JSON string. Complex JSON values are
// out of scope for this flag (use `kata meta set --json-value`). Returns nil
// for no flags so the caller's omitempty does the right thing.
func parseCreateMeta(meta []string) (map[string]any, error) {
	if len(meta) == 0 {
		return nil, nil
	}
	out := make(map[string]any, len(meta))
	for _, entry := range meta {
		key, value, err := splitMetaFlag(entry)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

// splitMetaFlag splits one --meta key=value entry at its first "=".
func splitMetaFlag(entry string) (key, value string, err error) {
	key, value, ok := strings.Cut(entry, "=")
	if !ok || key == "" {
		return "", "", &cli.Error{
			Message:  fmt.Sprintf("--meta %q must be key=value with a non-empty key", entry),
			Kind:     cli.KindUsage,
			ExitCode: cli.ExitUsage,
		}
	}
	return key, value, nil
}

func validateCreateLabels(labels []string) error {
	// Reject blank labels client-side so a typo or accidental "--label ''"
	// doesn't silently succeed-with-no-label (hammer-test finding #8). This
	// must run before daemon resolution so validation failures are local.
	for _, l := range labels {
		if strings.TrimSpace(l) == "" {
			return &cli.Error{
				Message:  "--label must not be empty",
				Kind:     cli.KindValidation,
				ExitCode: cli.ExitValidation,
			}
		}
	}
	return nil
}
