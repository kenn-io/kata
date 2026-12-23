package issueapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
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
	if httpd.IssueScopeFromContext(ctx) != nil {
		return nil, nil
	}
	event, err := httpd.EffectiveIssueCloseEvent(ctx, store, issue)
	if err != nil || event == nil {
		return nil, err
	}
	// Host permission was checked for the issue's current project only. A close
	// recorded in another project (the issue moved since) is evidence the host
	// never authorized, so it stays out.
	if event.ProjectID != issue.ProjectID && httpd.HostAccessGoverns(ctx) {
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
	// The caller's history decides visibility: EffectiveIssueCloseEvent hides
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
	if target.ProjectID != issue.ProjectID && httpd.HostAccessGoverns(ctx) {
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
