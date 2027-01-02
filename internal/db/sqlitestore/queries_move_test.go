package sqlitestore_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestMoveIssueProject_HappyPath(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	srcP, err := d.CreateProject(ctx, "src")
	require.NoError(t, err)
	tgtP, err := d.CreateProject(ctx, "target")
	require.NoError(t, err)
	srcI := seedIssueInProject(t, d, srcP.ID, "Move me", "tester")

	res, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID:       srcI.ID,
		FromProjectID: srcP.ID,
		ToProjectID:   tgtP.ID,
		IfMatchRev:    1,
		Actor:         "tester",
	})
	require.NoError(t, err)
	assert.Equal(t, tgtP.ID, res.Issue.ProjectID)
	assert.NotEmpty(t, res.NewShortID)
	assert.Equal(t, int64(2), res.NewRevision)

	var projectUID string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT p.uid FROM issues i JOIN projects p ON p.id = i.project_id
           WHERE i.id = ?`, srcI.ID,
	).Scan(&projectUID))
	assert.Equal(t, tgtP.UID, projectUID)

	var payload string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT payload FROM events WHERE type='issue.moved'
           ORDER BY id DESC LIMIT 1`).Scan(&payload))
	assert.Contains(t, payload, `"from_project_uid":"`+srcP.UID+`"`)
	assert.Contains(t, payload, `"to_project_uid":"`+tgtP.UID+`"`)
	assert.Contains(t, payload, `"from_short_id":"`+srcI.ShortID+`"`)
	assert.Contains(t, payload, `"to_short_id":"`+res.NewShortID+`"`)
}

// TestMoveIssueProject_PreservesLinks pins the storage-v16 contract: links
// are never removed or modified during a project move. Endpoints are row IDs
// and UIDs — both stable — so every edge survives verbatim.
func TestMoveIssueProject_PreservesLinks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	srcP, _ := d.CreateProject(ctx, "src")
	tgtP, _ := d.CreateProject(ctx, "target")
	a := seedIssueInProject(t, d, srcP.ID, "A", "tester")
	b := seedIssueInProject(t, d, srcP.ID, "B", "tester")
	seedLink(t, d, a.ID, b.ID, "blocks", "tester")

	_, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: a.ID, FromProjectID: srcP.ID, ToProjectID: tgtP.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	require.NoError(t, err)

	links, err := d.LinksByIssue(ctx, a.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "link survives the move")
	assert.Equal(t, a.UID, links[0].FromIssueUID)
	assert.Equal(t, b.UID, links[0].ToIssueUID)
}

func TestMoveIssueProject_RefusesRecurrencePinned(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, _ := d.CreateProject(ctx, "src")
	tgt, _ := d.CreateProject(ctx, "target")
	iss := seedIssueInProject(t, d, src.ID, "weekly", "tester")
	rid := seedRecurrence(t, d, src.ID, "FREQ=WEEKLY", "2026-05-11", "UTC", "tpl")
	_, err := d.ExecContext(ctx,
		`UPDATE issues SET recurrence_id = ?, occurrence_key = '2026-05-11' WHERE id = ?`,
		rid, iss.ID)
	require.NoError(t, err)

	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: src.ID, ToProjectID: tgt.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	var rpe *db.RecurrencePinnedError
	require.ErrorAs(t, err, &rpe)
}

func TestMoveIssueProject_RefusesRevisionConflict(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, _ := d.CreateProject(ctx, "src")
	tgt, _ := d.CreateProject(ctx, "target")
	iss := seedIssueInProject(t, d, src.ID, "stale", "tester")

	_, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: src.ID, ToProjectID: tgt.ID,
		IfMatchRev: 99, Actor: "tester",
	})
	var rce *db.RevisionConflictError
	require.ErrorAs(t, err, &rce)
	assert.Equal(t, int64(1), rce.CurrentRevision)
}

func TestMoveIssueProject_RefusesSameProject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p, _ := d.CreateProject(ctx, "p")
	iss := seedIssueInProject(t, d, p.ID, "same", "tester")

	_, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: p.ID, ToProjectID: p.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "same")
}

func TestMoveIssueProject_RefusesSoftDeleted(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, _ := d.CreateProject(ctx, "src")
	tgt, _ := d.CreateProject(ctx, "tgt")
	iss := seedIssueInProject(t, d, src.ID, "bye", "tester")

	// Soft-delete the issue.
	_, _, _, err := d.SoftDeleteIssue(ctx, iss.ID, "tester", "")
	require.NoError(t, err)

	// Move should fail: soft-deleted issue is not "in" the project.
	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: src.ID, ToProjectID: tgt.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in project")
}

func TestMoveIssueProject_RehomesImportMappings(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, _ := d.CreateProject(ctx, "src")
	tgt, _ := d.CreateProject(ctx, "tgt")
	iss := seedIssueInProject(t, d, src.ID, "mappable", "tester")

	// Seed an import_mapping for the issue in the source project.
	issID := iss.ID
	_, err := d.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:     "gh",
		ExternalID: "ext-42",
		ObjectType: "issue",
		ProjectID:  src.ID,
		IssueID:    &issID,
	})
	require.NoError(t, err)

	// Move the issue.
	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: src.ID, ToProjectID: tgt.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	require.NoError(t, err)

	// The mapping must now point at the target project.
	got, err := d.ImportMappingBySource(ctx, tgt.ID, "gh", "issue", "ext-42")
	require.NoError(t, err)
	assert.Equal(t, tgt.ID, got.ProjectID)
	assert.Equal(t, &iss.ID, got.IssueID)

	// The old mapping in src must be gone.
	_, err = d.ImportMappingBySource(ctx, src.ID, "gh", "issue", "ext-42")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestMoveIssueProject_RejectsImportMappingCollisionsAtomically(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, _ := d.CreateProject(ctx, "src")
	tgt, _ := d.CreateProject(ctx, "tgt")
	iss := seedIssueInProject(t, d, src.ID, "collision", "tester")
	tgtIss := seedIssueInProject(t, d, tgt.ID, "existing", "tester")

	issID := iss.ID

	// Mapping in src for this issue.
	_, err := d.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:     "gh",
		ExternalID: "ext-99",
		ObjectType: "issue",
		ProjectID:  src.ID,
		IssueID:    &issID,
	})
	require.NoError(t, err)

	// A pre-existing mapping in tgt with the same (source, external_id, object_type).
	tgtIssID := tgtIss.ID
	_, err = d.UpsertImportMapping(ctx, db.ImportMappingParams{
		Source:     "gh",
		ExternalID: "ext-99",
		ObjectType: "issue",
		ProjectID:  tgt.ID,
		IssueID:    &tgtIssID,
	})
	require.NoError(t, err)

	// The opaque source identity is ambiguous, so the whole move is rejected.
	_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: iss.ID, FromProjectID: src.ID, ToProjectID: tgt.ID,
		IfMatchRev: 1, Actor: "tester",
	})
	require.ErrorIs(t, err, db.ErrProjectMergeImportMappingCollision)

	// The issue and both mappings remain untouched.
	retainedIssue, err := d.IssueByID(ctx, iss.ID)
	require.NoError(t, err)
	assert.Equal(t, src.ID, retainedIssue.ProjectID)
	assert.Equal(t, int64(1), retainedIssue.Revision)
	got, err := d.ImportMappingBySource(ctx, tgt.ID, "gh", "issue", "ext-99")
	require.NoError(t, err)
	assert.Equal(t, &tgtIssID, got.IssueID)
	sourceMapping, err := d.ImportMappingBySource(ctx, src.ID, "gh", "issue", "ext-99")
	require.NoError(t, err)
	assert.Equal(t, &issID, sourceMapping.IssueID)
}

// SQLite refuses an expression nested past its depth limit, so a check that adds
// a condition per issue fails on a large subtree. A low limit shows that with a
// small one.
func TestIssueMoveTreeInputs_SubtreeLargerThanExpressionDepthLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	d, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	src, err := d.CreateProject(ctx, "src")
	require.NoError(t, err)
	tgt, err := d.CreateProject(ctx, "tgt")
	require.NoError(t, err)
	root := seedIssueInProject(t, d, src.ID, "parent", "tester")
	for range 30 {
		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: src.ID, Title: "child", Author: "tester", Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
		})
		require.NoError(t, err)
	}

	pool, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	// Load the schema first: the limit also applies to parsing its indexes.
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT id FROM issues LIMIT 1`).Scan(new(int64)))
	_, err = sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_EXPR_DEPTH, 20)
	require.NoError(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	items, err := db.IssueMoveTreeInputs(ctx, tx, db.MoveIssueProjectIn{
		IssueID: root.ID, FromProjectID: src.ID, ToProjectID: tgt.ID, IfMatchRev: root.Revision, Actor: "tester",
	}, false)
	require.NoError(t, err)
	assert.Len(t, items, 31)
}

// Moving a task must not cost more as the destination project's history grows.
func BenchmarkMoveIssueProject(b *testing.B) {
	for _, history := range []int{1_000, 50_000} {
		b.Run(fmt.Sprintf("destination_events=%d", history), func(b *testing.B) {
			ctx := b.Context()
			d, err := sqlitestore.Open(ctx, filepath.Join(b.TempDir(), "kata.db"))
			require.NoError(b, err)
			b.Cleanup(func() { _ = d.Close() })
			from, err := d.CreateProject(ctx, "src")
			require.NoError(b, err)
			to, err := d.CreateProject(ctx, "tgt")
			require.NoError(b, err)
			for _, project := range []db.Project{from, to} {
				_, err = d.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO events(uid, origin_instance_uid, project_id, project_name, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
 SELECT printf('01BN%02d%020d', ?, i), ?, ?, ?, 'project.metadata_updated', 'tester', '{}', 1, 0, printf('%064d', i) FROM n`,
					history, project.ID, d.InstanceUID(), project.ID, project.Name)
				require.NoError(b, err)
			}
			issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: from.ID, Title: "task", Author: "tester"})
			require.NoError(b, err)
			for b.Loop() {
				moved, err := d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
					IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "tester",
				})
				require.NoError(b, err)
				issue, from, to = moved.Issue, to, from
			}
		})
	}
}
