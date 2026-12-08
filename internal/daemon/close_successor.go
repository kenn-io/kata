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
// evidence), or when the named issue is gone, not visible to the caller, or in an
// archived project.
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
	// The caller's read rule keeps a hidden target out: effectiveIssueCloseEvent
	// hides closes recorded in a project the caller cannot read, and the
	// lookups below filter by the caller's authorized projects. Embedded host
	// principals are checked per project by the host controller instead, and
	// names.name consults it: a denial there would fail the whole read and an
	// allow would widen the request's host scope. So hosts only get successors
	// in the closed issue's own project, decided before names.name runs.
	target, err := closeEvidenceTarget(ctx, store, *event, payload.Evidence[idx].IssueRef)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if target.ProjectID != issue.ProjectID && hostAccessGoverns(ctx) {
		return nil, nil
	}
	if _, known := names.byID[target.ProjectID]; !known {
		project, err := store.ProjectByID(ctx, target.ProjectID)
		if err != nil {
			return nil, err
		}
		if project.DeletedAt != nil {
			return nil, nil
		}
	}
	name, err := names.name(ctx, target.ProjectID)
	if err != nil {
		return nil, err
	}
	ref := issueRefFromDB(target, name)
	return &ref, nil
}

// closeEvidenceTarget resolves the issue a close's evidence names. Current
// closes store the target UID; closes written before evidence refs were
// normalized hold the ref as typed (`abcd` or `project#abcd`), resolved
// against the close event's project.
func closeEvidenceTarget(ctx context.Context, store db.Storage, event db.Event, ref string) (db.Issue, error) {
	parsed, err := shortid.Parse(ref)
	if err != nil {
		return db.Issue{}, db.ErrNotFound
	}
	if parsed.ULID != "" {
		return store.IssueByUID(ctx, parsed.ULID, db.IncludeDeletedNo)
	}
	target, err := newProjectScopeEventIssueLookup(ctx, store).IssueByRef(event.ProjectUID, ref)
	if err != nil {
		return db.Issue{}, err
	}
	if target.DeletedAt != nil {
		return db.Issue{}, db.ErrNotFound
	}
	return target, nil
}
