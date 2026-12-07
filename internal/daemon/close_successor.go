package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// closeSuccessor resolves the issue named by the effective close of a
// duplicate or superseded issue. It returns nil when the issue is not such a
// close, when the caller is issue-scoped (scoped history redacts successor
// evidence), or when the named issue is gone or not visible to the caller.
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
	target, err := store.IssueByUID(ctx, payload.Evidence[idx].IssueRef, db.IncludeDeletedNo)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if allowed, restricted := db.AuthorizedProjects(ctx); restricted {
		project, err := store.ProjectByID(ctx, target.ProjectID)
		if errors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(allowed, project.UID) {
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
