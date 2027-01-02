package dbtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func checkDigestInWindow(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	p1, err := store.CreateProject(ctx, "alpha-old")
	require.NoError(t, err)
	p2, err := store.CreateProject(ctx, "beta")
	require.NoError(t, err)

	// Rename p1 so DigestInWindow must report the current project name rather
	// than the stale event.project_name snapshot.
	_, _, _, err = store.RenameProjectAndEvent(ctx, p1.ID, "alpha-new", "admin")
	require.NoError(t, err)

	ownerA := "alice"
	ownerB := "bob"
	prio1 := int64(1)
	prio2 := int64(2)

	baseIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p1.ID,
		Title:     "Target issue",
		Body:      "Initial body",
		Author:    "alice",
		Labels:    []string{"bug"},
		Owner:     &ownerA,
		Priority:  &prio1,
	})
	require.NoError(t, err)

	peerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p1.ID,
		Title:     "Peer issue",
		Author:    "bob",
		Links: []db.InitialLink{
			{Type: "blocks", ToNumber: baseIssue.ID, Incoming: true},
		},
	})
	require.NoError(t, err)

	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: baseIssue.ID,
		Author:  "alice",
		Body:    "First comment",
	})
	require.NoError(t, err)
	comment2, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: baseIssue.ID,
		Author:  "alice",
		Body:    "Second comment",
	})
	require.NoError(t, err)
	_, _, _, err = store.EditComment(ctx, db.EditCommentParams{
		IssueID:    baseIssue.ID,
		CommentUID: comment2.UID,
		Actor:      "alice",
		Body:       "Edited second comment",
	})
	require.NoError(t, err)

	_, _, err = store.AddLabelAndEvent(ctx, baseIssue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "urgent", Actor: "bob",
	})
	require.NoError(t, err)
	_, err = store.RemoveLabelAndEvent(ctx, baseIssue.ID, db.LabelEventParams{
		EventType: "issue.unlabeled", Label: "bug", Actor: "bob",
	})
	require.NoError(t, err)

	_, _, _, err = store.UpdateOwner(ctx, baseIssue.ID, &ownerB, "bob")
	require.NoError(t, err)
	_, _, _, err = store.UnassignOwner(ctx, baseIssue.ID, "bob", nil)
	require.NoError(t, err)
	_, _, _, err = store.UpdatePriority(ctx, baseIssue.ID, &prio2, "bob")
	require.NoError(t, err)
	_, _, _, err = store.UpdatePriority(ctx, baseIssue.ID, nil, "bob")
	require.NoError(t, err)

	thirdIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p1.ID,
		Title:     "Third issue",
		Author:    "bob",
	})
	require.NoError(t, err)

	link, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: baseIssue.ID, ToIssueID: thirdIssue.ID, Type: "blocks", Author: "alice",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: baseIssue.ID,
		FromShortID:  baseIssue.ShortID,
		FromUID:      baseIssue.UID,
		ToShortID:    thirdIssue.ShortID,
		ToUID:        thirdIssue.UID,
		Actor:        "alice",
	})
	require.NoError(t, err)
	_, err = store.DeleteLinkAndEvent(ctx, link, db.LinkEventParams{
		EventType:    "issue.unlinked",
		EventIssueID: baseIssue.ID,
		FromShortID:  baseIssue.ShortID,
		FromUID:      baseIssue.UID,
		ToShortID:    thirdIssue.ShortID,
		ToUID:        thirdIssue.UID,
		Actor:        "alice",
	})
	require.NoError(t, err)

	// Atomic edit emits issue.links_changed.
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:    baseIssue.ID,
		Actor:      "alice",
		AddRelated: []int64{peerIssue.ID},
	})
	require.NoError(t, err)
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:       baseIssue.ID,
		Actor:         "alice",
		RemoveRelated: []int64{peerIssue.ID},
	})
	require.NoError(t, err)

	_, _, _, err = store.CloseIssue(ctx, baseIssue.ID, "wontfix", "alice", "out of scope", nil)
	require.NoError(t, err)
	_, _, _, err = store.ReopenIssue(ctx, baseIssue.ID, "bob")
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, baseIssue.ID, "bob", "")
	require.NoError(t, err)
	_, _, _, err = store.RestoreIssue(ctx, baseIssue.ID, "bob")
	require.NoError(t, err)

	otherIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p2.ID,
		Title:     "Beta issue",
		Author:    "carol",
	})
	require.NoError(t, err)

	since := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.000Z")
	until := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000Z")

	compareWithEventsInWindow := func(runCtx context.Context, p db.EventsInWindowParams) db.DigestResult {
		t.Helper()
		got, err := store.DigestInWindow(runCtx, p)
		require.NoError(t, err)

		events, err := store.EventsInWindow(runCtx, p)
		require.NoError(t, err)
		projects, err := store.ListProjectsIncludingArchived(runCtx)
		require.NoError(t, err)
		names := make(map[int64]string, len(projects))
		for _, proj := range projects {
			names[proj.ID] = proj.Name
		}
		builder := db.NewDigestBuilder()
		for _, e := range events {
			if name, ok := names[e.ProjectID]; ok {
				e.ProjectName = name
			}
			builder.AddEvent(e)
		}
		want := builder.Build()
		require.Equal(t, want, got)
		return got
	}

	// Global digest matches EventsInWindow across renamed projects and all event types.
	global := compareWithEventsInWindow(ctx, db.EventsInWindowParams{Since: since, Until: until})
	require.Positive(t, global.EventCount)
	require.Equal(t, 1, global.Totals.Unblocked)
	require.Equal(t, 1, global.Totals.Deleted)
	require.Equal(t, 1, global.Totals.Restored)

	// Project-scoped and actor-filtered digests match EventsInWindow.
	projDigest := compareWithEventsInWindow(ctx, db.EventsInWindowParams{
		Since: since, Until: until, ProjectID: p1.ID,
	})
	for _, actor := range projDigest.Actors {
		for _, iss := range actor.Issues {
			require.Equal(t, "alpha-new", iss.ProjectName)
		}
	}
	compareWithEventsInWindow(ctx, db.EventsInWindowParams{
		Since: since, Until: until, ProjectID: p1.ID, Actors: []string{"alice"},
	})

	// Restricted caller sees only authorized project events.
	restrictedCtx := db.WithAuthorizedProjects(ctx, []string{p2.UID})
	restricted := compareWithEventsInWindow(restrictedCtx, db.EventsInWindowParams{
		Since: since, Until: until,
	})
	require.Len(t, restricted.Actors, 1)
	require.Equal(t, "carol", restricted.Actors[0].Actor)

	// Exposed-issue tracking records subject and related issues on unrestricted reads.
	exposedCtx := db.WithExposedIssues(ctx)
	_, err = store.DigestInWindow(exposedCtx, db.EventsInWindowParams{Since: since, Until: until})
	require.NoError(t, err)
	exposed := db.ExposedIssues(exposedCtx)
	require.Contains(t, exposed, baseIssue.ID)
	require.Contains(t, exposed, peerIssue.ID)
	require.Contains(t, exposed, otherIssue.ID)

	// Detached issue_id (UID-only event) still resolves short_id and exposed ID.
	if backend.DetachEventIssueID != nil {
		events, err := store.EventsInWindow(ctx, db.EventsInWindowParams{
			Since: since, Until: until, ProjectID: p2.ID,
		})
		require.NoError(t, err)
		for _, e := range events {
			if e.IssueID != nil {
				require.NoError(t, backend.DetachEventIssueID(ctx, store, e.ID))
			}
		}
		detachedCtx := db.WithExposedIssues(ctx)
		compareWithEventsInWindow(detachedCtx, db.EventsInWindowParams{
			Since: since, Until: until, ProjectID: p2.ID,
		})
		require.Contains(t, db.ExposedIssues(detachedCtx), otherIssue.ID)
	}
	return nil
}

func checkEventsAfterTypePrefix(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p1, err := store.CreateProject(ctx, "source-proj")
	require.NoError(t, err)
	p2, err := store.CreateProject(ctx, "dest-proj")
	require.NoError(t, err)

	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p1.ID, Title: "Prefix subject", Author: "worker",
	})
	require.NoError(t, err)
	for range 3 {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
			IssueID: issue.ID, Author: "worker", Body: "comment",
		})
		require.NoError(t, err)
	}
	_, closed, _, err := store.CloseIssue(ctx, issue.ID, "done", "worker", "done", nil)
	require.NoError(t, err)
	_, reopened, _, err := store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)

	// Move another issue out of p1 into p2 to create a departure event on p1.
	movedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p1.ID, Title: "Movable", Author: "worker",
	})
	require.NoError(t, err)
	moveOut, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: movedIssue.ID, FromProjectID: p1.ID, ToProjectID: p2.ID,
		IfMatchRev: movedIssue.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	require.NotNil(t, moveOut.Event)

	hwm, err := store.MaxEventID(ctx)
	require.NoError(t, err)

	// Exact rare prefix.
	got, err := store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID:  p1.ID,
		ThroughID:  hwm,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.reopened"}},
		Limit:      50,
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, reopened.UID, got[0].UID)

	// Exact Types list.
	got, err = store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: p1.ID,
		ThroughID: hwm,
		Types:     []string{"issue.closed", "issue.reopened"},
		Limit:     50,
	})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, []string{closed.UID, reopened.UID}, []string{got[0].UID, got[1].UID})

	// Partial prefix + exclusion + pagination.
	got, err = store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: p1.ID,
		ThroughID: hwm,
		TypeFilter: db.EventTypeFilter{
			Prefixes:        []string{"issue.c", "issue.commented"},
			ExcludePrefixes: []string{"issue.commented"},
		},
		Limit: 50,
	})
	require.NoError(t, err)
	var gotTypes []string
	for _, e := range got {
		gotTypes = append(gotTypes, e.Type)
	}
	require.Equal(t, []string{"issue.created", "issue.closed", "issue.created"}, gotTypes)
	require.Equal(t, created.UID, got[0].UID)

	// Departure event included when prefix matches issue.moved, omitted when excluded.
	got, err = store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID:  p1.ID,
		ThroughID:  hwm,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.moved"}},
		Limit:      50,
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, moveOut.Event.UID, got[0].UID)

	got, err = store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: p1.ID,
		ThroughID: hwm,
		TypeFilter: db.EventTypeFilter{
			Prefixes:        []string{"issue."},
			ExcludePrefixes: []string{"issue.moved"},
		},
		Limit: 50,
	})
	require.NoError(t, err)
	for _, e := range got {
		require.NotEqual(t, "issue.moved", e.Type)
	}

	// All positive prefixes shadowed by ExcludePrefixes returns no regular events.
	got, err = store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: p1.ID,
		ThroughID: hwm,
		TypeFilter: db.EventTypeFilter{
			Prefixes:        []string{"issue.commented"},
			ExcludePrefixes: []string{"issue."},
		},
		Limit: 50,
	})
	require.NoError(t, err)
	require.Empty(t, got)

	// Limit + AfterID cursor pagination works cleanly across legs.
	page1, err := store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID:  p1.ID,
		ThroughID:  hwm,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.commented"}},
		Limit:      2,
	})
	require.NoError(t, err)
	require.Len(t, page1, 2)
	page2, err := store.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID:  p1.ID,
		AfterID:    page1[1].ID,
		ThroughID:  hwm,
		TypeFilter: db.EventTypeFilter{Prefixes: []string{"issue.commented"}},
		Limit:      2,
	})
	require.NoError(t, err)
	require.Len(t, page2, 1)
	require.Greater(t, page2[0].ID, page1[1].ID)

	return nil
}
