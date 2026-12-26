package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/searchfold"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

func TestUISnapshotOpenPageContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotOpenPageContract(t, openUIStore(t), "2026-10-01T17:00:00-04:00")
}

func TestUISnapshotGraphReachContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotGraphReachContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotGraphStatementsContract(t *testing.T) {
	// Not parallel: the test swaps a package-wide connector hook.
	t.Cleanup(CountStatementsForTest())
	dbtest.RunUISnapshotGraphStatementsContract(t, openUIStore(t))
}

func BenchmarkUISnapshotGraph(b *testing.B) {
	b.Cleanup(CountStatementsForTest())
	store := openUIStore(b)
	dbtest.BenchmarkUISnapshotGraph(b, store, func() {
		// Autovacuum would do this on a database in use.
		_, err := store.ExecContext(b.Context(), `ANALYZE`)
		require.NoError(b, err)
	})
}

func TestUISnapshotUnresolvedGraphContract(t *testing.T) {
	ParallelTestSlot(t)
	store := openUIStore(t)
	_, err := store.ExecContext(t.Context(), `ALTER TABLE links DISABLE TRIGGER ALL`)
	require.NoError(t, err)
	dbtest.RunUISnapshotUnresolvedGraphContract(t, store, func(statement string) {
		_, err := store.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	})
}

func TestUISnapshotMutationCursorContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotMutationCursorContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

// TestUIIssueSetReadersBindIssueSetAsOneArray runs every reader that takes the
// snapshot's whole issue set over 12 real issues and checks from the statements
// the driver actually sees that no query binds more than a few parameters. A
// reader that bound one parameter per ID would carry 12 here and, past 65535
// IDs, fail PostgreSQL's parameter cap.
func TestUIIssueSetReadersBindIssueSetAsOneArray(t *testing.T) {
	// Not parallel: the test swaps a package-wide connector hook.
	t.Cleanup(CountStatementsForTest())
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	create := func(title string) db.Issue {
		issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: project.ID, Title: title, Author: "user-a",
		})
		require.NoError(t, err)
		return issue
	}
	var selected []db.Issue
	for i := range 12 {
		selected = append(selected, create(fmt.Sprintf("Issue %d", i)))
	}
	first, last := selected[0], selected[len(selected)-1]
	excluded := create("Excluded issue")
	child := create("Child issue")
	for _, link := range []struct {
		from, to int64
		kind     string
	}{{first.ID, last.ID, "blocks"}, {last.ID, excluded.ID, "blocks"}, {child.ID, first.ID, "parent"}} {
		_, err := store.CreateLink(t.Context(), db.CreateLinkParams{
			FromIssueID: link.from, ToIssueID: link.to, Type: link.kind, Author: "user-a",
		})
		require.NoError(t, err)
	}
	_, err := store.AddLabel(t.Context(), first.ID, "ready", "user-a")
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: last.ID, Author: "user-a", Body: "A comment",
	})
	require.NoError(t, err)

	var counter sqlcount.Counter
	ctx := counter.Context(t.Context())
	ids := make([]int64, len(selected))
	issues := make([]db.UIIssue, len(selected))
	for i, issue := range selected {
		ids[i] = issue.ID
		issues[i] = db.UIIssue{ID: issue.ID}
	}

	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })

	collection, err := readUICollectionLinks(ctx, tx, issues, db.UISnapshotQuery{AllowedIssueIDs: ids}, nil)
	require.NoError(t, err)
	graph, err := readUIGraphLinks(ctx, tx, issues)
	require.NoError(t, err)
	// The excluded issue is outside the set, so its link is not returned.
	for _, links := range [][]db.UILink{collection, graph} {
		require.Len(t, links, 1)
		assert.Equal(t, first.UID, links[0].FromIssueUID)
		assert.Equal(t, last.UID, links[0].ToIssueUID)
	}
	_, _, err = readUIGraphUnresolved(ctx, tx, issues)
	require.NoError(t, err)
	descendants, descendantLinks, err := readUIDescendants(ctx, tx,
		db.UISnapshotQuery{AllowedIssueIDs: slices.Concat(ids, []int64{child.ID})}, nil, issues)
	require.NoError(t, err)
	require.Len(t, descendants, 1)
	assert.Equal(t, child.UID, descendants[0].UID)
	require.Len(t, descendantLinks, 1)
	assert.Equal(t, first.UID, descendantLinks[0].ToIssueUID)
	require.NoError(t, readUILabelsForIssues(ctx, tx, issues))
	require.NoError(t, readUICommentCounts(ctx, tx, issues))
	assert.Equal(t, []string{"ready"}, issues[0].Labels)
	assert.Equal(t, int64(1), issues[len(issues)-1].CommentCount)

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

func TestUISnapshotSelectedLinkTitleContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotSelectedLinkTitleContract(t, func(t *testing.T) db.Storage {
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

func TestUIReferenceSearchContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUIReferenceSearchContract(t, func(t *testing.T) db.Storage {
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

func TestUISnapshotDescendantsContract(t *testing.T) {
	ParallelTestSlot(t)
	dbtest.RunUISnapshotDescendantsContract(t, func(t *testing.T) db.Storage {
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

func openUIStore(t testing.TB) *Store {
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
		{"later ID", "2026-10-01T17:00:00.110Z"}, // Tied at the page boundary.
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

	for _, view := range []string{"all-open", "logbook"} {
		t.Run(view, func(t *testing.T) {
			query := db.UISnapshotQuery{View: view, ProjectUID: project.UID, ClosedLimit: 2}
			if view == "all-open" {
				query.Statuses = []string{"all"}
			}
			data, err := store.ReadUISnapshot(ctx, query)
			require.NoError(t, err)
			var got []string
			for _, issue := range data.Issues {
				got = append(got, names[issue.UID])
			}
			assert.ElementsMatch(t, []string{"synced-offset", "later ID"}, got)
			require.NotNil(t, data.ClosedTotal)
			assert.Equal(t, 7, *data.ClosedTotal)
		})
	}
}

func TestReadCronDeliveryConsistent(t *testing.T) {
	store := openUIStore(t)
	dbtest.CheckCronDeliveryConsistent(t, store, func(stage func(context.Context) error) { store.uiReadStage = stage })
}

func TestSearchFoldContract(t *testing.T) {
	ParallelTestSlot(t)
	searchfold.Run(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	}, false, nil)
}
