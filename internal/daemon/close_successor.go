package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shortid"
)

// closeSuccessor resolves the issue named by the effective close of a
// duplicate or superseded issue. It returns nil when the issue is not such a
// close, when the caller is issue-scoped (scoped history redacts successor
// evidence), when the close is not visible in the caller's history of the
// issue, when the evidence is not a UID ref (older closes), or when the named
// issue is gone, not visible to the caller, or in an archived project.
func closeSuccessor(ctx context.Context, store db.Storage, names *projectNames, issue db.Issue) (*api.IssueRef, error) {
	if issue.Status != "closed" || issue.ClosedReason == nil {
		return nil, nil
	}
	if reason := *issue.ClosedReason; reason != "duplicate" && reason != "superseded" {
		return nil, nil
	}
	if issueScopeFromContext(ctx) != nil {
		return nil, nil
	}
	event, err := effectiveIssueCloseEvent(ctx, store, issue)
	if err != nil || event == nil {
		return nil, err
	}
	// Host permission was checked for the issue's current project only. A close
	// recorded in another project (the issue moved since) is evidence the host
	// never authorized, so it stays out.
	if event.ProjectID != issue.ProjectID && hostAccessGoverns(ctx) {
		return nil, nil
	}
	var payload struct {
		Evidence []db.Evidence `json:"evidence"`
	}
	if json.Unmarshal([]byte(event.Payload), &payload) != nil {
		return nil, nil
	}
	idx := slices.IndexFunc(payload.Evidence, func(e db.Evidence) bool {
		return (e.Type == "duplicate-of" || e.Type == "superseded-by") && e.IssueRef != ""
	})
	if idx < 0 {
		return nil, nil
	}
	// The caller's history decides visibility: effectiveIssueCloseEvent hides
	// a close the caller's history does not show, and the lookups below filter
	// by the caller's authorized projects. Embedded host principals are checked
	// per project by the host controller instead, and names.name consults it:
	// a denial there would fail the whole read and an allow would widen the
	// request's host scope. So hosts only get successors in the closed issue's
	// own project, decided before names.name runs.
	target, err := closeEvidenceTarget(ctx, store, payload.Evidence[idx].IssueRef)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if target.ProjectID != issue.ProjectID && hostAccessGoverns(ctx) {
		return nil, nil
	}
	live, err := names.live(ctx, target.ProjectID)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, nil
	}
	name, err := names.name(ctx, target.ProjectID)
	if err != nil {
		return nil, err
	}
	ref := issueRefFromDB(target, name)
	return &ref, nil
}

// closeEvidenceTarget resolves the issue a close's evidence names. Only a UID
// ref resolves; closes recorded before evidence refs were stored as UIDs show
// the reason without a successor.
func closeEvidenceTarget(ctx context.Context, store db.Storage, ref string) (db.Issue, error) {
	parsed, err := shortid.Parse(ref)
	if err != nil || parsed.ULID == "" {
		return db.Issue{}, db.ErrNotFound
	}
	return store.IssueByUID(ctx, parsed.ULID, db.IncludeDeletedNo)
}

// addUnblocked is advisory. Publish both fields only after all lookups succeed.
func addUnblocked(ctx context.Context, store db.Storage, old db.Issue, evidence []db.Evidence, out *api.MutationResponse) {
	idx := slices.IndexFunc(evidence, func(e db.Evidence) bool {
		return api.EvidenceType(e.Type) == api.EvidenceDuplicateOf || api.EvidenceType(e.Type) == api.EvidenceSupersededBy
	})
	if idx < 0 {
		return
	}
	next, err := closeEvidenceTarget(ctx, store, evidence[idx].IssueRef)
	if err != nil || next.Status != "open" {
		return
	}
	names := projectNames{store: store}
	if live, err := names.live(ctx, next.ProjectID); err != nil || !live {
		return
	}
	links, err := store.RelationshipsByIssues(ctx, []int64{old.ID})
	if err != nil {
		return
	}
	ids := links[old.ID].Blocks
	if len(ids) == 0 {
		return
	}
	deps, err := store.RelationshipsByIssues(ctx, ids)
	if err != nil {
		return
	}
	openIssue := func(id int64) (*db.Issue, error) {
		issue, err := store.IssueByID(ctx, id)
		if err != nil || issue.Status != "open" {
			return nil, err
		}
		if live, err := names.live(ctx, issue.ProjectID); err != nil || !live {
			return nil, err
		}
		return &issue, nil
	}

	// Never suggest making a prerequisite of the replacement wait on it.
	seen := map[int64]bool{next.ID: true, old.ID: true}
	for frontier := []int64{next.ID}; len(frontier) > 0; {
		rels, err := store.RelationshipsByIssues(ctx, frontier)
		if err != nil {
			return
		}
		frontier = nil
		for _, rel := range rels {
			if !rel.ActivelyBlocked {
				continue
			}
			for _, id := range rel.BlockedBy {
				if seen[id] {
					continue
				}
				seen[id] = true
				blocker, err := openIssue(id)
				if err != nil {
					return
				}
				if blocker != nil {
					frontier = append(frontier, id)
				}
			}
		}
	}

	var released []api.IssueRef
dependent:
	for _, id := range ids {
		if seen[id] {
			continue
		}
		if out.Body.Changed {
			if deps[id].ActivelyBlocked {
				continue
			}
		} else {
			// In a preview the closing issue still counts as a blocker.
			for _, blocker := range deps[id].BlockedBy {
				if blocker == old.ID {
					continue
				}
				other, err := openIssue(blocker)
				if err != nil {
					return
				}
				if other != nil {
					continue dependent
				}
			}
		}
		dep, err := openIssue(id)
		if err != nil {
			return
		}
		if dep == nil {
			continue
		}
		ref, err := scopedIssueRef(ctx, store, *dep)
		if err != nil {
			return
		}
		if ref != nil {
			released = append(released, *ref)
		}
	}
	if len(released) > 0 {
		if ref, err := scopedIssueRef(ctx, store, next); err == nil && ref != nil {
			out.Body.Successor, out.Body.Unblocked = ref, released
		}
	}
}
