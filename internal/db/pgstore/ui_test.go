package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

func TestUISnapshotGraphReachContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotGraphReachContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotMutationCursorContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotMutationCursorContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

// TestUIIssueAllowlistBindsOneParameter shows the predicate binds a scoped ID
// set as one array parameter however many IDs it holds, so the set never
// counts against PostgreSQL's 65535-parameter cap.
func TestUIIssueAllowlistBindsOneParameter(t *testing.T) {
	var args []any
	assert.Empty(t, uiPostgresIssueAllowlist(&args, "i.id", nil))
	assert.Empty(t, args)
	assert.Equal(t, "FALSE", uiPostgresIssueAllowlist(&args, "i.id", []int64{}))
	assert.Empty(t, args)
	ids := make([]int64, 1000)
	assert.Equal(t, "i.id = ANY($1::bigint[])", uiPostgresIssueAllowlist(&args, "i.id", ids))
	assert.Equal(t, []any{ids}, args)
}

// scopedUIFixture holds two visible issues linked to each other and an
// excluded issue that links to one of them and carries a comment.
type scopedUIFixture struct {
	store               *Store
	first, last         db.Issue
	excluded            db.Issue
	excludedCommentBody string
}

func newScopedUIFixture(t *testing.T) scopedUIFixture {
	t.Helper()
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	create := func(title string) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: title, Author: "user-a",
		})
		require.NoError(t, err)
		return issue
	}
	f := scopedUIFixture{
		store: store, first: create("First issue"), last: create("Last issue"),
		excluded: create("Excluded issue"), excludedCommentBody: "Excluded comment",
	}
	for _, link := range [][2]int64{{f.first.ID, f.last.ID}, {f.last.ID, f.excluded.ID}} {
		_, err := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: link[0], ToIssueID: link[1], Type: "blocks", Author: "user-a",
		})
		require.NoError(t, err)
	}
	_, _, err := store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: f.excluded.ID, Author: "user-a", Body: f.excludedCommentBody,
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: f.first.ID, Author: "user-a", Body: "Visible comment",
	})
	require.NoError(t, err)
	return f
}

// TestUISnapshotScopedIssueIDsExcludeIssue runs snapshot assembly with a
// scoped ID set and checks the excluded issue, its link, and its comment stay
// out of every result.
func TestUISnapshotScopedIssueIDsExcludeIssue(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	f := newScopedUIFixture(t)
	// IDs without rows sit around the real ones.
	ids := []int64{f.first.ID, f.last.ID, f.excluded.ID + 10, f.excluded.ID + 11}
	snapshot, err := f.store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", IncludeGraph: true, SelectedIssueUID: f.first.UID,
		AllowedIssueIDs: ids,
	})
	require.NoError(t, err)
	require.Len(t, snapshot.Issues, 2)
	require.Len(t, snapshot.GraphIssues, 2)
	for _, links := range [][]db.UILink{
		snapshot.CollectionLinks, snapshot.GraphLinks, snapshot.SelectedLinks,
	} {
		require.Len(t, links, 1)
		assert.Equal(t, f.first.UID, links[0].FromIssueUID)
		assert.Equal(t, f.last.UID, links[0].ToIssueUID)
	}
	require.Len(t, snapshot.Comments, 1)
	assert.Equal(t, "Visible comment", snapshot.Comments[0].Body)
	require.Len(t, snapshot.CommentGraph.Comments, 1)
	assert.Equal(t, "Visible comment", snapshot.CommentGraph.Comments[0].Comment.Body)

	// The excluded issue's own comment is hidden even when it is selected.
	hidden, err := f.store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", IncludeGraph: true, SelectedIssueUID: f.excluded.UID,
		AllowedIssueIDs: ids,
	})
	require.NoError(t, err)
	assert.Empty(t, hidden.Comments)
	assert.Empty(t, hidden.CommentGraph.Comments)
}

// TestUILinkReadersBindIssueSetAsOneArray runs each link reader with a set of
// 200 issue IDs, from a three-issue fixture, and checks from the statements
// the driver actually sees that no query binds more than a few parameters. A
// reader that bound one parameter per ID would carry 200.
func TestUILinkReadersBindIssueSetAsOneArray(t *testing.T) {
	ParallelTestSlot(t)
	restore := CountStatementsForTest()
	f := newScopedUIFixture(t)
	restore()
	var counter sqlcount.Counter
	ctx := counter.Context(t.Context())

	// Real issues sit at both ends of the set. The excluded issue is absent.
	const total = 200
	ids := []int64{f.first.ID}
	for id := f.excluded.ID + 1; len(ids) < total-1; id++ {
		ids = append(ids, id)
	}
	ids = append(ids, f.last.ID)
	issues := make([]db.UIIssue, len(ids))
	for i, id := range ids {
		issues[i] = db.UIIssue{ID: id}
	}

	tx, err := f.store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })

	collection, err := readUICollectionLinks(ctx, tx, issues, ids, nil)
	require.NoError(t, err)
	graph, err := readUIGraphLinks(ctx, tx, issues)
	require.NoError(t, err)
	for _, links := range [][]db.UILink{collection, graph} {
		require.Len(t, links, 1)
		assert.Equal(t, f.first.UID, links[0].FromIssueUID)
		assert.Equal(t, f.last.UID, links[0].ToIssueUID)
	}
	// The excluded issue still has a row, so its link is not unresolved.
	edges, refs, err := readUIGraphUnresolved(ctx, tx, issues)
	require.NoError(t, err)
	assert.Empty(t, edges)
	assert.Empty(t, refs)

	require.Positive(t, counter.Count())
	assert.LessOrEqual(t, counter.MaxArgs(), int64(10))
}

func TestUISnapshotCompletenessContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotCompletenessContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotAuthorityReuseContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotAuthorityReuseContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotScopedAuthorityContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotScopedAuthorityContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotProjectAuthorityRelationshipsContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotProjectAuthorityRelationshipsContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotAuthorityReuseSkipsProjectStats(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Selected issue", Author: "user-a",
	})
	require.NoError(t, err)
	full, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)

	statsReads := 0
	store.uiProjectStatsRead = func() { statsReads++ }
	reused, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", SelectedIssueUID: issue.UID, ReuseAuthorityCursor: &full.Cursor,
	})
	require.NoError(t, err)
	require.True(t, reused.AuthorityReused)
	require.Zero(t, statsReads)
}

func TestUISnapshotReadsProjectStatsInOneBatch(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	for _, name := range []string{"example-project", "example-workspace", "spoke-project"} {
		project := createUIProject(t, store, name)
		_, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Open issue", Author: "user-a",
		})
		require.NoError(t, err)
	}

	statsReads := 0
	store.uiProjectStatsRead = func() { statsReads++ }
	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "all-open"})
	require.NoError(t, err)
	require.Equal(t, 1, statsReads)
	require.Len(t, snapshot.Projects, 3)
	for _, project := range snapshot.Projects {
		assert.Equal(t, 1, project.Stats.Open)
		assert.Zero(t, project.Stats.Closed)
		assert.NotNil(t, project.Stats.LastEventAt)
	}
}

func TestUISnapshotReadsCollectionLinkDetailsInOneBatch(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	issues := make([]db.Issue, 4)
	for index := range issues {
		var err error
		issues[index], _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Linked issue", Author: "user-a",
		})
		require.NoError(t, err)
	}
	for index := 1; index < len(issues); index++ {
		_, _, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
			FromIssueID: issues[index].ID, ToIssueID: issues[0].ID,
			Type: "blocks", Author: "user-a",
		}, db.LinkEventParams{
			EventType: "issue.linked", EventIssueID: issues[index].ID,
			FromShortID: issues[index].ShortID, FromUID: issues[index].UID,
			ToShortID: issues[0].ShortID, ToUID: issues[0].UID, Actor: "user-a",
		})
		require.NoError(t, err)
	}

	detailReads := 0
	store.uiLinkDetailRead = func() { detailReads++ }
	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ProjectUID: project.UID,
	})
	require.NoError(t, err)
	require.Len(t, snapshot.CollectionLinks, 3)
	require.Equal(t, 1, detailReads)
}

func TestUISnapshotReadyAssignmentExpiryContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotReadyAssignmentExpiryContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCollectionContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotCollectionContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotClosedPageContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotClosedPageContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCommentCountContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotCommentCountContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotChildLinkContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotChildLinkContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotViewScopeContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotViewScopeContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestReadUILabelsForIssues(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	first, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "First issue", Author: "user-a",
	})
	require.NoError(t, err)
	second, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Second issue", Author: "user-a",
	})
	require.NoError(t, err)
	for _, label := range []string{"beta", "alpha"} {
		_, _, err = store.AddLabelAndEvent(ctx, first.ID, db.LabelEventParams{
			EventType: "issue.labeled", Label: label, Actor: "user-a",
		})
		require.NoError(t, err)
	}
	tx, err := store.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	issues := []db.UIIssue{{Issue: first}, {Issue: second}}

	require.NoError(t, readUILabelsForIssues(ctx, tx, issues))
	require.Equal(t, []string{"alpha", "beta"}, issues[0].Labels)
	require.Empty(t, issues[1].Labels)
}

func TestReadUISnapshotConsistent(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	first := createUIProject(t, store, "example-project")
	second := createUIProject(t, store, "example-workspace")
	owner := "user-a"
	parent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: first.ID,
		Title:     "Parent issue",
		Body:      "Parent details",
		Author:    "user-a",
		Owner:     &owner,
		Metadata: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-08-01"`),
		},
	})
	require.NoError(t, err)
	child, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: first.ID, Title: "Child issue", Author: "user-a",
	})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: second.ID, Title: "Other project issue", Author: "user-a",
	})
	require.NoError(t, err)
	_, _, err = store.AddLabelAndEvent(ctx, parent.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "ready", Actor: "user-a",
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{
		IssueID: parent.ID, Author: "user-a", Body: "A neutral comment",
	})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "user-a",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: child.ID,
		FromShortID: child.ShortID, FromUID: child.UID,
		ToShortID: parent.ShortID, ToUID: parent.UID, Actor: "user-a",
	})
	require.NoError(t, err)
	_, _, err = store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
		ProjectID: first.ID,
		Actor:     "user-a",
		Rule:      "FREQ=WEEKLY",
		DTStart:   "2026-08-01",
		Timezone:  "America/Chicago",
		Template: db.RecurrenceTemplate{
			Title: "Weekly review", Labels: []string{"ready"}, Metadata: jsontext.Value(`{}`),
		},
	})
	require.NoError(t, err)

	beforeCursor, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	var afterCursor int64
	store.uiReadStage = func(ctx context.Context) error {
		created, event, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: first.ID, Title: "Concurrent issue", Author: "user-a",
		})
		if err != nil {
			return err
		}
		require.NotEmpty(t, created.UID)
		afterCursor = event.ID
		return nil
	}

	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		ProjectUID: first.UID, SelectedIssueUID: parent.UID,
		IncludeGraph: true, IncludeHistory: true,
	})
	require.NoError(t, err)
	require.Greater(t, afterCursor, beforeCursor)
	before := len(snapshot.Issues) == 2 && snapshot.Cursor == beforeCursor
	after := len(snapshot.Issues) == 3 && snapshot.Cursor == afterCursor
	assert.True(t, before || after,
		"snapshot must be entirely before or after concurrent commit: issues=%d cursor=%d before=%d after=%d",
		len(snapshot.Issues), snapshot.Cursor, beforeCursor, afterCursor)
	require.Len(t, snapshot.Projects, 2)
	require.NotNil(t, snapshot.SelectedIssue)
	assert.Equal(t, parent.UID, snapshot.SelectedIssue.UID)
	require.Len(t, snapshot.Comments, 1)
	assert.Equal(t, "ready", snapshot.SelectedLabels[0].Label)
	require.Len(t, snapshot.SelectedLinks, 1)
	require.Len(t, snapshot.Recurrences, 1)
	assert.NotEmpty(t, snapshot.History)
	assert.NotEmpty(t, snapshot.GraphIssues)
	assert.NotEmpty(t, snapshot.GraphLinks)
}

func TestReadUIReferences(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	first := createUIProject(t, store, "example-project")
	createUIProject(t, store, "example-workspace")
	owner := "user-a"
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: first.ID, Title: "Example result", Author: "user-a", Owner: &owner,
	})
	require.NoError(t, err)
	_, _, err = store.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "ready", Actor: "user-a",
	})
	require.NoError(t, err)

	statsReads := 0
	store.uiProjectStatsRead = func() { statsReads++ }
	references, err := store.ReadUIReferences(ctx, db.UIReferencesQuery{Limit: 20})
	require.NoError(t, err)
	assert.Zero(t, statsReads)
	require.Len(t, references.Projects, 2)
	require.Len(t, references.Issues, 1)
	assert.Equal(t, "example-project#"+issue.ShortID, references.Issues[0].QualifiedID)
	assert.Equal(t, []string{"user-a"}, references.Owners)
	assert.Equal(t, []string{"ready"}, references.Labels)
	assert.Greater(t, references.Cursor, int64(0))

	references, err = store.ReadUIReferences(ctx, db.UIReferencesQuery{Query: "example", Limit: 20})
	require.NoError(t, err)
	assert.Zero(t, statsReads)
	assert.Equal(t, []db.Project{}, references.Projects)
	assert.Equal(t, []string{}, references.Owners)
	assert.Equal(t, []string{}, references.Labels)
	require.Len(t, references.Issues, 1)
	assert.Equal(t, issue.UID, references.Issues[0].UID)
	assert.Greater(t, references.Cursor, int64(0))
}

func TestReadUIReferencesFiltersIssueUIDs(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	firstProject := createUIProject(t, store, "alpha-project")
	secondProject := createUIProject(t, store, "beta-project")
	first, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID, Title: "First selected issue", Author: "user-a",
	})
	require.NoError(t, err)
	ignored, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID, Title: "Ignored issue", Author: "user-a",
	})
	require.NoError(t, err)
	for index := range 201 {
		_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: firstProject.ID, Title: fmt.Sprintf("Ignored issue %03d", index), Author: "user-a",
		})
		require.NoError(t, err)
	}
	second, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: secondProject.ID, Title: "Second selected issue", Author: "user-a",
	})
	require.NoError(t, err)
	deleted, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID, Title: "Deleted selected issue", Author: "user-a",
	})
	require.NoError(t, err)
	_, _, _, err = store.SoftDeleteIssue(ctx, deleted.ID, "user-a", "")
	require.NoError(t, err)
	archivedProject := createUIProject(t, store, "archived-project")
	archived, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: archivedProject.ID, Title: "Archived selected issue", Author: "user-a",
	})
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: archivedProject.ID, Actor: "user-a", Force: true,
	})
	require.NoError(t, err)

	hydration, err := store.ReadUIReferenceHydration(ctx, db.UIReferencesQuery{
		Query:     "First selected",
		IssueUIDs: []string{second.UID, first.UID, deleted.UID, archived.UID, second.UID},
		Limit:     1,
	})
	require.NoError(t, err)
	require.Equal(t, []string{first.UID, second.UID}, hydration.ResolvedUIDs)
	require.Equal(t, []int64{firstProject.ID, secondProject.ID}, hydration.ProjectIDs)
	require.Len(t, hydration.References.Issues, 1)
	require.Equal(t, first.UID, hydration.References.Issues[0].UID)
	require.Empty(t, hydration.References.Projects)
	require.Empty(t, hydration.References.Owners)
	require.Empty(t, hydration.References.Labels)

	references, err := store.ReadUIReferences(ctx, db.UIReferencesQuery{
		IssueUIDs: []string{second.UID, first.UID, deleted.UID, archived.UID, second.UID}, Limit: 20,
	})
	require.NoError(t, err)
	require.Len(t, references.Issues, 2)
	require.Equal(t, []string{first.UID, second.UID}, []string{
		references.Issues[0].UID, references.Issues[1].UID,
	})
	for _, reference := range references.Issues {
		require.NotEqual(t, ignored.UID, reference.UID)
		require.NotEqual(t, deleted.UID, reference.UID)
		require.NotEqual(t, archived.UID, reference.UID)
	}

	projectReferences, err := store.ReadUIReferences(ctx, db.UIReferencesQuery{
		ProjectUID: firstProject.UID,
		IssueUIDs:  []string{first.UID, second.UID},
		Limit:      20,
	})
	require.NoError(t, err)
	require.Len(t, projectReferences.Issues, 1)
	require.Equal(t, first.UID, projectReferences.Issues[0].UID)
}

func openUIStore(t *testing.T) *Store {
	t.Helper()
	ctx := t.Context()
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func createUIProject(t *testing.T, store *Store, name string) db.Project {
	t.Helper()
	project, err := store.CreateProject(t.Context(), name)
	require.NoError(t, err)
	return project
}

// Federation sync stores a peer's closed_at text as sent, in any layout
// parseStoredTime accepts, so a Done page must order closes by instant, not
// text, across offsets, separators, and fractional lengths.
func TestUISnapshotClosedPageOrdersMixedTimestampFormats(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	names := map[string]string{}
	for _, closed := range []struct{ name, stamp string }{
		{"native", "2026-10-01T16:00:00.000Z"},
		{"synced-offset", "2026-10-01 10:00:00.2-07:00"}, // 17:00:00.2Z
		{"tenth", "2026-10-01T17:00:00.1Z"},
		{"hundredths", "2026-10-01T17:00:00.11Z"},
		{"oldest", "2026-10-01T15:00:00Z"},
	} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: closed.name, Author: "user-a"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=$1 WHERE id=$2`, closed.stamp, issue.ID)
		require.NoError(t, err)
		names[issue.UID] = closed.name
	}
	// An accepted closed issue can lack closed_at; it sorts after every dated close.
	undated, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "undated", Author: "user-a"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=NULL WHERE id=$1`, undated.ID)
	require.NoError(t, err)
	names[undated.UID] = "undated"

	data, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ProjectUID: project.UID, Statuses: []string{"all"}, ClosedLimit: 2,
	})
	require.NoError(t, err)
	var got []string
	for _, issue := range data.Issues {
		got = append(got, names[issue.UID])
	}
	assert.ElementsMatch(t, []string{"synced-offset", "hundredths"}, got)
	require.NotNil(t, data.ClosedTotal)
	assert.Equal(t, 6, *data.ClosedTotal)
}
