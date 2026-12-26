package dbtest

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

// RunUISnapshotGraphReachContract checks that graph traversal stays within visible issues.
func RunUISnapshotGraphReachContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	spoke, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	archived, err := store.CreateProject(ctx, "archived-project")
	require.NoError(t, err)
	source := createCursorIssue(ctx, t, store, project.ID, "S")
	a := createCursorIssue(ctx, t, store, project.ID, "A")
	b := createCursorIssue(ctx, t, store, project.ID, "B")
	x := createCursorIssue(ctx, t, store, project.ID, "X")
	y := createCursorIssue(ctx, t, store, project.ID, "Y")
	d := createCursorIssue(ctx, t, store, project.ID, "D")
	z := createCursorIssue(ctx, t, store, project.ID, "Z")
	removed := createCursorIssue(ctx, t, store, archived.ID, "Archived bridge")
	w := createCursorIssue(ctx, t, store, project.ID, "W")
	p := createCursorIssue(ctx, t, store, spoke.ID, "P")
	q := createCursorIssue(ctx, t, store, project.ID, "Q")
	for _, link := range []struct {
		from, to db.Issue
		kind     string
	}{
		{source, a, "blocks"}, {b, a, "parent"}, {x, y, "related"},
		{source, d, "related"}, {d, z, "blocks"},
		{source, removed, "related"}, {removed, w, "blocks"},
		{source, p, "related"}, {p, q, "blocks"},
	} {
		createCursorLink(ctx, t, store, link.from, link.to, link.kind)
	}
	_, _, _, err = store.SoftDeleteIssue(ctx, d.ID, "user-a", "")
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archived.ID, Actor: "user-a", Force: true})
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		query  db.UISnapshotQuery
		issues []string
		links  [][3]string
	}{
		{"reachable", ctx, db.UISnapshotQuery{SelectedIssueUID: source.UID},
			[]string{source.UID, a.UID, b.UID, p.UID, q.UID},
			[][3]string{{source.UID, a.UID, "blocks"}, {b.UID, a.UID, "parent"}, {source.UID, p.UID, "related"}, {p.UID, q.UID, "blocks"}}},
		{"authorized projects", db.WithAuthorizedProjects(ctx, []string{project.UID}), db.UISnapshotQuery{SelectedIssueUID: source.UID},
			[]string{source.UID, a.UID, b.UID}, [][3]string{{source.UID, a.UID, "blocks"}, {b.UID, a.UID, "parent"}}},
		{"allowlist", ctx, db.UISnapshotQuery{SelectedIssueUID: source.UID, AllowedIssueIDs: []int64{source.ID, b.ID}},
			[]string{source.UID}, nil},
		{"no selection", ctx, db.UISnapshotQuery{}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.query.View = "all-open"
			tc.query.IncludeGraph = true
			snapshot, err := store.(db.UIStore).ReadUISnapshot(tc.ctx, tc.query)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.issues, uiIssueUIDs(snapshot.GraphIssues))
			links := make([][3]string, 0, len(snapshot.GraphLinks))
			for _, link := range snapshot.GraphLinks {
				links = append(links, [3]string{link.FromIssueUID, link.ToIssueUID, link.Type})
			}
			require.ElementsMatch(t, tc.links, links)
		})
	}
}

// RunUISnapshotGraphStatementsContract checks that a selected issue's links and
// graph cost the same number of statements however many links they hold. store
// must count statements run under a sqlcount.Counter context.
func RunUISnapshotGraphStatementsContract(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	source := createCursorIssue(ctx, t, store, project.ID, "Source")
	link := func(count int) {
		for range count {
			createCursorLink(ctx, t, store, source, createCursorIssue(ctx, t, store, project.ID, "Peer"), "blocks")
		}
		// A deleted peer is outside the graph but still exists, so its link is
		// neither a graph link nor an unresolved reference.
		deleted := createCursorIssue(ctx, t, store, project.ID, "Deleted peer")
		createCursorLink(ctx, t, store, source, deleted, "blocks")
		_, _, _, err := store.SoftDeleteIssue(ctx, deleted.ID, "user-a", "")
		require.NoError(t, err)
	}
	statements := func(wantLinks int) int64 {
		var counter sqlcount.Counter
		snapshot, err := store.(db.UIStore).ReadUISnapshot(counter.Context(ctx), db.UISnapshotQuery{
			View: "all-open", SelectedIssueUID: source.UID, IncludeGraph: true,
		})
		require.NoError(t, err)
		require.Len(t, snapshot.SelectedLinks, wantLinks)
		require.Len(t, snapshot.GraphLinks, wantLinks)
		require.Empty(t, snapshot.GraphUnresolvedRefs)
		return counter.Count()
	}
	link(1)
	few := statements(1)
	require.Positive(t, few)
	link(4)
	require.Equal(t, few, statements(5))
}

// RunUISnapshotUnresolvedGraphContract checks which end of a graph link is
// reported when that end's issue no longer exists. exec must run statements
// with foreign keys and link triggers off.
func RunUISnapshotUnresolvedGraphContract(t *testing.T, store db.Storage, exec func(statement string)) {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	source := createCursorIssue(ctx, t, store, project.ID, "Source")
	const missingBlocked, missingBlocker = "01J00000000000000000000001", "01J00000000000000000000002"
	const missingParent, missingChild = "01J00000000000000000000003", "01J00000000000000000000004"
	for _, link := range []struct {
		fromID, toID   int64
		fromUID, toUID string
		kind           string
	}{
		{source.ID, 9001, source.UID, missingBlocked, "blocks"},
		{9002, source.ID, missingBlocker, source.UID, "blocks"},
		{source.ID, 9003, source.UID, missingParent, "parent"},
		{9004, source.ID, missingChild, source.UID, "parent"},
	} {
		exec(fmt.Sprintf(`INSERT INTO links(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author)
			VALUES(%d, %d, '%s', '%s', '%s', 'user-a')`, link.fromID, link.toID, link.fromUID, link.toUID, link.kind))
	}
	snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", SelectedIssueUID: source.UID, IncludeGraph: true,
	})
	require.NoError(t, err)
	require.Equal(t, []db.UIGraphUnresolvedRef{
		{UID: missingBlocked, Side: "to", Kind: "blocks", OtherUID: source.UID},
		{UID: missingBlocker, Side: "from", Kind: "blocks", OtherUID: source.UID},
		{UID: missingParent, Side: "from", Kind: "parent", OtherUID: source.UID},
		{UID: missingChild, Side: "to", Kind: "parent", OtherUID: source.UID},
	}, snapshot.GraphUnresolvedRefs)
	require.Equal(t, []db.UIGraphEdge{
		{FromUID: source.UID, ToUID: missingBlocked, Kind: "blocks", Layout: true},
		{FromUID: missingBlocker, ToUID: source.UID, Kind: "blocks", Layout: true},
		{FromUID: missingParent, ToUID: source.UID, Kind: "parent", Layout: true},
		{FromUID: source.UID, ToUID: missingChild, Kind: "parent", Layout: true},
	}, snapshot.GraphEdges)
}

// RunUISnapshotOpenPageContract checks that a page ends on the same row as the browser list.
func RunUISnapshotOpenPageContract(t *testing.T, store interface {
	db.Storage
	db.UIStore
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, newestStamp string) {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	issues := make([]db.Issue, 4)
	for i := range issues {
		issues[i] = createCursorIssue(ctx, t, store, project.ID, fmt.Sprintf("Task %d", i))
	}
	slices.SortFunc(issues, func(a, b db.Issue) int { return strings.Compare(a.UID, b.UID) })
	for i, stamp := range []string{
		newestStamp, "2026-10-01T20:00:00.123001Z",
		"2026-10-01T20:00:00.123999Z", "2026-10-01T01:00:00Z",
	} {
		_, err := store.ExecContext(ctx, `UPDATE issues SET updated_at=$1 WHERE id=$2`, stamp, issues[i].ID)
		require.NoError(t, err)
	}
	ordinary, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{issues[2].UID, issues[1].UID}, uiIssueUIDs(ordinary.Issues))
	want := []string{issues[0].UID, issues[1].UID}
	for _, query := range []db.UISnapshotQuery{
		{Limit: 1}, {Limit: 2}, {Limit: 2, Statuses: []string{"ready"}},
	} {
		query.View, query.Preview = "all-open", true
		page, err := store.ReadUISnapshot(ctx, query)
		require.NoError(t, err)
		assert.Equal(t, want[:query.Limit], uiIssueUIDs(page.Issues), "%+v", query)
	}

	parent := issues[3]
	_, err = store.ExecContext(ctx, `UPDATE issues SET metadata='{"scheduled_on":"2099-01-02T01:00:00Z"}' WHERE id=$1`, parent.ID)
	require.NoError(t, err)
	createCursorLink(ctx, t, store, issues[0], parent, "parent")
	createCursorLink(ctx, t, store, issues[1], parent, "related")
	for _, want := range []string{"2099-01-01", ""} {
		if want == "" {
			for _, issue := range []db.Issue{issues[0], parent} {
				_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "user-a", "Completed", nil)
				require.NoError(t, err)
			}
		}
		page, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Statuses: []string{"all"}, Limit: 4, Preview: true, TimeZone: "America/New_York"})
		require.NoError(t, err)
		require.Len(t, page.CollectionLinks, 2)
		for _, link := range page.CollectionLinks {
			if link.Type == "parent" {
				assert.Equal(t, want, link.ToScheduledOnDate)
			} else {
				assert.Empty(t, link.ToScheduledOnDate)
			}
		}
	}
}

// RunUISnapshotCompletenessContract verifies that an unbounded browser
// snapshot returns the complete matching authority set.
func RunUISnapshotCompletenessContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	const issueCount = 501
	for idx := range issueCount {
		createCursorIssue(ctx, t, store, project.ID, fmt.Sprintf("Example issue %03d", idx))
	}

	snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Len(t, snapshot.Issues, issueCount)
}

// RunUISnapshotAuthorityReuseContract verifies that a store omits only the
// cached collection portion when the expected cursor matches its consistent
// read, and rebuilds complete authority after a durable mutation.
func RunUISnapshotAuthorityReuseContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	issue := createCursorIssue(ctx, t, store, project.ID, "Selected issue")
	_, _, err := store.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "important", Actor: "user-a",
	})
	require.NoError(t, err)

	full, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.NotEmpty(t, full.Issues)
	cursor := full.Cursor
	reused, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", SelectedIssueUID: issue.UID, IncludeHistory: true,
		ReuseAuthorityCursor: &cursor,
	})
	require.NoError(t, err)
	require.True(t, reused.AuthorityReused)
	require.Empty(t, reused.Projects)
	require.Empty(t, reused.Issues)
	require.NotNil(t, reused.SelectedIssue)
	require.Equal(t, []string{"important"}, reused.SelectedIssue.Labels)

	created := createCursorIssue(ctx, t, store, project.ID, "New issue")
	rebuilt, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ReuseAuthorityCursor: &cursor,
	})
	require.NoError(t, err)
	require.False(t, rebuilt.AuthorityReused)
	require.Greater(t, rebuilt.Cursor, cursor)
	require.Contains(t, uiIssueUIDs(rebuilt.Issues), created.UID)
}

// RunUISnapshotMutationCursorContract verifies that every persisted mutation
// visible to a browser snapshot advances the durable event cursor. Open must
// return a fresh store for each subtest.
func RunUISnapshotMutationCursorContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	t.Run("state changes advance", func(t *testing.T) {
		tests := []struct {
			name string
			run  func(context.Context, *testing.T, db.Storage)
		}{
			{name: "project create", run: cursorProjectCreate},
			{name: "project rename", run: cursorProjectRename},
			{name: "project hard delete", run: cursorProjectHardDelete},
			{name: "issue", run: cursorIssue},
			{name: "metadata", run: cursorMetadata},
			{name: "owner", run: cursorOwner},
			{name: "label", run: cursorLabel},
			{name: "comment", run: cursorComment},
			{name: "link", run: cursorLink},
			{name: "checklist", run: cursorChecklist},
			{name: "close", run: cursorClose},
			{name: "reopen", run: cursorReopen},
			{name: "delete", run: cursorDelete},
			{name: "restore", run: cursorRestore},
			{name: "recurrence", run: cursorRecurrence},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				store := open(t)
				uiStore, ok := store.(db.UIStore)
				require.True(t, ok, "storage backend must implement db.UIStore")
				ctx := t.Context()
				before, err := uiStore.UIEventCursor(ctx)
				require.NoError(t, err)
				test.run(ctx, t, store)
				after, err := uiStore.UIEventCursor(ctx)
				require.NoError(t, err)
				require.Greater(t, after, before, "persisted UI state change must advance cursor")
			})
		}
	})

	t.Run("project merge advances", func(t *testing.T) {
		store := open(t)
		uiStore, ok := store.(db.UIStore)
		require.True(t, ok, "storage backend must implement db.UIStore")
		ctx := t.Context()
		target := createCursorProject(ctx, t, store)
		source, err := store.CreateProject(ctx, "example-workspace")
		require.NoError(t, err)
		before, err := uiStore.UIEventCursor(ctx)
		require.NoError(t, err)

		_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: source.ID,
			TargetProjectID: target.ID,
		})
		require.NoError(t, err)
		after, err := uiStore.UIEventCursor(ctx)
		require.NoError(t, err)
		require.Greater(t, after, before, "project merge must invalidate existing snapshot ETags")
	})

	t.Run("no-op and rejected writes do not advance", func(t *testing.T) {
		store := open(t)
		uiStore, ok := store.(db.UIStore)
		require.True(t, ok, "storage backend must implement db.UIStore")
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue := createCursorIssue(ctx, t, store, project.ID, "Unchanged title")

		before, err := uiStore.UIEventCursor(ctx)
		require.NoError(t, err)
		_, err = store.RenameProject(ctx, project.ID, project.Name)
		require.NoError(t, err)
		requireCursorUnchanged(ctx, t, uiStore, before)

		title := issue.Title
		_, event, changed, err := store.EditIssue(ctx, db.EditIssueParams{
			IssueID: issue.ID, Title: &title, Actor: "user-a",
		})
		require.NoError(t, err)
		require.False(t, changed)
		require.Nil(t, event)
		requireCursorUnchanged(ctx, t, uiStore, before)

		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Actor: "user-a"})
		require.Error(t, err)
		requireCursorUnchanged(ctx, t, uiStore, before)

		out, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "user-a", Patch: map[string]jsontext.Value{},
		})
		require.NoError(t, err)
		require.False(t, out.Changed)
		requireCursorUnchanged(ctx, t, uiStore, before)

		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "user-a",
			Patch: map[string]jsontext.Value{"checklist": jsontext.Value(`{"invalid":true}`)},
		})
		require.Error(t, err)
		requireCursorUnchanged(ctx, t, uiStore, before)
	})
}

// RunUISnapshotCollectionContract verifies the browser collection authority
// needed by the ported Kata issue list on every storage backend.
func RunUISnapshotCollectionContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	parent := createCursorIssue(ctx, t, store, project.ID, "Parent issue")
	child := createCursorIssue(ctx, t, store, project.ID, "Child issue")
	blocker := createCursorIssue(ctx, t, store, project.ID, "Blocker issue")
	blocked := createCursorIssue(ctx, t, store, project.ID, "Blocked issue")
	removed := createCursorIssue(ctx, t, store, project.ID, "Removed child issue")
	createWithMetadata := func(title string, metadata map[string]jsontext.Value) db.Issue {
		issue, _, createErr := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: title, Author: "user-a", Metadata: metadata,
		})
		require.NoError(t, createErr)
		return issue
	}
	today := time.Now().UTC()
	someday := createWithMetadata("Someday issue", map[string]jsontext.Value{
		"someday": jsontext.Value(`true`),
	})
	futureScheduled := createWithMetadata("Future scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.AddDate(0, 0, 1).Format(time.DateOnly))),
	})
	somedayFalse := createWithMetadata("Someday false issue", map[string]jsontext.Value{
		"someday": jsontext.Value(`false`),
	})
	todayScheduled := createWithMetadata("Today scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.Format(time.DateOnly))),
	})
	pastScheduled := createWithMetadata("Past scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(fmt.Sprintf("%q", today.AddDate(-1, 0, 0).Format(time.DateOnly))),
	})
	createCursorLink(ctx, t, store, child, parent, "parent")
	createCursorLink(ctx, t, store, blocker, blocked, "blocks")
	createCursorLink(ctx, t, store, removed, parent, "parent")
	_, _, changed, err := store.SoftDeleteIssue(ctx, removed.ID, "user-a", "")
	require.NoError(t, err)
	require.True(t, changed)

	ready, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"}, ReadyAt: today.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		parent.UID, child.UID, blocker.UID, somedayFalse.UID, todayScheduled.UID, pastScheduled.UID,
	}, uiIssueUIDs(ready.Issues))
	require.NotContains(t, uiIssueUIDs(ready.Issues), someday.UID)
	require.NotContains(t, uiIssueUIDs(ready.Issues), futureScheduled.UID)

	rolled, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"},
		ReadyAt: today.AddDate(0, 0, 1).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.Contains(t, uiIssueUIDs(rolled.Issues), futureScheduled.UID)
	require.NotContains(t, uiIssueUIDs(rolled.Issues), someday.UID)

	readyAt := time.Date(2026, 9, 1, 0, 30, 0, 0, time.UTC)
	westScheduled := createWithMetadata("West-zone scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T09:00"`),
		"timezone":     jsontext.Value(`"America/Los_Angeles"`),
	})
	eastScheduled := createWithMetadata("East-zone scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T09:00"`),
		"timezone":     jsontext.Value(`"Asia/Tokyo"`),
	})
	dueInstant := createWithMetadata("Due instant", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:30:00Z"`),
	})
	futureInstant := createWithMetadata("Future instant", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:31:00Z"`),
	})
	timed, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"}, ReadyAt: readyAt.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.NotContains(t, uiIssueUIDs(timed.Issues), westScheduled.UID)
	require.Contains(t, uiIssueUIDs(timed.Issues), eastScheduled.UID)
	require.Contains(t, uiIssueUIDs(timed.Issues), dueInstant.UID)
	require.NotContains(t, uiIssueUIDs(timed.Issues), futureInstant.UID)
	defaultScheduled := createWithMetadata("Default-zone scheduled issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01"`),
	})
	defaultZoned, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"}, ReadyAt: readyAt.Format(time.RFC3339Nano),
		DefaultTimezone: "America/Los_Angeles",
	})
	require.NoError(t, err)
	require.NotContains(t, uiIssueUIDs(defaultZoned.Issues), defaultScheduled.UID)
	require.Contains(t, uiIssueUIDs(defaultZoned.Issues), eastScheduled.UID,
		"an issue timezone must override the daemon default")

	limitDue := createWithMetadata("Limit due issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:30:00Z"`),
	})
	createWithMetadata("Limit parked issue", map[string]jsontext.Value{
		"scheduled_on": jsontext.Value(`"2026-09-01T00:31:00Z"`),
	})
	limited, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"}, ReadyAt: readyAt.Format(time.RFC3339Nano), Limit: 1,
	})
	require.NoError(t, err)
	require.Equal(t, []string{limitDue.UID}, uiIssueUIDs(limited.Issues))

	parents, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Relationships: []string{"child"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{parent.UID}, uiIssueUIDs(parents.Issues))

	children, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Relationships: []string{"parent"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{child.UID}, uiIssueUIDs(children.Issues))

	collection, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Len(t, collection.CollectionLinks, 2)

	bounded, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", AllowedIssueIDs: []int64{parent.ID}, Limit: 1,
	})
	require.NoError(t, err)
	require.Equal(t, []string{parent.UID}, uiIssueUIDs(bounded.Issues),
		"authorization candidates must be applied before the collection limit")
	empty, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", AllowedIssueIDs: []int64{}, Limit: 1,
	})
	require.NoError(t, err)
	require.Empty(t, empty.Issues)
	references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{
		AllowedIssueIDs: []int64{child.ID}, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, references.Issues, 1)
	require.Equal(t, child.UID, references.Issues[0].UID)

	closedLinked := createCursorIssue(ctx, t, store, project.ID, "Closed linked issue")
	createCursorLink(ctx, t, store, parent, closedLinked, "blocks")
	_, _, changed, err = store.CloseIssue(
		ctx, closedLinked.ID, "done", "user-a", "Completed example work", nil,
	)
	require.NoError(t, err)
	require.True(t, changed)

	for status, want := range map[string]string{"open": parent.UID, "closed": closedLinked.UID} {
		references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{
			AllowedIssueIDs: []int64{parent.ID, closedLinked.ID}, Status: status, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, references.Issues, 1)
		require.Equal(t, want, references.Issues[0].UID)
	}

	graph, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", SelectedIssueUID: parent.UID, IncludeGraph: true,
	})
	require.NoError(t, err)
	require.Contains(t, uiIssueUIDs(graph.GraphIssues), closedLinked.UID,
		"graph authority must not inherit the collection's open-status filter")
	require.NotEmpty(t, graph.GraphLinks)

	searchProject, err := store.CreateProject(ctx, "North Équipe")
	require.NoError(t, err)
	searchTarget := createCursorIssue(ctx, t, store, searchProject.ID, "Alpha task")
	createCursorIssue(ctx, t, store, searchProject.ID, "Beta task")
	for _, text := range []string{
		"north equipe#" + strings.ToUpper(searchTarget.ShortID) + " alpha",
		"#" + searchTarget.ShortID,
	} {
		found, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Text: text})
		require.NoError(t, err)
		require.Equal(t, []string{searchTarget.UID}, uiIssueUIDs(found.Issues), "text %q", text)
	}

	for _, text := range []string{
		"#", "E#", "north equipe",
		"North Équipe#" + searchTarget.ShortID + " beta",
		"North Équipe#" + searchTarget.ShortID + " quipe",
	} {
		found, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Text: text})
		require.NoError(t, err)
		assert.Empty(t, uiIssueUIDs(found.Issues), "text %q", text)
	}

	addCursorLabel(ctx, t, store, searchTarget, "ui")
	labeled, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Labels: []string{"UI"}})
	require.NoError(t, err)
	require.Equal(t, []string{searchTarget.UID}, uiIssueUIDs(labeled.Issues))
}

// RunUIReferenceSearchContract checks case-insensitive task picker searches.
func RunUIReferenceSearchContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok)
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "Équipe")
	require.NoError(t, err)
	report := createCursorIssue(ctx, t, store, project.ID, "Отчёт по продажам: snake_case done")
	other := createCursorProject(ctx, t, store)
	createCursorIssue(ctx, t, store, other.ID, "snakeXcase done")

	for _, query := range []string{
		"Отчёт", "отчёт", "snake_case", "équipe", "équipe#" + report.ShortID,
		"отчёт done", "done отчёт",
	} {
		references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{Query: query, Limit: 20})
		require.NoError(t, err)
		require.Len(t, references.Issues, 1, "query %q", query)
		require.Equal(t, report.UID, references.Issues[0].UID, "query %q", query)
	}
	for _, query := range []string{"отчёт missing", "équipe done"} {
		references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{Query: query, Limit: 20})
		require.NoError(t, err)
		require.Empty(t, references.Issues, "query %q", query)
	}

	earlier, err := store.CreateProject(ctx, "Aardvark")
	require.NoError(t, err)
	createCursorIssue(ctx, t, store, earlier.ID, "Page about login")
	phrase := createCursorIssue(ctx, t, store, project.ID, "Add login page")
	references, err := uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{Query: "Login  page", Limit: 1})
	require.NoError(t, err)
	require.Len(t, references.Issues, 1)
	require.Equal(t, phrase.UID, references.Issues[0].UID)

	createCursorIssue(ctx, t, store, earlier.ID, "Form for signup")
	literal := createCursorIssue(ctx, t, store, project.ID, "Add signup  form")
	references, err = uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{Query: "Signup  form", Limit: 1})
	require.NoError(t, err)
	require.Len(t, references.Issues, 1)
	require.Equal(t, literal.UID, references.Issues[0].UID)

	var pasted strings.Builder
	for i := range 1100 {
		fmt.Fprintf(&pasted, "word%d ", i)
	}
	references, err = uiStore.ReadUIReferences(ctx, db.UIReferencesQuery{Query: pasted.String(), Limit: 1})
	require.NoError(t, err)
	require.Empty(t, references.Issues)
}

// RunUISnapshotChildLinkContract verifies that the parent links in a browser
// snapshot's collection_links let a client count a parent's open and total
// children exactly as the store's child counts do, on every storage backend.
func RunUISnapshotChildLinkContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	primary, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	spoke, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	archived, err := store.CreateProject(ctx, "archived-project")
	require.NoError(t, err)

	lonelyParent := createCursorIssue(ctx, t, store, primary.ID, "Lonely parent issue")
	parent := createCursorIssue(ctx, t, store, primary.ID, "Parent issue")
	openChild := createCursorIssue(ctx, t, store, primary.ID, "Open child")
	closedChild := createCursorIssue(ctx, t, store, primary.ID, "Closed child")
	deletedChild := createCursorIssue(ctx, t, store, primary.ID, "Deleted child")
	spokeChild := createCursorIssue(ctx, t, store, spoke.ID, "Spoke child")
	archivedChild := createCursorIssue(ctx, t, store, archived.ID, "Archived child")
	archivedLonelyChild := createCursorIssue(ctx, t, store, archived.ID, "Archived lonely child")

	// Label the lonely parent first and the parent last so the parent sorts
	// first by updated_at DESC and a Limit of 1 returns it.
	addCursorLabel(ctx, t, store, lonelyParent, "parent-row")
	for _, child := range []db.Issue{openChild, closedChild, deletedChild, spokeChild, archivedChild} {
		createCursorLink(ctx, t, store, child, parent, "parent")
	}
	createCursorLink(ctx, t, store, archivedLonelyChild, lonelyParent, "parent")
	_, _, changed, err := store.CloseIssue(ctx, closedChild.ID, "done", "user-a", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	_, _, changed, err = store.SoftDeleteIssue(ctx, deletedChild.ID, "user-a", "")
	require.NoError(t, err)
	require.True(t, changed)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archived.ID, Actor: "user-a", Force: true,
	})
	require.NoError(t, err)
	addCursorLabel(ctx, t, store, parent, "parent-row")

	children := []string{openChild.UID, closedChild.UID, spokeChild.UID}
	allChildren := []string{
		openChild.UID, closedChild.UID, deletedChild.UID, spokeChild.UID,
		archivedChild.UID, archivedLonelyChild.UID,
	}
	rels, err := store.RelationshipsByIssues(ctx, []int64{parent.ID, lonelyParent.ID})
	require.NoError(t, err)
	require.Equal(t, db.ChildCounts{Open: 2, Total: 3}, rels[parent.ID].Children)
	require.Equal(t, db.ChildCounts{}, rels[lonelyParent.ID].Children)

	intents := map[string]db.UISnapshotQuery{
		"label":          {View: "all-open", Labels: []string{"parent-row"}},
		"label+project":  {View: "all-open", Labels: []string{"parent-row"}, ProjectUID: primary.UID},
		"label+limit":    {View: "all-open", Labels: []string{"parent-row"}, Limit: 1},
		"label+hasChild": {View: "all-open", Labels: []string{"parent-row"}, Relationships: []string{"child"}},
		"label+text":     {View: "all-open", Labels: []string{"parent-row"}, Text: "parent issue"},
	}
	for name, query := range intents {
		t.Run(name, func(t *testing.T) {
			snap, readErr := uiStore.ReadUISnapshot(ctx, query)
			require.NoError(t, readErr)
			uids := uiIssueUIDs(snap.Issues)
			require.Contains(t, uids, parent.UID)
			for _, uid := range allChildren {
				require.NotContains(t, uids, uid)
			}
			var fromUIDs []string
			for _, link := range snap.CollectionLinks {
				if link.Type != "parent" || link.ToIssueUID != parent.UID {
					continue
				}
				fromUIDs = append(fromUIDs, link.FromIssueUID)
				if link.FromIssueUID == closedChild.UID {
					require.Equal(t, "closed", link.FromStatus)
				}
			}
			require.ElementsMatch(t, children, fromUIDs)
			require.Equal(t, db.ChildCounts{Open: 2, Total: 3},
				uiParentLinkCounts(snap.CollectionLinks, parent.UID))
			require.Equal(t, rels[parent.ID].Children,
				uiParentLinkCounts(snap.CollectionLinks, parent.UID))
			if name == "label" {
				require.Contains(t, uids, lonelyParent.UID)
			}
			if slices.Contains(uids, lonelyParent.UID) {
				require.Equal(t, db.ChildCounts{},
					uiParentLinkCounts(snap.CollectionLinks, lonelyParent.UID))
				require.Equal(t, rels[lonelyParent.ID].Children,
					uiParentLinkCounts(snap.CollectionLinks, lonelyParent.UID))
			}
		})
	}

	t.Run("restricted", func(t *testing.T) {
		scoped := db.WithAuthorizedProjects(ctx, []string{primary.UID})
		snap, readErr := uiStore.ReadUISnapshot(scoped, intents["label"])
		require.NoError(t, readErr)
		scopedRels, relErr := store.RelationshipsByIssues(scoped, []int64{parent.ID, lonelyParent.ID})
		require.NoError(t, relErr)
		require.Contains(t, uiIssueUIDs(snap.Issues), parent.UID)
		require.Contains(t, uiIssueUIDs(snap.Issues), lonelyParent.UID)
		want := db.ChildCounts{Open: 1, Total: 2}
		require.Equal(t, want, scopedRels[parent.ID].Children)
		require.Equal(t, want, uiParentLinkCounts(snap.CollectionLinks, parent.UID))
		require.Equal(t, db.ChildCounts{}, scopedRels[lonelyParent.ID].Children)
		require.Equal(t, db.ChildCounts{}, uiParentLinkCounts(snap.CollectionLinks, lonelyParent.UID))
	})
}

// RunUISnapshotSelectedLinkTitleContract verifies that the selected issue's
// links name peers the collection's status filter omits, within the caller's
// authorized issues.
func RunUISnapshotSelectedLinkTitleContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	selected := createCursorIssue(ctx, t, store, project.ID, "Selected issue")
	closed := createCursorIssue(ctx, t, store, project.ID, "Closed peer")
	hidden := createCursorIssue(ctx, t, store, project.ID, "Hidden peer")
	createCursorLink(ctx, t, store, closed, selected, "blocks")
	createCursorLink(ctx, t, store, selected, hidden, "related")
	_, _, _, err := store.CloseIssue(ctx, closed.ID, "done", "user-a", "Finished the example work", nil)
	require.NoError(t, err)

	type titles struct{ from, to string }
	for _, tc := range []struct {
		name    string
		allowed []int64
		want    []titles
	}{
		{"unrestricted", nil, []titles{{"Closed peer", "Selected issue"}, {"Selected issue", "Hidden peer"}}},
		{"allowlist", []int64{selected.ID, closed.ID}, []titles{{"Closed peer", "Selected issue"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
				View: "all-open", Statuses: []string{"open"},
				SelectedIssueUID: selected.UID, AllowedIssueIDs: tc.allowed,
			})
			require.NoError(t, err)
			require.NotContains(t, uiIssueUIDs(snapshot.Issues), closed.UID)
			got := make([]titles, 0, len(snapshot.SelectedLinks))
			for _, link := range snapshot.SelectedLinks {
				got = append(got, titles{link.FromTitle, link.ToTitle})
			}
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

// RunUISnapshotDescendantsContract verifies that IncludeDescendants adds every
// readable descendant of the returned collection issues, at any depth and in
// any project, whatever the collection's filters, with the parent link of each.
func RunUISnapshotDescendantsContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	primary, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	spoke, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	archived, err := store.CreateProject(ctx, "archived-project")
	require.NoError(t, err)

	epic := createCursorIssue(ctx, t, store, primary.ID, "Epic")
	subEpic := createCursorIssue(ctx, t, store, primary.ID, "Sub epic")
	openChild, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: primary.ID, Title: "Open child", Author: "user-a",
		Metadata: map[string]jsontext.Value{
			// Both cross midnight into the previous day in Los Angeles.
			"scheduled_on": jsontext.Value(`"2026-08-01T00:30:00Z"`),
			"deadline_on":  jsontext.Value(`"2026-08-01T03:00"`),
		},
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: openChild.ID, Author: "user-a", Body: "A comment on the child",
	})
	require.NoError(t, err)
	closedChild := createCursorIssue(ctx, t, store, spoke.ID, "Closed spoke child")
	grandchild := createCursorIssue(ctx, t, store, primary.ID, "Grandchild under closed child")
	subChild := createCursorIssue(ctx, t, store, primary.ID, "Sub epic child")
	_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
		IssueID: subChild.ID,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: primary.ID, Actor: "user-a", Rule: "FREQ=DAILY;COUNT=2",
			DTStart: "2026-08-01", Timezone: "America/Los_Angeles",
			Template: db.RecurrenceTemplate{Title: subChild.Title},
		},
	})
	require.NoError(t, err)
	// A legacy local schedule without its own zone is read in the
	// recurrence's zone, not the daemon's UTC.
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: subChild.ID, Actor: "user-a",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-08-01T03:00"`),
			"timezone":     jsontext.Value(`null`),
		},
	})
	require.NoError(t, err)
	deletedChild := createCursorIssue(ctx, t, store, primary.ID, "Deleted child")
	underDeleted := createCursorIssue(ctx, t, store, primary.ID, "Under deleted child")
	archivedChild := createCursorIssue(ctx, t, store, archived.ID, "Archived child")
	underArchived := createCursorIssue(ctx, t, store, primary.ID, "Under archived child")
	unrelated := createCursorIssue(ctx, t, store, primary.ID, "Unrelated")
	for _, link := range []struct {
		from, to db.Issue
		kind     string
	}{
		{subEpic, epic, "parent"}, {openChild, epic, "parent"}, {closedChild, epic, "parent"},
		{subChild, subEpic, "parent"},
		{deletedChild, epic, "parent"}, {underDeleted, deletedChild, "parent"},
		{archivedChild, epic, "parent"}, {underArchived, archivedChild, "parent"},
		{unrelated, epic, "blocks"},
	} {
		createCursorLink(ctx, t, store, link.from, link.to, link.kind)
	}
	_, _, changed, err := store.CloseIssue(ctx, closedChild.ID, "done", "user-a", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
	// An issue with open children refuses to close, so the open grandchild
	// joins after the close.
	createCursorLink(ctx, t, store, grandchild, closedChild, "parent")
	// A link between two descendants that is not their parent link.
	createCursorLink(ctx, t, store, grandchild, openChild, "blocks")
	_, _, changed, err = store.SoftDeleteIssue(ctx, deletedChild.ID, "user-a", "")
	require.NoError(t, err)
	require.True(t, changed)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archived.ID, Actor: "user-a", Force: true})
	require.NoError(t, err)
	addCursorLabel(ctx, t, store, epic, "epic")
	addCursorLabel(ctx, t, store, subEpic, "epic")

	epics := db.UISnapshotQuery{
		View: "all-open", Labels: []string{"epic"}, IncludeDescendants: true,
		TimeZone: "America/Los_Angeles", DefaultTimezone: "UTC",
	}
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		query db.UISnapshotQuery
		want  []string
		links [][2]string
	}{
		{"every depth and project", ctx, epics,
			[]string{openChild.UID, closedChild.UID, grandchild.UID, subChild.UID},
			[][2]string{
				{openChild.UID, epic.UID}, {closedChild.UID, epic.UID},
				{grandchild.UID, closedChild.UID}, {subChild.UID, subEpic.UID},
			}},
		{"authorized projects", db.WithAuthorizedProjects(ctx, []string{primary.UID}), epics,
			[]string{openChild.UID, subChild.UID},
			[][2]string{{openChild.UID, epic.UID}, {subChild.UID, subEpic.UID}}},
		{"allowlist", ctx, func() db.UISnapshotQuery {
			query := epics
			query.AllowedIssueIDs = []int64{epic.ID, subEpic.ID, closedChild.ID, grandchild.ID}
			return query
		}(), []string{closedChild.UID, grandchild.UID},
			[][2]string{{closedChild.UID, epic.UID}, {grandchild.UID, closedChild.UID}}},
		{"returned rows only", ctx, func() db.UISnapshotQuery {
			query := epics
			query.Text = "sub epic"
			return query
		}(), []string{subChild.UID}, [][2]string{{subChild.UID, subEpic.UID}}},
		// The sub epic was labelled last, so it is the newest row and the
		// only one a limit of 1 returns.
		{"limited collection", ctx, func() db.UISnapshotQuery {
			query := epics
			query.Limit = 1
			return query
		}(), []string{subChild.UID}, [][2]string{{subChild.UID, subEpic.UID}}},
		{"not requested", ctx, db.UISnapshotQuery{View: "all-open", Labels: []string{"epic"}}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, readErr := uiStore.ReadUISnapshot(tc.ctx, tc.query)
			require.NoError(t, readErr)
			require.Contains(t, uiIssueUIDs(snap.Issues), subEpic.UID)
			require.ElementsMatch(t, tc.want, uiIssueUIDs(snap.DescendantIssues))
			links := make([][2]string, 0, len(snap.DescendantLinks))
			for _, link := range snap.DescendantLinks {
				require.Equal(t, "parent", link.Type)
				links = append(links, [2]string{link.FromIssueUID, link.ToIssueUID})
			}
			require.ElementsMatch(t, tc.links, links)
			for _, issue := range snap.DescendantIssues {
				switch issue.UID {
				case closedChild.UID:
					require.Equal(t, "spoke-project#"+closedChild.ShortID, issue.QualifiedID)
				case openChild.UID:
					// Descendant rows carry the dates and comment count collection rows do.
					require.Equal(t, "2026-07-31", issue.ScheduledOnDate)
					require.Equal(t, "2026-07-31", issue.DeadlineOnDate)
					require.Equal(t, int64(1), issue.CommentCount)
				case subChild.UID:
					require.Equal(t, "2026-08-01", issue.ScheduledOnDate)
				}
			}
		})
	}
}

// uiParentLinkCounts counts a parent's children from snapshot links the way a
// client would: open children have an open from-status.
func uiParentLinkCounts(links []db.UILink, parentUID string) db.ChildCounts {
	var counts db.ChildCounts
	for _, link := range links {
		if link.Type != "parent" || link.ToIssueUID != parentUID {
			continue
		}
		counts.Total++
		if link.FromStatus == "open" {
			counts.Open++
		}
	}
	return counts
}

// RunUISnapshotReadyAssignmentExpiryContract verifies that a timed assignment
// already expired at the snapshot's ReadyAt no longer counts as ownership: the
// issue is excluded from owner-filtered ready results and is returned with its
// ownership cleared in unfiltered ready results, while an assignment still
// active at ReadyAt keeps matching its owner.
func RunUISnapshotReadyAssignmentExpiryContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	readyAt := time.Date(2035, 1, 2, 12, 0, 0, 0, time.UTC)
	owner := "worker"
	claim := func(title string, ttl time.Duration) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: title, Author: "user-a",
		})
		require.NoError(t, err)
		claimed, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{
			IssueID: issue.ID, Actor: owner, TTL: ttl, Now: readyAt.Add(-time.Hour),
		})
		require.NoError(t, err)
		return claimed.Issue
	}
	expired := claim("Expired claim issue", time.Hour-time.Second)
	active := claim("Active claim issue", 2*time.Hour)

	filtered, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"}, Owner: owner,
		ReadyAt: readyAt.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{active.UID}, uiIssueUIDs(filtered.Issues),
		"an assignment expired at ReadyAt must not match an owner filter")

	unfiltered, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", Statuses: []string{"ready"},
		ReadyAt: readyAt.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	byUID := make(map[string]db.UIIssue, len(unfiltered.Issues))
	for _, issue := range unfiltered.Issues {
		byUID[issue.UID] = issue
	}
	require.Contains(t, byUID, expired.UID)
	require.Contains(t, byUID, active.UID)
	require.Nil(t, byUID[expired.UID].Owner,
		"an assignment expired at ReadyAt must be returned unassigned")
	require.Nil(t, byUID[expired.UID].AssignmentExpiresOn)
	require.NotNil(t, byUID[active.UID].Owner)
	require.Equal(t, owner, *byUID[active.UID].Owner)
	require.NotNil(t, byUID[active.UID].AssignmentExpiresOn)
}

//go:embed testdata/ui_view_parity.json
var uiViewParityFixture []byte

// RunUISnapshotViewScopeContract verifies that database-side view predicates
// run before the collection limit and that detail recurrences stay scoped to
// the selected issue's project.
func RunUISnapshotViewScopeContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	t.Run("delegated filters valid teammates before limit", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		matching, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Delegated issue", Author: "coordinator",
			Metadata: map[string]jsontext.Value{"teammate": jsontext.Value(`"reviewer-7"`)},
		})
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Invalid teammate issue", Author: "coordinator",
			Metadata: map[string]jsontext.Value{"teammate": jsontext.Value(`"reviewer/7"`)},
		})
		require.NoError(t, err)
		createCursorIssue(ctx, t, store, project.ID, "Newer unassigned issue")
		closed, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Closed delegated issue", Author: "coordinator",
			Metadata: map[string]jsontext.Value{"teammate": jsontext.Value(`"reviewer-7"`)},
		})
		require.NoError(t, err)
		_, _, changed, err := store.CloseIssue(
			ctx, closed.ID, "done", "coordinator", "Completed delegated work", nil,
		)
		require.NoError(t, err)
		require.True(t, changed)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "delegated", Limit: 1,
		})
		require.NoError(t, err)
		require.Equal(t, []string{matching.UID}, uiIssueUIDs(snapshot.Issues))
	})

	t.Run("browser view parity", func(t *testing.T) {
		var fixture struct {
			Rows []struct {
				Title           string                    `json:"title"`
				Metadata        map[string]jsontext.Value `json:"metadata"`
				ScheduledOnDate string                    `json:"scheduled_on_date"`
				DeadlineOnDate  string                    `json:"deadline_on_date"`
				Closed          bool                      `json:"closed"`
			} `json:"rows"`
			Cases []struct {
				View   string   `json:"view"`
				Date   string   `json:"date"`
				Open   []string `json:"open"`
				All    []string `json:"all"`
				Closed []string `json:"closed"`
			} `json:"cases"`
		}
		require.NoError(t, json.Unmarshal(uiViewParityFixture, &fixture))
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		for _, row := range fixture.Rows {
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: row.Title, Author: "user-a", Metadata: row.Metadata,
			})
			require.NoError(t, err)
			if row.Closed {
				_, _, changed, err := store.CloseIssue(ctx, issue.ID, "done", "user-a", "Completed", nil)
				require.NoError(t, err)
				require.True(t, changed)
			}
		}
		for _, tc := range fixture.Cases {
			for status, want := range map[string][]string{"": tc.Open, "all": tc.All, "closed": tc.Closed} {
				query := db.UISnapshotQuery{View: tc.View, LocalDate: tc.Date, TimeZone: "America/Los_Angeles"}
				if status != "" {
					query.Statuses = []string{status}
				}
				snapshot, err := uiStore.ReadUISnapshot(ctx, query)
				require.NoError(t, err)
				titles := []string{}
				for _, row := range snapshot.Issues {
					titles = append(titles, row.Title)
				}
				require.ElementsMatch(t, want, titles, "%s %s %s", tc.View, tc.Date, status)
			}
		}
		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", TimeZone: "America/Los_Angeles"})
		require.NoError(t, err)
		byTitle := make(map[string]db.UIIssue, len(snapshot.Issues))
		for _, issue := range snapshot.Issues {
			byTitle[issue.Title] = issue
		}
		for _, row := range fixture.Rows {
			if row.Closed {
				continue
			}
			issue, found := byTitle[row.Title]
			require.True(t, found, row.Title)
			require.Equal(t, row.ScheduledOnDate, issue.ScheduledOnDate)
			require.Equal(t, row.DeadlineOnDate, issue.DeadlineOnDate)
		}
	})

	t.Run("text matches every word in any order", func(t *testing.T) {
		checkSearchWords(t, open(t))
	})

	t.Run("meaning matches pass the text filter only", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		word := createCursorIssue(ctx, t, store, project.ID, "Brute force notes")
		meaning := createCursorIssue(ctx, t, store, project.ID, "Rate limit login attempts")
		closedMeaning := createCursorIssue(ctx, t, store, project.ID, "Lock the account")
		createCursorIssue(ctx, t, store, project.ID, "Buy a domain")
		_, _, _, err := store.CloseIssue(ctx, closedMeaning.ID, "done", "coordinator", "Completed", nil)
		require.NoError(t, err)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", Text: "brute force",
			TextMatchIDs: []int64{meaning.ID, closedMeaning.ID},
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{word.UID, meaning.UID}, uiIssueUIDs(snapshot.Issues))
	})

	for _, test := range []struct {
		name     string
		view     string
		metadata map[string]jsontext.Value
	}{
		{name: "today", view: "today", metadata: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-08-01"`),
		}},
		{name: "upcoming", view: "upcoming", metadata: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-08-02"`),
		}},
		{name: "deadlines", view: "deadlines", metadata: map[string]jsontext.Value{
			"deadline_on": jsontext.Value(`"2026-08-03"`),
		}},
	} {
		t.Run(test.name+" filters before limit", func(t *testing.T) {
			store := open(t)
			uiStore := store.(db.UIStore)
			ctx := t.Context()
			project := createCursorProject(ctx, t, store)
			matching, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID, Title: "Matching issue", Author: "user-a", Metadata: test.metadata,
			})
			require.NoError(t, err)
			irrelevant := createCursorIssue(ctx, t, store, project.ID, "Newer irrelevant issue")
			addCursorLabel(ctx, t, store, matching, "ready")
			addCursorLabel(ctx, t, store, irrelevant, "ready")

			snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
				View: test.view, LocalDate: "2026-08-01", TimeZone: "UTC", Limit: 1,
				Labels: []string{"ready"},
			})
			require.NoError(t, err)
			require.Equal(t, []string{matching.UID}, uiIssueUIDs(snapshot.Issues))
		})
	}

	t.Run("timed schedules use the browser calendar before limit", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		previousDay, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Previous browser day", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2026-08-01T00:30:00Z"`),
			},
		})
		require.NoError(t, err)
		nextDay, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Next browser day", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2026-08-01T07:30:00Z"`),
			},
		})
		require.NoError(t, err)

		today, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "today", LocalDate: "2026-07-31", TimeZone: "America/Los_Angeles", Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, today.Issues, 1)
		require.Equal(t, previousDay.UID, today.Issues[0].UID)
		require.Equal(t, "2026-07-31", today.Issues[0].ScheduledOnDate)

		openList, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", TimeZone: "America/Los_Angeles",
		})
		require.NoError(t, err)
		dates := make(map[string]string)
		for _, row := range openList.Issues {
			dates[row.UID] = row.ScheduledOnDate
		}
		require.Equal(t, today.Issues[0].ScheduledOnDate, dates[previousDay.UID])
		require.Equal(t, "2026-08-01", dates[nextDay.UID])

		upcoming, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "upcoming", LocalDate: "2026-07-31", TimeZone: "America/Los_Angeles", Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, upcoming.Issues, 1)
		require.Equal(t, nextDay.UID, upcoming.Issues[0].UID)
		require.Equal(t, "2026-08-01", upcoming.Issues[0].ScheduledOnDate)
	})

	t.Run("timed deadlines use the browser calendar before limit", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		previousDay, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Previous browser deadline", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"deadline_on": jsontext.Value(`"2026-08-01T00:30:00Z"`),
			},
		})
		require.NoError(t, err)
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Next browser deadline", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"deadline_on": jsontext.Value(`"2026-08-01T07:30:00Z"`),
			},
		})
		require.NoError(t, err)

		today, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "today", LocalDate: "2026-07-31", TimeZone: "America/Los_Angeles", Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, today.Issues, 1)
		require.Equal(t, previousDay.UID, today.Issues[0].UID)
		require.Equal(t, "2026-07-31", today.Issues[0].DeadlineOnDate)
	})

	t.Run("deadline projection does not inherit a recurrence timezone", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Recurrence deadline", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"deadline_on": jsontext.Value(`"2026-08-01T23:30"`),
			},
		})
		require.NoError(t, err)
		_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
			IssueID: issue.ID,
			Recurrence: db.CreateRecurrenceIn{
				ProjectID: project.ID, Actor: "user-a", Rule: "FREQ=DAILY;COUNT=2",
				DTStart: "2026-08-01", Timezone: "America/Los_Angeles",
				Template: db.RecurrenceTemplate{Title: issue.Title},
			},
		})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "user-a",
			Patch: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`null`),
				"timezone":     jsontext.Value(`null`),
			},
		})
		require.NoError(t, err)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, View: "deadlines", LocalDate: "2026-08-01",
			TimeZone: "UTC", DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.Len(t, snapshot.Issues, 1)
		require.Equal(t, "2026-08-01", snapshot.Issues[0].DeadlineOnDate)

		today, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, View: "today", LocalDate: "2026-08-01",
			TimeZone: "UTC", DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.Len(t, today.Issues, 1,
			"Today must evaluate the deadline with the daemon timezone, not the recurrence timezone")
		require.Equal(t, issue.UID, today.Issues[0].UID)
	})

	t.Run("non-calendar views project start and deadline dates", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "All-open deadline", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2026-09-01T02:00:00Z"`),
				"deadline_on":  jsontext.Value(`"2026-09-01T00:30:00Z"`),
			},
		})
		require.NoError(t, err)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, View: "all-open", TimeZone: "America/Los_Angeles",
			DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.Len(t, snapshot.Issues, 1)
		require.Equal(t, issue.UID, snapshot.Issues[0].UID)
		require.Equal(t, "2026-08-31", snapshot.Issues[0].ScheduledOnDate)
		require.Equal(t, "2026-08-31", snapshot.Issues[0].DeadlineOnDate)
	})

	t.Run("selected issue projects bare timed schedule", func(t *testing.T) {
		store := open(t)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Bare schedule", Author: "user-a",
			Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-11-12T23:30"`)},
		})
		require.NoError(t, err)
		snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, View: "all-open", SelectedIssueUID: issue.UID,
			TimeZone: "Asia/Tokyo", DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.NotNil(t, snapshot.SelectedIssue)
		require.Equal(t, "2026-11-13", snapshot.SelectedIssue.ScheduledOnDate)
		require.Equal(t, "2026-11-13", snapshot.Issues[0].ScheduledOnDate)
	})

	t.Run("selected issue reads a bare schedule in the recurrence timezone", func(t *testing.T) {
		store := open(t)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Recurrence schedule", Author: "user-a",
			Metadata: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2026-08-01T23:30"`),
				"deadline_on":  jsontext.Value(`"2026-08-01T23:30"`),
			},
		})
		require.NoError(t, err)
		_, err = store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
			IssueID: issue.ID,
			Recurrence: db.CreateRecurrenceIn{
				ProjectID: project.ID, Actor: "user-a", Rule: "FREQ=DAILY;COUNT=2",
				DTStart: "2026-08-01", Timezone: "America/Los_Angeles",
				Template: db.RecurrenceTemplate{Title: issue.Title},
			},
		})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "user-a",
			Patch: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2026-08-01T23:30"`),
				"timezone":     jsontext.Value(`null`),
			},
		})
		require.NoError(t, err)

		snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, View: "all-open", SelectedIssueUID: issue.UID,
			TimeZone: "UTC", DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.NotNil(t, snapshot.SelectedIssue)
		require.Len(t, snapshot.Issues, 1)
		require.Equal(t, "2026-08-02", snapshot.Issues[0].ScheduledOnDate)
		require.Equal(t, "2026-08-02", snapshot.SelectedIssue.ScheduledOnDate)
		require.Equal(t, "2026-08-01", snapshot.SelectedIssue.DeadlineOnDate)
	})

	t.Run("selected issues project timed planning dates", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			metadata  map[string]jsontext.Value
			scheduled bool
			timezone  string
		}{
			{name: "named zone schedule", scheduled: true, timezone: "America/New_York", metadata: map[string]jsontext.Value{
				"scheduled_on": jsontext.Value(`"2027-05-12T08:30[Asia/Tokyo]"`),
			}},
			{name: "UTC instant", metadata: map[string]jsontext.Value{
				"deadline_on": jsontext.Value(`"2026-09-01T00:30:00Z"`),
			}},
			{name: "local time", metadata: map[string]jsontext.Value{
				"deadline_on": jsontext.Value(`"2026-09-01T09:00"`),
				"timezone":    jsontext.Value(`"Asia/Tokyo"`),
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				if test.timezone == "" {
					test.timezone = "America/Los_Angeles"
				}
				store := open(t)
				uiStore := store.(db.UIStore)
				ctx := t.Context()
				project := createCursorProject(ctx, t, store)
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: "Selected deadline", Author: "user-a",
					Metadata: test.metadata,
				})
				require.NoError(t, err)

				snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
					ProjectUID: project.UID, View: "all-open", SelectedIssueUID: issue.UID,
					TimeZone: test.timezone, DefaultTimezone: "UTC",
				})
				require.NoError(t, err)
				require.NotNil(t, snapshot.SelectedIssue)
				require.Len(t, snapshot.Issues, 1)
				if test.scheduled {
					require.Equal(t, "2027-05-11", snapshot.SelectedIssue.ScheduledOnDate)
					require.Equal(t, snapshot.Issues[0].ScheduledOnDate, snapshot.SelectedIssue.ScheduledOnDate)
				} else {
					require.Equal(t, "2026-08-31", snapshot.SelectedIssue.DeadlineOnDate)
					require.Equal(t, snapshot.Issues[0].DeadlineOnDate, snapshot.SelectedIssue.DeadlineOnDate)
				}
			})
		}
	})

	t.Run("ready uses linked recurrence timezone for legacy issues", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		project := createCursorProject(ctx, t, store)
		issue := createCursorIssue(ctx, t, store, project.ID, "Legacy recurrence issue")
		_, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
			IssueID: issue.ID,
			Recurrence: db.CreateRecurrenceIn{
				ProjectID: project.ID, Actor: "user-a", Rule: "FREQ=DAILY;COUNT=2",
				DTStart: "2026-08-01", Timezone: "America/Los_Angeles",
				Template: db.RecurrenceTemplate{Title: issue.Title},
			},
		})
		require.NoError(t, err)
		_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "user-a",
			Patch: map[string]jsontext.Value{"timezone": jsontext.Value(`null`)},
		})
		require.NoError(t, err)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			ProjectUID: project.UID, Status: "ready",
			ReadyAt: "2026-08-01T00:30:00Z", DefaultTimezone: "UTC",
		})
		require.NoError(t, err)
		require.Empty(t, snapshot.Issues,
			"Los Angeles is still on the previous date when the UTC fallback date opens")
	})

	t.Run("inbox filters before limit", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		inbox := createCursorProject(ctx, t, store)
		_, err := store.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
			ProjectID: inbox.ID, Actor: "user-a",
			Patch: map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
		})
		require.NoError(t, err)
		matching := createCursorIssue(ctx, t, store, inbox.ID, "Inbox issue")
		other, err := store.CreateProject(ctx, "example-workspace")
		require.NoError(t, err)
		irrelevant := createCursorIssue(ctx, t, store, other.ID, "Newer irrelevant issue")
		addCursorLabel(ctx, t, store, matching, "ready")
		addCursorLabel(ctx, t, store, irrelevant, "ready")

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "inbox", Labels: []string{"ready"}, Limit: 1,
		})
		require.NoError(t, err)
		require.Equal(t, []string{matching.UID}, uiIssueUIDs(snapshot.Issues))
	})

	t.Run("selected recurrences use selected project", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		selectedProject := createCursorProject(ctx, t, store)
		selectedIssue := createCursorIssue(ctx, t, store, selectedProject.ID, "Selected issue")
		otherProject, err := store.CreateProject(ctx, "example-workspace")
		require.NoError(t, err)
		selectedRecurrence, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
			ProjectID: selectedProject.ID, Actor: "user-a", Rule: "FREQ=WEEKLY",
			DTStart: "2026-08-01", Timezone: "UTC",
			Template: db.RecurrenceTemplate{Title: "Selected recurrence", Metadata: jsontext.Value(`{}`)},
		})
		require.NoError(t, err)
		_, _, err = store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
			ProjectID: otherProject.ID, Actor: "user-a", Rule: "FREQ=DAILY",
			DTStart: "2026-08-01", Timezone: "UTC",
			Template: db.RecurrenceTemplate{Title: "Other recurrence", Metadata: jsontext.Value(`{}`)},
		})
		require.NoError(t, err)

		snapshot, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", SelectedIssueUID: selectedIssue.UID,
		})
		require.NoError(t, err)
		require.Len(t, snapshot.Recurrences, 1)
		require.Equal(t, selectedRecurrence.ID, snapshot.Recurrences[0].ID)
	})

	t.Run("archived project relationships are excluded", func(t *testing.T) {
		store := open(t)
		uiStore := store.(db.UIStore)
		ctx := t.Context()
		activeProject := createCursorProject(ctx, t, store)
		archivedProject, err := store.CreateProject(ctx, "example-workspace")
		require.NoError(t, err)
		activeIssue := createCursorIssue(ctx, t, store, activeProject.ID, "Active issue")
		archivedPeer := createCursorIssue(ctx, t, store, archivedProject.ID, "Archived peer")
		createCursorLink(ctx, t, store, activeIssue, archivedPeer, "parent")
		_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
			ProjectID: archivedProject.ID, Actor: "user-a", Force: true,
		})
		require.NoError(t, err)

		filtered, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", Relationships: []string{"parent"},
		})
		require.NoError(t, err)
		require.Empty(t, filtered.Issues)

		selected, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", SelectedIssueUID: activeIssue.UID,
		})
		require.NoError(t, err)
		require.Empty(t, selected.SelectedLinks)
	})
}

func createSearchIssueWithComment(t *testing.T, store db.Storage, projectID int64) db.Issue {
	t.Helper()
	ctx := t.Context()
	safari, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectID, Title: "Safari login callback fails", Author: "user-a", Body: "Échec de connexion",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: safari.ID, Author: "user-a", Body: `Причина: stale nonce cookie in cache\login_100%`,
	})
	require.NoError(t, err)
	return safari
}

func checkSearchWords(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	milk := createCursorIssue(ctx, t, store, project.ID, "Buy oat milk")
	createCursorIssue(ctx, t, store, project.ID, "Buy oat flour")
	createCursorIssue(ctx, t, store, project.ID, "Warm milk")
	safari := createSearchIssueWithComment(t, store, project.ID)
	login := createCursorIssue(ctx, t, store, project.ID, "Ошибка входа в систему")
	city := createCursorIssue(ctx, t, store, project.ID, "İstanbul")
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"buy milk", []string{milk.UID}},
		{"milk oat", []string{milk.UID}},
		{"safari nonce", []string{safari.UID}},
		{"причина", []string{safari.UID}},
		{`échec cache\login_100%`, []string{safari.UID}},
		{"échec milk", nil},
		{"Ошибка", []string{login.UID}},
		{"ошибка", []string{login.UID}},
		{"İstanbul", []string{city.UID}},
		{strings.Repeat("x", 50000), nil},
		{"buy oat_milk", nil},
		{"buy oat%milk", nil},
		{strings.Repeat("buy ", 65535) + "milk", []string{milk.UID}},
	} {
		snapshot, err := store.(db.UIStore).ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open", Text: tc.query})
		require.NoError(t, err)
		assert.ElementsMatch(t, tc.want, uiIssueUIDs(snapshot.Issues))
	}
}

func createCursorLink(
	ctx context.Context,
	t *testing.T,
	store db.Storage,
	from db.Issue,
	to db.Issue,
	relation string,
) {
	t.Helper()
	_, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: from.ID, ToIssueID: to.ID, Type: relation, Author: "user-a",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "user-a",
	})
	require.NoError(t, err)
}

func addCursorLabel(
	ctx context.Context,
	t *testing.T,
	store db.Storage,
	issue db.Issue,
	label string,
) {
	t.Helper()
	_, _, err := store.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: label, Actor: "user-a",
	})
	require.NoError(t, err)
}

func uiIssueUIDs(issues []db.UIIssue) []string {
	uids := make([]string, len(issues))
	for index := range issues {
		uids[index] = issues[index].UID
	}
	return uids
}

func cursorProjectCreate(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	_, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
}

func cursorProjectRename(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	_, err := store.RenameProject(ctx, project.ID, "example-workspace")
	require.NoError(t, err)
}

func cursorProjectHardDelete(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	_, err := store.HardDeleteProject(ctx, project.ID)
	require.NoError(t, err)
}

func cursorIssue(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	createCursorIssue(ctx, t, store, project.ID, "Example issue")
}

func cursorMetadata(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	out, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "user-a",
		Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-08-01"`)},
	})
	require.NoError(t, err)
	require.True(t, out.Changed)
}

func cursorOwner(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	owner := "user-a"
	_, _, changed, err := store.UpdateOwner(ctx, issue.ID, &owner, "user-a")
	require.NoError(t, err)
	require.True(t, changed)
}

func cursorLabel(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, err := store.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "ready", Actor: "user-a",
	})
	require.NoError(t, err)
}

func cursorComment(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID, Author: "user-a", Body: "Neutral comment",
	})
	require.NoError(t, err)
}

func cursorLink(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	from := createCursorIssue(ctx, t, store, project.ID, "First issue")
	to := createCursorIssue(ctx, t, store, project.ID, "Second issue")
	_, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: from.ID, ToIssueID: to.ID, Type: "related", Author: "user-a",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "user-a",
	})
	require.NoError(t, err)
}

func cursorChecklist(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	out, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "user-a",
		Patch: map[string]jsontext.Value{
			"checklist": jsontext.Value(`[{"id":"01K1KATA000000000000000001","text":"Review","done":false}]`),
		},
	})
	require.NoError(t, err)
	require.True(t, out.Changed)
}

func cursorClose(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, changed, err := store.CloseIssue(ctx, issue.ID, "done", "user-a", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)
}

func cursorReopen(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "user-a", "Completed", nil)
	require.NoError(t, err)
	_, _, changed, err := store.ReopenIssue(ctx, issue.ID, "user-a")
	require.NoError(t, err)
	require.True(t, changed)
}

func cursorDelete(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, changed, err := store.SoftDeleteIssue(ctx, issue.ID, "user-a", "")
	require.NoError(t, err)
	require.True(t, changed)
}

func cursorRestore(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	issue := createCursorFixtureIssue(ctx, t, store)
	_, _, _, err := store.SoftDeleteIssue(ctx, issue.ID, "user-a", "")
	require.NoError(t, err)
	_, _, changed, err := store.RestoreIssue(ctx, issue.ID, "user-a")
	require.NoError(t, err)
	require.True(t, changed)
}

func cursorRecurrence(ctx context.Context, t *testing.T, store db.Storage) {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	_, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: project.ID, Actor: "user-a", Rule: "FREQ=WEEKLY",
		DTStart: "2026-08-01", Timezone: "UTC",
		Template: db.RecurrenceTemplate{Title: "Weekly review", Metadata: jsontext.Value(`{}`)},
	})
	require.NoError(t, err)
}

func createCursorFixtureIssue(ctx context.Context, t *testing.T, store db.Storage) db.Issue {
	t.Helper()
	project := createCursorProject(ctx, t, store)
	return createCursorIssue(ctx, t, store, project.ID, "Example issue")
}

func createCursorProject(ctx context.Context, t *testing.T, store db.Storage) db.Project {
	t.Helper()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	return project
}

func createCursorIssue(ctx context.Context, t *testing.T, store db.Storage, projectID int64, title string) db.Issue {
	t.Helper()
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projectID, Title: title, Author: "user-a",
	})
	require.NoError(t, err)
	return issue
}

func requireCursorUnchanged(ctx context.Context, t *testing.T, store db.UIStore, want int64) {
	t.Helper()
	got, err := store.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, want, got, "no-op or rejected write must not advance cursor")
}

// RunUISnapshotClosedPageContract checks that ClosedLimit returns every
// matching open issue, only the most recently closed page of matching closed
// issues, and the total number of matching closed issues.
func RunUISnapshotClosedPageContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	openA := createCursorIssue(ctx, t, store, project.ID, "Open A")
	openB := createCursorIssue(ctx, t, store, project.ID, "Open B")
	closedFirst := createCursorIssue(ctx, t, store, project.ID, "Closed first")
	closedLast := createCursorIssue(ctx, t, store, project.ID, "Closed last")
	closedMiddle := createCursorIssue(ctx, t, store, project.ID, "Closed middle")
	// Names give creation order: first, last, middle.
	otherClosed := createCursorIssue(ctx, t, store, other.ID, "Other project closed")
	// The newest close (closedFirst) is unlabelled, so a page of one that
	// ignored the label filter would return it instead of closedLast.
	addCursorLabel(ctx, t, store, closedLast, "keep")
	addCursorLabel(ctx, t, store, closedMiddle, "keep")
	addCursorLabel(ctx, t, store, openA, "keep")
	// Close out of creation order so closed_at order differs from id order.
	// The two most recent closes (closedLast, closedFirst) are not the two
	// highest IDs (closedMiddle, closedLast), so ordering by ID would fail.
	for _, issue := range []db.Issue{closedMiddle, closedLast, closedFirst, otherClosed} {
		closed, _, changed, closeErr := store.CloseIssue(ctx, issue.ID, "done", "user-a", "Completed", nil)
		require.NoError(t, closeErr)
		require.True(t, changed)
		require.NotNil(t, closed.ClosedAt)
		waitPastMillisecond(*closed.ClosedAt)
	}

	t.Run("logbook counts allowed closes", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "logbook", ProjectUID: project.UID, ClosedLimit: 1,
			AllowedIssueIDs: []int64{openA.ID, closedFirst.ID, closedMiddle.ID, otherClosed.ID},
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{closedFirst.UID}, uiIssueUIDs(data.Issues))
		require.NotNil(t, data.ClosedTotal)
		require.Equal(t, 2, *data.ClosedTotal)
	})

	t.Run("pages closed issues newest first and counts them all", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"}, ClosedLimit: 2,
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{openA.UID, openB.UID, closedFirst.UID, closedLast.UID},
			uiIssueUIDs(data.Issues))
		require.NotNil(t, data.ClosedTotal)
		require.Equal(t, 3, *data.ClosedTotal)
	})

	t.Run("applies collection filters to the page and the count", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"},
			Labels: []string{"keep"}, Label: "keep", ClosedLimit: 1,
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{openA.UID, closedLast.UID}, uiIssueUIDs(data.Issues))
		require.NotNil(t, data.ClosedTotal)
		require.Equal(t, 2, *data.ClosedTotal)
	})

	t.Run("pages closed issues after the ready filter too", func(t *testing.T) {
		// Ready is filtered in Go after the query; paging must still apply.
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"ready", "closed"}, ClosedLimit: 1,
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{openA.UID, openB.UID, closedFirst.UID}, uiIssueUIDs(data.Issues))
		require.NotNil(t, data.ClosedTotal)
		require.Equal(t, 3, *data.ClosedTotal)
	})

	t.Run("pages closed issues after the ready filter under an open limit", func(t *testing.T) {
		// The open limit must not cut the scan before closed issues are paged.
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"ready", "closed"},
			Limit: 1, ClosedLimit: 1,
		})
		require.NoError(t, err)
		var open, closed []string
		for _, issue := range data.Issues {
			if issue.Status == "closed" {
				closed = append(closed, issue.UID)
			} else {
				open = append(open, issue.UID)
			}
		}
		require.Len(t, open, 1)
		require.Equal(t, []string{closedFirst.UID}, closed)
		require.NotNil(t, data.ClosedTotal)
		require.Equal(t, 3, *data.ClosedTotal)
	})

	t.Run("counts across projects when no project is selected", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", Statuses: []string{"all"}, ClosedLimit: 1,
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{openA.UID, openB.UID, otherClosed.UID}, uiIssueUIDs(data.Issues))
		require.Equal(t, 4, *data.ClosedTotal)
	})

	t.Run("without a closed limit returns every closed issue and no total", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"},
		})
		require.NoError(t, err)
		require.Len(t, data.Issues, 5)
		require.Nil(t, data.ClosedTotal)
	})

	t.Run("reports zero closed when the status filter excludes closed issues", func(t *testing.T) {
		data, err := uiStore.ReadUISnapshot(ctx, db.UISnapshotQuery{
			View: "all-open", ProjectUID: project.UID, ClosedLimit: 5,
		})
		require.NoError(t, err)
		require.ElementsMatch(t, []string{openA.UID, openB.UID}, uiIssueUIDs(data.Issues))
		require.Equal(t, 0, *data.ClosedTotal)
	})
}

// RunUISnapshotCommentCountContract checks that collection issues carry the
// number of comments on each issue.
func RunUISnapshotCommentCountContract(t *testing.T, open func(*testing.T) db.Storage) {
	t.Helper()
	store := open(t)
	uiStore, ok := store.(db.UIStore)
	require.True(t, ok, "storage backend must implement db.UIStore")
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	busy := createCursorIssue(ctx, t, store, project.ID, "Busy issue")
	quiet := createCursorIssue(ctx, t, store, project.ID, "Quiet issue")
	closed := createCursorIssue(ctx, t, store, project.ID, "Closed issue")
	for _, comment := range []struct {
		issue db.Issue
		body  string
	}{
		{busy, "First comment"}, {busy, "Second comment"}, {busy, "Third comment"},
		{closed, "Closing note"},
	} {
		_, _, err := store.CreateComment(ctx, db.CreateCommentParams{
			IssueID: comment.issue.ID, Author: "user-a", Body: comment.body,
		})
		require.NoError(t, err)
	}
	_, _, changed, err := store.CloseIssue(ctx, closed.ID, "done", "user-a", "Completed", nil)
	require.NoError(t, err)
	require.True(t, changed)

	counts := func(query db.UISnapshotQuery) map[string]int64 {
		t.Helper()
		data, err := uiStore.ReadUISnapshot(ctx, query)
		require.NoError(t, err)
		result := map[string]int64{}
		for _, issue := range data.Issues {
			result[issue.UID] = issue.CommentCount
		}
		return result
	}

	require.Equal(t, map[string]int64{busy.UID: 3, quiet.UID: 0, closed.UID: 1}, counts(db.UISnapshotQuery{
		View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"},
	}))
	// The paged closed read carries counts too.
	require.Equal(t, map[string]int64{busy.UID: 3, quiet.UID: 0, closed.UID: 1}, counts(db.UISnapshotQuery{
		View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"}, ClosedLimit: 5,
	}))
}

// waitPastMillisecond returns once the wall clock is in a later millisecond
// than at, so the next stored timestamp sorts strictly after it. Stores keep
// millisecond precision, so this waits at most about a millisecond.
func waitPastMillisecond(at time.Time) {
	for !time.Now().UTC().Truncate(time.Millisecond).After(at.UTC().Truncate(time.Millisecond)) {
		runtime.Gosched()
	}
}
