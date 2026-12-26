package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/dbtest/searchfold"
)

func TestUISnapshotOpenPageContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotOpenPageContract(t, openUIStore(t), "2026-10-01 21:00:00 +0000 UTC")
}

func TestUISnapshotGraphReachContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotGraphReachContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotSelectedIssueWithInvalidLegacySchedule(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Selected issue", Author: "user-a"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET metadata = ? WHERE id = ?`, `{"scheduled_on":"legacy-invalid","deadline_on":"2026-09-01T00:30:00Z"}`, issue.ID)
	require.NoError(t, err)
	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{
		View: "all-open", ProjectUID: project.UID, Text: "does not match", SelectedIssueUID: issue.UID,
		TimeZone: "America/Los_Angeles", DefaultTimezone: "UTC",
	})
	require.NoError(t, err)
	require.Empty(t, snapshot.Issues)
	require.NotNil(t, snapshot.SelectedIssue)
	assert.Equal(t, issue.UID, snapshot.SelectedIssue.UID)
	assert.Empty(t, snapshot.SelectedIssue.ScheduledOnDate)
	assert.Equal(t, "2026-08-31", snapshot.SelectedIssue.DeadlineOnDate)
}

func TestUISnapshotMutationCursorContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotMutationCursorContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCompletenessContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCompletenessContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotAuthorityReuseContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotAuthorityReuseContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotSelectedLinkTitleContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotSelectedLinkTitleContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotScopedAuthorityContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotScopedAuthorityContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotProjectAuthorityRelationshipsContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotProjectAuthorityRelationshipsContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotAuthorityReuseSkipsProjectStats(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	dbtest.RunUISnapshotReadyAssignmentExpiryContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUIReferenceSearchContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUIReferenceSearchContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCollectionContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCollectionContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotClosedPageContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotClosedPageContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotCommentCountContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotCommentCountContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotChildLinkContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotChildLinkContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotDescendantsContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotDescendantsContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestUISnapshotViewScopeContract(t *testing.T) {
	t.Parallel()
	dbtest.RunUISnapshotViewScopeContract(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	})
}

func TestReadUILabelsForIssues(t *testing.T) {
	t.Parallel()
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
	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	issues := []db.UIIssue{{Issue: first}, {Issue: second}}

	require.NoError(t, readUILabelsForIssues(ctx, tx, issues))
	require.Equal(t, []string{"alpha", "beta"}, issues[0].Labels)
	require.Empty(t, issues[1].Labels)
}

func TestReadUISnapshotConsistent(t *testing.T) {
	t.Parallel()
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

func TestUISnapshotGraphStatementsContract(t *testing.T) {
	// Not parallel: the test swaps a package-wide driver hook.
	t.Cleanup(CountStatementsForTest())
	dbtest.RunUISnapshotGraphStatementsContract(t, openUIStore(t))
}

func BenchmarkUISnapshotGraph(b *testing.B) {
	b.Cleanup(CountStatementsForTest())
	// Kata never collects statistics on SQLite, so the benchmark does not either.
	dbtest.BenchmarkUISnapshotGraph(b, openUIStore(b), func() {})
}

func TestReadUISnapshotPreservesUnresolvedGraphEndpoints(t *testing.T) {
	t.Parallel()
	store := openUIStore(t)
	_, err := store.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF`)
	require.NoError(t, err)
	dbtest.RunUISnapshotUnresolvedGraphContract(t, store, func(statement string) {
		_, err := store.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	})
}

func TestReadUIReferences(t *testing.T) {
	t.Parallel()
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

func TestReadUIReferencesVisibleRepresentatives(t *testing.T) {
	ctx := t.Context()
	store := openUIStore(t)
	visible := createUIProject(t, store, "example-project")
	deleted := createUIProject(t, store, "deleted-project")
	var system db.Project
	require.NoError(t, store.QueryRowContext(ctx, `SELECT id,uid FROM projects WHERE name=?`, db.SystemProjectName).Scan(&system.ID, &system.UID))
	// Hidden rows sort between visible choices to exercise recursive-step filters.
	for _, row := range []struct {
		id, project  int64
		owner, label string
		deleted      bool
	}{
		{90, visible.ID, "beta", "beta", false},
		{80, visible.ID, "alpha", "alpha", false},
		{10, visible.ID, "alpha", "alpha", false},
		{20, visible.ID, "beta", "beta", false},
		{30, visible.ID, "gamma", "gamma", false},
		{1, visible.ID, "b-deleted", "b-deleted", true},
		{2, deleted.ID, "b-hidden", "b-hidden", false},
		{3, system.ID, "b-system", "b-system", false},
		{4, visible.ID, "", "gamma", false},
	} {
		_, err := store.ExecContext(ctx, `INSERT INTO issues(id,uid,project_id,short_id,title,author,owner,deleted_at)
 VALUES(?,?,?,?, 'ordinary task','tester',?, CASE WHEN ? THEN CURRENT_TIMESTAMP END)`, row.id, fmt.Sprintf("%026d", row.id), row.project, fmt.Sprintf("%08d", row.id), row.owner, row.deleted)
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `INSERT INTO issue_labels(issue_id,label,author) VALUES(?,?,'tester')`, row.id, row.label)
		require.NoError(t, err)
	}
	_, err := store.ExecContext(ctx, `UPDATE projects SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`, deleted.ID)
	require.NoError(t, err)
	for _, limit := range []int{2, 20} {
		query := db.UIReferencesQuery{Limit: limit}
		unrestricted, err := store.ReadUIReferences(ctx, query)
		require.NoError(t, err)
		restricted, err := store.ReadUIReferences(db.WithAuthorizedProjects(ctx, []string{visible.UID, deleted.UID, system.UID}), query)
		require.NoError(t, err)
		require.Equal(t, restricted, unrestricted)
		require.Equal(t, []string{"alpha", "beta", "gamma"}[:min(limit, 3)], unrestricted.Owners)
		require.Equal(t, unrestricted.Owners, unrestricted.Labels)
	}
}

func TestReadUIReferencesFiltersIssueUIDs(t *testing.T) {
	t.Parallel()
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
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func createUIProject(t testing.TB, store *Store, name string) db.Project {
	t.Helper()
	project, err := store.CreateProject(t.Context(), name)
	require.NoError(t, err)
	return project
}

// TestReadUISnapshotOrdersLegacyCommentTimestamps verifies the selected-issue
// comment list orders rows by their parsed instants. Legacy rows written in
// Go's space-separated time.String() layout sort lexically before canonical
// RFC 3339 stamps for the same day regardless of wall-clock order, so the
// read must parse timestamps the way CommentsByIssue does instead of
// normalizing only fixed-width canonical layouts in SQL.
func TestReadUISnapshotOrdersLegacyCommentTimestamps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "ui-legacy-comment-order")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Legacy comment ordering", Author: "tester",
	})
	require.NoError(t, err)

	canonicalAt := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	legacyAt := canonicalAt.Add(time.Hour)
	_, err = store.ExecContext(ctx,
		`INSERT INTO comments(uid, issue_id, author, body, created_at) VALUES(?,?,?,?,?)`,
		"01CANONICALCOMMENT00000000", issue.ID, "tester", "canonical",
		canonicalAt.Format(sqliteCommentTimeFormat))
	require.NoError(t, err)
	_, err = store.ExecContext(ctx,
		`INSERT INTO comments(uid, issue_id, author, body, created_at) VALUES(?,?,?,?,?)`,
		"01LEGACYCOMMENT00000000000", issue.ID, "tester", "legacy", legacyAt.String())
	require.NoError(t, err)

	snapshot, err := store.ReadUISnapshot(ctx, db.UISnapshotQuery{SelectedIssueUID: issue.UID})
	require.NoError(t, err)
	require.NotNil(t, snapshot.SelectedIssue)
	bodies := make([]string, 0, len(snapshot.Comments))
	for _, comment := range snapshot.Comments {
		bodies = append(bodies, comment.Body)
	}
	assert.Equal(t, []string{"canonical", "legacy"}, bodies)
}

// Imports store closed_at in Go's time text form, so a Done page must order
// closes by instant, not by text, across formats and fractional precisions.
func TestUISnapshotClosedPageOrdersMixedTimestampFormats(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openUIStore(t)
	project := createUIProject(t, store, "example-project")
	uids := map[string]string{}
	for _, closed := range []struct{ name, stamp string }{
		{"ordinary", "2026-10-01T16:00:00.000Z"},
		{"earlier ID", "2026-10-01T17:00:00.500Z"},
		{"finer", "2026-10-01T17:00:00.55Z"},
		{"imported", "2026-10-01 10:00:00.5 -0700 PDT"}, // 17:00:00.5Z, tied at the page boundary.
		{"oldest", "2026-10-01T15:00:00Z"},
	} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: closed.name, Author: "user-a"})
		require.NoError(t, err)
		_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=? WHERE id=?`, closed.stamp, issue.ID)
		require.NoError(t, err)
		uids[issue.UID] = closed.name
	}
	// An accepted closed issue can lack closed_at; it sorts after every dated close.
	undated, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "undated", Author: "user-a"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET status='closed', closed_reason='done', closed_at=NULL WHERE id=?`, undated.ID)
	require.NoError(t, err)
	uids[undated.UID] = "undated"

	for _, view := range []string{"all-open", "logbook"} {
		t.Run(view, func(t *testing.T) {
			query := db.UISnapshotQuery{View: view, ProjectUID: project.UID, ClosedLimit: 2}
			if view == "all-open" {
				query.Statuses = []string{"all"}
			}
			data, err := store.ReadUISnapshot(ctx, query)
			require.NoError(t, err)
			var names []string
			for _, issue := range data.Issues {
				names = append(names, uids[issue.UID])
			}
			assert.ElementsMatch(t, []string{"finer", "imported"}, names)
			require.NotNil(t, data.ClosedTotal)
			assert.Equal(t, 6, *data.ClosedTotal)
		})
	}
}

func TestReadCronDeliveryConsistent(t *testing.T) {
	store := openUIStore(t)
	dbtest.CheckCronDeliveryConsistent(t, store, func(stage func(context.Context) error) { store.uiReadStage = stage })
}

func TestSearchFoldContract(t *testing.T) {
	t.Parallel()
	searchfold.Run(t, func(t *testing.T) db.Storage {
		return openUIStore(t)
	}, true, map[string]bool{"й": true, "и\u0306": true, "s": true})
}
