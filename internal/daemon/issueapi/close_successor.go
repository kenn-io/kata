package issueapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	target, err := visibleSuccessor(ctx, store, names, issue)
	if err != nil || target == nil {
		return nil, err
	}
	name, err := names.name(ctx, target.ProjectID)
	if err != nil {
		return nil, err
	}
	ref := issueRefFromDB(*target, name)
	return &ref, nil
}

func visibleSuccessor(ctx context.Context, store db.Storage, names *projectNames, issue db.Issue) (*db.Issue, error) {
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
	// The caller's history decides visibility: EffectiveIssueCloseEvent hides
	// a close the caller's history does not show, and the lookups below filter
	// by the caller's authorized projects. Embedded host principals are checked
	// per project by the host controller instead, and names.name consults it:
	// a denial there would fail the whole read and an allow would widen the
	// request's host scope. So hosts only get successors in the closed issue's
	// own project, decided before names.name runs.
	target, err := successorFromEvent(ctx, store, event, db.IncludeDeletedNo)
	if err != nil || target == nil {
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
	return target, nil
}

func successorFromEvent(ctx context.Context, store db.Storage, event *db.Event, deleted db.IncludeDeleted) (*db.Issue, error) {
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
	parsed, err := shortid.Parse(payload.Evidence[idx].IssueRef)
	if err != nil || parsed.ULID == "" {
		return nil, nil
	}
	target, err := store.IssueByUID(ctx, parsed.ULID, deleted)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &target, nil
}

// checkEvidenceLoops refuses resolved evidence that leads back to the issue being
// closed. It returns the issues that it followed, which must still be unchanged
// when the close commits.
func checkEvidenceLoops(ctx context.Context, store db.Storage, closing db.Issue, evidence []db.Evidence) ([]db.IssueRevision, error) {
	var chain []db.IssueRevision
	for i, item := range evidence {
		if item.Type != string(api.EvidenceDuplicateOf) && item.Type != string(api.EvidenceSupersededBy) {
			continue
		}
		target, err := store.IssueByUID(ctx, item.IssueRef, db.IncludeDeletedNo)
		if errors.Is(err, db.ErrNotFound) {
			return nil, api.NewError(400, "validation", "evidence target issue was deleted before the close committed", "", nil)
		}
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		refusal, followed, err := checkSuccessorLoop(ctx, store, closing, target)
		if err != nil {
			return nil, httpd.InternalAPIError(err)
		}
		if refusal != "" {
			return nil, api.NewError(400, "validation", fmt.Sprintf("evidence[%d] %s: %s", i, item.Type, refusal), "", nil)
		}
		chain = append(chain, followed...)
	}
	return chain, nil
}

func checkSuccessorLoop(ctx context.Context, store db.Storage, closing, target db.Issue) (string, []db.IssueRevision, error) {
	scan := db.WithoutIssueRegistries(db.WithAuthorizedProjects(ctx, nil))
	seen := map[int64]bool{}
	var path []db.Issue
	var chain []db.IssueRevision
	for current := &target; !seen[current.ID]; {
		if current.ID == closing.ID {
			message, err := successorLoopMessage(ctx, store, closing, path)
			return message, nil, err
		}
		chain = append(chain, db.IssueRevision{IssueID: current.ID, Revision: current.Revision})
		if current.Status != "closed" || current.ClosedReason == nil ||
			(*current.ClosedReason != "duplicate" && *current.ClosedReason != "superseded") {
			break
		}
		seen[current.ID] = true
		path = append(path, *current)
		event, err := httpd.FoldIssueCloseEvent(scan, store, *current, true)
		if err != nil || event == nil {
			return "", chain, err
		}
		current, err = successorFromEvent(scan, store, event, db.IncludeDeletedYes)
		if err != nil || current == nil {
			return "", chain, err
		}
	}
	return "", chain, nil
}

func successorLoopMessage(ctx context.Context, store db.Storage, closing db.Issue, path []db.Issue) (string, error) {
	const message = "this close would leave closed issues pointing to each other in a loop"
	if scopedCloseRefusal(ctx, message, "") == "" || httpd.HostAccessGoverns(ctx) {
		return message, nil
	}
	names := &projectNames{store: store}
	name, err := names.name(ctx, closing.ProjectID)
	if err != nil {
		return "", err
	}
	start := issueRefFromDB(closing, name).QualifiedID
	refs := []string{start}
	for i, issue := range path {
		next, err := visibleSuccessor(ctx, store, names, issue)
		if err != nil || next == nil {
			return message, err
		}
		expected := closing.ID
		if i+1 < len(path) {
			expected = path[i+1].ID
		}
		if next.ID != expected {
			return message, nil
		}
		name, err := names.name(ctx, issue.ProjectID)
		if err != nil {
			return "", err
		}
		refs = append(refs, issueRefFromDB(issue, name).QualifiedID)
	}
	return fmt.Sprintf("%s: %s", message, strings.Join(append(refs, start), " -> ")), nil
}

// addUnblocked is advisory. Publish both fields only after all lookups succeed.
func addUnblocked(ctx context.Context, store db.Storage, old db.Issue, evidence []db.Evidence, out *api.MutationResponse) {
	idx := slices.IndexFunc(evidence, func(e db.Evidence) bool {
		return api.EvidenceType(e.Type) == api.EvidenceDuplicateOf || api.EvidenceType(e.Type) == api.EvidenceSupersededBy
	})
	if idx < 0 {
		return
	}
	next, err := store.IssueByUID(ctx, evidence[idx].IssueRef, db.IncludeDeletedNo)
	if err != nil || next.Status != "open" {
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
	names := projectNames{store: store}
	active := func(id int64) (bool, error) {
		issue, err := store.IssueByID(ctx, id)
		if err != nil || issue.Status != "open" {
			return false, err
		}
		return names.live(ctx, issue.ProjectID)
	}

	var released []api.IssueRef
dependent:
	for _, id := range ids {
		if id == next.ID {
			continue
		}
		for _, blocker := range deps[id].BlockedBy {
			if blocker == old.ID {
				continue
			}
			open, err := active(blocker)
			if err != nil {
				return
			}
			if open {
				continue dependent
			}
		}
		open, err := active(id)
		if err != nil {
			return
		}
		if !open {
			continue
		}
		ref, err := loadParentByID(ctx, store, id)
		if err != nil {
			return
		}
		if ref != nil {
			released = append(released, *ref)
		}
	}
	if len(released) > 0 {
		if ref, err := loadParentByID(ctx, store, next.ID); err == nil && ref != nil {
			out.Body.Successor, out.Body.Unblocked = ref, released
		}
	}
}
