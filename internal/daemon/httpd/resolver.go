package httpd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// ResolveIssueRef parses an URL path component {ref} (short_id, qualified
// short_id, or 26-char ULID) and returns the matching issue.
//
// include controls soft-deleted visibility per spec §6: normal read/mutate
// paths pass IncludeDeletedNo; restore/idempotent-delete/purge/
// idempotency-collision paths pass IncludeDeletedYes.
//
// Cross-project guard: a ULID-based GET on
// /projects/{project_id}/issues/{ref} must still match project_id. A ULID
// that resolves to a different project is reported as issue_not_found so
// the URL path can't be used to fish across projects. The same guard
// applies to qualified short_id refs ("other#abc4"): if the qualifier
// names a different project than the URL's project_id, the lookup is
// rejected — otherwise a same-suffix issue in the URL project could be
// silently substituted for the one the qualifier intended.
func ResolveIssueRef(ctx context.Context, store db.Storage, projectID int64, ref string, include db.IncludeDeleted) (db.Issue, error) {
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return db.Issue{}, api.NewError(404, "issue_not_found", "issue not found", "", nil)
	}
	if parsed.ULID != "" {
		issue, err := store.IssueByUID(ctx, parsed.ULID, include)
		if errors.Is(err, db.ErrNotFound) {
			return db.Issue{}, issueRefNotFound(ctx, store, projectID, ref)
		}
		if err != nil {
			return db.Issue{}, InternalAPIError(err)
		}
		if issue.ProjectID != projectID {
			historical, err := store.IssueByShortID(ctx, projectID, parsed.ULID, include)
			if errors.Is(err, db.ErrNotFound) {
				return db.Issue{}, issueRefNotFound(ctx, store, projectID, ref)
			}
			if err != nil {
				return db.Issue{}, InternalAPIError(err)
			}
			if historical.UID != issue.UID {
				return db.Issue{}, issueRefNotFound(ctx, store, projectID, ref)
			}
		}
		return issue, nil
	}
	if parsed.Project != "" {
		project, err := store.ProjectByID(ctx, projectID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return db.Issue{}, api.NewError(404, "issue_not_found", "issue not found", "", nil)
			}
			return db.Issue{}, InternalAPIError(err)
		}
		if parsed.Project != project.Name {
			return db.Issue{}, api.NewError(404, "issue_not_found", "issue not found", "", nil)
		}
	}
	issue, err := store.IssueByShortID(ctx, projectID, parsed.ShortID, include)
	if errors.Is(err, db.ErrNotFound) {
		return db.Issue{}, issueRefNotFound(ctx, store, projectID, ref)
	}
	if err != nil {
		return db.Issue{}, InternalAPIError(err)
	}
	return issue, nil
}

// ActiveIssueByRef gates ResolveIssueRef on the parent project's archive
// state first (mirroring the surface-API contract that archived projects
// return project_not_found). Internal callers that need to operate on
// issues whose parent project is archived should call ResolveIssueRef
// directly.
func ActiveIssueByRef(ctx context.Context, store db.Storage, projectID int64, ref string, include db.IncludeDeleted) (db.Issue, error) {
	if _, err := ActiveProjectByID(ctx, store, projectID); err != nil {
		return db.Issue{}, err
	}
	issue, err := ResolveIssueRef(ctx, store, projectID, ref, include)
	if err != nil {
		return db.Issue{}, err
	}
	if issue.ProjectID != projectID {
		if _, err := ActiveProjectByID(ctx, store, issue.ProjectID); err != nil {
			return db.Issue{}, err
		}
		if _, err := AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false); err != nil {
			return db.Issue{}, err
		}
	}
	if err := AuthorizeIssueScopedIssue(ctx, store, issue); err != nil {
		return db.Issue{}, err
	}
	return issue, nil
}

// QualifiedID renders the cross-project canonical form "project#short_id".
// Spec §3: qualified form parses by splitting on the last "#".
func QualifiedID(projectName, shortID string) string {
	return projectName + "#" + shortID
}

func issueRefNotFound(ctx context.Context, store db.Storage, projectID int64, ref string) error {
	project, err := store.ProjectByID(ctx, projectID)
	if err != nil || !CanSeeProject(ctx, project) {
		return api.NewError(404, "issue_not_found", "issue not found", "", nil)
	}
	const hint = "Use project#id to target another project."
	return api.NewError(404, "issue_not_found", fmt.Sprintf("issue %s not found in project %s", ref, project.Name), hint, nil)
}

// ResolveLinkTargetRef resolves a link-target ref. Unlike ResolveIssueRef
// (the URL-subject resolver, which scopes every ref form to the URL project
// as an anti-fishing guard), link targets may live in any project: a bare
// short_id resolves in the subject issue's project, a qualified
// "project#short_id" in the named project, and a 26-char ULID globally.
// Standalone misses use issue_not_found, naming the new project when a rename or
// merge released the qualifier. Mounted misses use the same generic
// not_found response as an access denial so target state is not an oracle.
func ResolveLinkTargetRef(ctx context.Context, store db.Storage, subjectProjectID int64, ref string, include db.IncludeDeleted) (db.Issue, error) {
	notFound := api.NewError(404, "issue_not_found", "issue not found", "", nil)
	_, mounted := ctx.Value(HostAccessStateContextKey{}).(*HostAccessState)
	if mounted {
		notFound = api.NewError(404, "not_found", "resource not found", "", nil)
	}
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return db.Issue{}, notFound
	}
	if parsed.ULID != "" {
		issue, err := store.IssueByUID(ctx, parsed.ULID, include)
		if errors.Is(err, db.ErrNotFound) {
			return db.Issue{}, notFound
		}
		if err != nil {
			return db.Issue{}, InternalAPIError(err)
		}
		return issue, nil
	}
	projectID := subjectProjectID
	if parsed.Project != "" {
		// Archived projects resolve here so removes can clean up existing
		// links; adds reject archived targets in RequireLinkTargetAddable.
		project, err := store.ProjectByNameIncludingArchived(ctx, parsed.Project)
		if errors.Is(err, db.ErrNotFound) {
			if mounted {
				return db.Issue{}, notFound
			}
			_, message, err := ReleasedProjectName(ctx, store, parsed.Project)
			if err != nil {
				return db.Issue{}, err
			}
			if message != "" {
				return db.Issue{}, api.NewError(404, "issue_not_found", message, "", nil)
			}
			return db.Issue{}, notFound
		}
		if err != nil {
			return db.Issue{}, InternalAPIError(err)
		}
		projectID = project.ID
	}
	issue, err := store.IssueByShortID(ctx, projectID, parsed.ShortID, include)
	if errors.Is(err, db.ErrNotFound) {
		if mounted {
			return db.Issue{}, notFound
		}
		return db.Issue{}, issueRefNotFound(ctx, store, projectID, ref)
	}
	if err != nil {
		return db.Issue{}, InternalAPIError(err)
	}
	return issue, nil
}

// RequireLinkTargetAddable gates ADD-side link targets: a peer whose project
// is archived cannot gain new links (409 link_target_archived, naming the
// project), while removes never call this — existing links to archived
// projects must always be removable. The subject issue's own project is
// already gated active by the handler (ActiveIssueByRef / ActiveProjectByID).
// The TARGET's project is checked regardless of which ref form resolved it,
// so a ULID that lands on an archived-project issue is rejected too.
func RequireLinkTargetAddable(ctx context.Context, store db.Storage, subjectProjectID int64, target db.Issue) error {
	if target.ProjectID == subjectProjectID {
		return nil
	}
	project, err := store.ProjectByID(ctx, target.ProjectID)
	if err != nil {
		return InternalAPIError(err)
	}
	if project.DeletedAt != nil {
		return LinkTargetArchivedError(&db.LinkTargetArchivedError{
			Number: target.ID, ShortID: target.ShortID, Project: project.Name,
		})
	}
	return nil
}

// LinkTargetArchivedError is the 409 link_target_archived envelope shared by
// the pre-transaction gate above and the store's in-transaction re-check,
// which catches an archival that commits between the two.
func LinkTargetArchivedError(target *db.LinkTargetArchivedError) error {
	return api.NewError(409, "link_target_archived",
		fmt.Sprintf("link target %s is in archived project %q",
			QualifiedID(target.Project, target.ShortID), target.Project),
		"unarchive the project to add links", nil)
}

// validateInitialLinkType rejects an initial link whose type the DB layer
// would reject with db.ErrInitialLinkInvalidType, returning the byte-identical
// 400 the create handler maps for that error. Mirrors the DB's rule (queries.go):
// only parent|blocks|related are valid, and type=parent has no incoming form
// (a child-side link is filed from the child's POV via type=parent). Running
// this before target resolution keeps a malformed type a 400 even when the
// target is a claimed foreign issue.
func validateInitialLinkType(l api.CreateInitialLinkBody) error {
	invalid := api.NewError(400, "validation",
		"link.type must be parent|blocks|related", "", nil)
	switch l.Type {
	case "parent":
		if l.Incoming {
			return invalid
		}
		return nil
	case "blocks", "related":
		return nil
	default:
		return invalid
	}
}

// ResolveInitialLinks turns CreateInitialLinkBody entries (string ToRef) into
// db.InitialLink entries (int64 ToNumber, which the db layer treats as an
// issue row id). Soft-deleted targets are excluded — initial-link creation
// must reject hidden peers per spec §6.
//
// This does only pure resolution and link-type validation so its result feeds
// the idempotency fingerprint. The archived-target gate
// (RequireInitialLinkTargetsAddable) and the federated claim gate
// (requireFederatedLinkClaims) are state-dependent and must run only on a
// fresh create — AFTER the idempotency lookup — so a retry of an
// already-successful create still returns the stored reuse envelope even if a
// target's project was archived or its claim changed since the first request.
//
// The second return value contains the resolved target issues in input order
// for those two gates.
func ResolveInitialLinks(ctx context.Context, store db.Storage, projectID int64, links []api.CreateInitialLinkBody) ([]db.InitialLink, []db.Issue, error) {
	out := make([]db.InitialLink, 0, len(links))
	targets := make([]db.Issue, 0, len(links))
	for _, l := range links {
		// Validate link type before resolving the target, so an invalid type
		// is a 400 even when the target is a claimed foreign issue (the
		// federated claim gate runs after this resolver). The DB applies the
		// same rule via db.ErrInitialLinkInvalidType; matching it here keeps a
		// malformed request a validation error rather than a claim_denied 409.
		if err := validateInitialLinkType(l); err != nil {
			return nil, nil, err
		}
		target, err := ResolveLinkTargetRef(ctx, store, projectID, l.ToRef, db.IncludeDeletedNo)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, db.InitialLink{
			Type:               l.Type,
			ToNumber:           target.ID,
			ExpectedProjectUID: l.ToProjectUID,
			Incoming:           l.Incoming,
		})
		targets = append(targets, target)
	}
	return out, targets, nil
}

// RequireInitialLinkTargetsAddable gates each resolved initial-link target
// through RequireLinkTargetAddable (rejecting peers in archived projects).
// Initial links are always adds. Run this only on a fresh create — after the
// idempotency lookup finds no reuse — so an idempotent retry is not refused by
// an archive that happened after the original create succeeded.
func RequireInitialLinkTargetsAddable(ctx context.Context, store db.Storage, projectID int64, targets []db.Issue) error {
	for _, target := range targets {
		if err := RequireLinkTargetAddable(ctx, store, projectID, target); err != nil {
			return err
		}
	}
	return nil
}

// FillLinksDeltaParams resolves each api.LinksDelta string ref into an
// issue id and stuffs the int64-keyed slices into params. Refs resolve
// through ResolveLinkTargetRef, which maps misses to a plain issue_not_found
// 404, so error returns are wire-ready. Add paths (set_parent, add_*)
// additionally gate the target through RequireLinkTargetAddable, which
// rejects peers in archived projects; remove paths never gate so existing
// links to archived peers can always be cleaned up.
func FillLinksDeltaParams(ctx context.Context, store db.Storage, projectID int64, d *api.LinksDelta, params *db.EditIssueAtomicParams) error {
	if d == nil {
		return nil
	}
	resolve := func(ref string, include db.IncludeDeleted) (db.Issue, error) {
		issue, err := ResolveLinkTargetRef(ctx, store, projectID, ref, include)
		if err != nil {
			return db.Issue{}, err
		}
		if _, err := AuthorizeHostProjectScope(ctx, []int64{issue.ProjectID}, nil, false); err != nil {
			return db.Issue{}, err
		}
		if err := AuthorizeIssueScopedIssue(ctx, store, issue); err != nil {
			return db.Issue{}, err
		}
		if expected, ok := d.ExpectedProjectUIDs[issue.UID]; ok {
			if params.ExpectedLinkProjectUIDs == nil {
				params.ExpectedLinkProjectUIDs = make(map[int64]string)
			}
			params.ExpectedLinkProjectUIDs[issue.ID] = expected
		}
		return issue, nil
	}
	// resolveAdd is the add-side variant: resolve then gate the target so a
	// peer in an archived project is rejected before any mutation runs.
	resolveAdd := func(ref string, include db.IncludeDeleted) (int64, error) {
		issue, err := resolve(ref, include)
		if err != nil {
			return 0, err
		}
		if err := RequireLinkTargetAddable(ctx, store, projectID, issue); err != nil {
			return 0, err
		}
		return issue.ID, nil
	}
	resolveAddSlice := func(refs []string, include db.IncludeDeleted) ([]int64, error) {
		if len(refs) == 0 {
			return nil, nil
		}
		ids := make([]int64, 0, len(refs))
		for _, r := range refs {
			id, err := resolveAdd(r, include)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, nil
	}
	// resolveSliceTolerant is the idempotent-remove variant: misses
	// (issue_not_found) are silently dropped instead of surfacing 404, and
	// no addable gate is applied. The desired end state — "no link from this
	// issue to N" — already holds when there is no N at all, so the remove
	// is a no-op.
	resolveSliceTolerant := func(refs []string, include db.IncludeDeleted) ([]int64, error) {
		if len(refs) == 0 {
			return nil, nil
		}
		ids := make([]int64, 0, len(refs))
		for _, r := range refs {
			issue, err := resolve(r, include)
			if err != nil {
				if IssueScopeFromContext(ctx) != nil {
					return nil, err
				}
				var ae *api.APIError
				if errors.As(err, &ae) && ae.Status == 404 {
					continue
				}
				return nil, err
			}
			ids = append(ids, issue.ID)
		}
		return ids, nil
	}
	if d.SetParent != nil {
		id, err := resolveAdd(*d.SetParent, db.IncludeDeletedNo)
		if err != nil {
			return err
		}
		params.SetParent = &id
	}
	if d.RemoveParent != nil {
		// Remove paths must tolerate a soft-deleted peer (the link row is
		// still live; the user can still ask to clean it up) and never gate.
		issue, err := resolve(*d.RemoveParent, db.IncludeDeletedYes)
		if err != nil {
			return err
		}
		params.RemoveParent = &issue.ID
	}
	var err error
	if params.AddBlocks, err = resolveAddSlice(d.AddBlocks, db.IncludeDeletedNo); err != nil {
		return err
	}
	if params.AddBlockedBy, err = resolveAddSlice(d.AddBlockedBy, db.IncludeDeletedNo); err != nil {
		return err
	}
	if params.AddRelated, err = resolveAddSlice(d.AddRelated, db.IncludeDeletedNo); err != nil {
		return err
	}
	if params.RemoveBlocks, err = resolveSliceTolerant(d.RemoveBlocks, db.IncludeDeletedYes); err != nil {
		return err
	}
	if params.RemoveBlockedBy, err = resolveSliceTolerant(d.RemoveBlockedBy, db.IncludeDeletedYes); err != nil {
		return err
	}
	if params.RemoveRelated, err = resolveSliceTolerant(d.RemoveRelated, db.IncludeDeletedYes); err != nil {
		return err
	}
	return nil
}

// BuildLinkChanges projects db.AtomicEditChanges into the wire-facing
// api.LinkChanges. PeerIdentity carries the project name and peer status
// captured in-tx, so no storage lookup is required.
func BuildLinkChanges(changes db.AtomicEditChanges) *api.LinkChanges {
	peer := func(p db.PeerIdentity) api.LinkPeer {
		return api.LinkPeer{
			UID:         p.UID,
			ShortID:     p.ShortID,
			Project:     p.Project,
			QualifiedID: QualifiedID(p.Project, p.ShortID),
			Status:      p.Status,
		}
	}
	peers := func(ps []db.PeerIdentity) []api.LinkPeer {
		if len(ps) == 0 {
			return nil
		}
		out := make([]api.LinkPeer, 0, len(ps))
		for _, p := range ps {
			out = append(out, peer(p))
		}
		return out
	}
	out := &api.LinkChanges{}
	if changes.ParentSet != nil {
		p := peer(*changes.ParentSet)
		out.ParentSet = &p
	}
	if changes.ParentRemoved != nil {
		p := peer(*changes.ParentRemoved)
		out.ParentRemoved = &p
	}
	out.BlocksAdded = peers(changes.BlocksAdded)
	out.BlocksRemoved = peers(changes.BlocksRemoved)
	out.BlockedByAdded = peers(changes.BlockedByAdded)
	out.BlockedByRemoved = peers(changes.BlockedByRemoved)
	out.RelatedAdded = peers(changes.RelatedAdded)
	out.RelatedRemoved = peers(changes.RelatedRemoved)
	return out
}
