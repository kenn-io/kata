package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// EventIssueLookup resolves the issues one event read names. It memoizes each
// lookup, including not-found results, so a page that names the same issue
// many times resolves it once. All lookups must honor the caller's project
// boundary, so a hidden issue resolves as not found and is never recorded.
type EventIssueLookup struct {
	byUID         func(string) (Issue, error)
	byRef         func(string, string) (Issue, error)
	byCommentUID  func(string) (Issue, error)
	uidIssues     map[string]Issue
	uidMissed     map[string]struct{}
	refIssues     map[string]Issue
	refMissed     map[string]struct{}
	commentIssues map[string]Issue
	commentMissed map[string]struct{}
}

// NewEventIssueLookup memoizes issue and comment-owner references for one read.
func NewEventIssueLookup(
	byUID func(string) (Issue, error), byRef func(string, string) (Issue, error),
	byCommentUID func(string) (Issue, error),
) *EventIssueLookup {
	return &EventIssueLookup{
		byUID: byUID, byRef: byRef, byCommentUID: byCommentUID,
		uidIssues: make(map[string]Issue), uidMissed: make(map[string]struct{}),
		refIssues: make(map[string]Issue), refMissed: make(map[string]struct{}),
		commentIssues: make(map[string]Issue), commentMissed: make(map[string]struct{}),
	}
}

// IssueByUID resolves an issue UID, memoizing the result.
func (l *EventIssueLookup) IssueByUID(uid string) (Issue, error) {
	return memoizedIssue(l.uidIssues, l.uidMissed, uid, func() (Issue, error) { return l.byUID(uid) })
}

// IssueByRef resolves a reference written in projectUID, memoizing the result.
func (l *EventIssueLookup) IssueByRef(projectUID, ref string) (Issue, error) {
	return memoizedIssue(l.refIssues, l.refMissed, projectUID+"\x00"+ref,
		func() (Issue, error) { return l.byRef(projectUID, ref) })
}

// CommentIssueByUID resolves the current owning issue of a snapshot reply target.
func (l *EventIssueLookup) CommentIssueByUID(uid string) (Issue, error) {
	if l.byCommentUID == nil {
		return Issue{}, ErrNotFound
	}
	return memoizedIssue(l.commentIssues, l.commentMissed, uid, func() (Issue, error) { return l.byCommentUID(uid) })
}

func memoizedIssue(
	found map[string]Issue, missed map[string]struct{}, key string, lookup func() (Issue, error),
) (Issue, error) {
	if issue, ok := found[key]; ok {
		return issue, nil
	}
	if _, ok := missed[key]; ok {
		return Issue{}, ErrNotFound
	}
	issue, err := lookup()
	if errors.Is(err, ErrNotFound) {
		missed[key] = struct{}{}
	}
	if err == nil {
		found[key] = issue
	}
	return issue, err
}

// RequiresProjectScopeReset applies EventRequiresProjectScopeReset to an event
// about to be released. An event that stays releasable has its subject and
// related issue recorded as exposed, beside the referenced issues the boundary
// check already resolved, so the project access release withholds a response
// whose issue moved into a hidden project after it was read.
func (l *EventIssueLookup) RequiresProjectScopeReset(ctx context.Context, event Event) (bool, error) {
	reset, err := EventRequiresProjectScopeReset(ctx, event, l.IssueByUID, l.IssueByRef, l.CommentIssueByUID)
	if err != nil || reset {
		return reset, err
	}
	return l.recordEventEndpoints(ctx, event)
}

// recordEventEndpoints registers the event's subject and related issue. An
// endpoint named by UID alone, as relayed events are, must resolve inside the
// caller's boundary: the event query admitted it, so a miss means the issue
// left the caller's projects since, and the event fails closed into a reset.
// Restricted reads resolve these endpoints even without a registry, so an
// event stream fails closed the same way.
func (l *EventIssueLookup) recordEventEndpoints(ctx context.Context, event Event) (bool, error) {
	_, restricted := AuthorizedProjects(ctx)
	if !restricted && issueIDSetFrom(ctx, exposedIssuesKey{}) == nil {
		return false, nil
	}
	endpoints := []struct {
		id  *int64
		uid *string
	}{{event.IssueID, event.IssueUID}, {event.RelatedIssueID, event.RelatedIssueUID}}
	for _, endpoint := range endpoints {
		if endpoint.id != nil {
			RecordExposedIssue(ctx, *endpoint.id)
			continue
		}
		if endpoint.uid == nil || *endpoint.uid == "" {
			continue
		}
		issue, err := l.IssueByUID(*endpoint.uid)
		if errors.Is(err, ErrNotFound) {
			if restricted {
				return true, nil
			}
			continue
		}
		if err != nil {
			return false, fmt.Errorf("resolving event %d issue %s: %w", event.ID, *endpoint.uid, err)
		}
		RecordExposedIssue(ctx, issue.ID)
	}
	return false, nil
}

// RecordSearchCloses registers references from the close events that matched
// the returned page. The search predicate already enforced project access.
// If a reference has since moved out of scope, withhold the stale page.
func (l *EventIssueLookup) RecordSearchCloses(ctx context.Context, uids []string, load func(context.Context, []string) ([]Event, error)) error {
	if len(uids) == 0 || issueIDSetFrom(ctx, exposedIssuesKey{}) == nil {
		return nil
	}
	// A close may match several query words, including after a project move.
	slices.Sort(uids)
	events, err := load(ctx, slices.Compact(uids))
	if err != nil {
		return err
	}
	for _, event := range events {
		reset, err := l.RequiresProjectScopeReset(ctx, event)
		if err != nil {
			return err
		}
		if reset {
			return ErrNotFound
		}
	}
	return nil
}
