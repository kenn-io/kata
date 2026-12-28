package vector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	kitvec "go.kenn.io/kit/vector"
)

type fakeStorage struct {
	db.Storage // nil embed: only ListIssueContent may be called
	issues     []db.IssueContent
	pageErr    error
}

func (f *fakeStorage) ListIssueContent(_ context.Context, afterID int64, limit int) ([]db.IssueContent, error) {
	if afterID > 0 && f.pageErr != nil {
		return nil, f.pageErr
	}
	var out []db.IssueContent
	for _, ic := range f.issues {
		if ic.ID > afterID {
			out = append(out, ic)
		}
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func TestRefreshMirrorStartsAfterZero(t *testing.T) {
	st := &fakeStorage{issues: []db.IssueContent{
		{ID: -1, UID: "negative", ProjectUID: "p1", ContentRevision: 1},
		{ID: 0, UID: "zero", ProjectUID: "p1", ContentRevision: 1},
		{ID: 1, UID: "positive", ProjectUID: "p1", ContentRevision: 1},
	}}
	changed, err := openTestIndex(t).RefreshMirror(t.Context(), st, nil)
	if err != nil || changed != 1 {
		t.Fatalf("refresh = (%d, %v), want only the positive issue ID", changed, err)
	}
}

func TestRefreshMirrorFeedFailureKeepsUnseenRows(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{issues: []db.IssueContent{
		{ID: 1, UID: "u1", ProjectUID: "p1", Title: "a", ContentRevision: 1},
		{ID: 2, UID: "u2", ProjectUID: "p1", Title: "b", Body: "body", ContentRevision: 1},
	}}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	st.issues = st.issues[:1]
	st.issues[0].ContentRevision = 2
	st.pageErr = errors.New("feed interrupted")
	changed, err := ix.RefreshMirror(ctx, st, nil)
	if !errors.Is(err, st.pageErr) || changed != 1 {
		t.Fatalf("interrupted refresh = (%d, %v), want (1, feed error)", changed, err)
	}
	var content string
	if err := ix.db.QueryRowContext(ctx, `SELECT content FROM issue_mirror WHERE issue_uid = 'u2'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "b\n\nbody" {
		t.Fatalf("unseen row content = %q, want original title and body", content)
	}
}

func openTestIndex(t *testing.T) *Index {
	t.Helper()
	ix, err := Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"))
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	return ix
}

func TestRefreshMirrorWithNothingChangedWritesNothing(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{issues: []db.IssueContent{
		{ID: 1, UID: "u1", ProjectUID: "p1", Title: "a", Body: "b", ContentRevision: 1},
	}}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	ix.db.SetMaxOpenConns(1)
	if _, err := ix.db.ExecContext(ctx, `PRAGMA query_only = ON`); err != nil {
		t.Fatal(err)
	}
	changed, err := ix.RefreshMirror(ctx, st, nil)
	if err != nil || changed != 0 {
		t.Fatalf("unchanged refresh = (%d, %v), want (0, nil)", changed, err)
	}
}

// TestClosePostgresIndexLeavesTheCallersPoolOpen pins that a Postgres-backed
// Index does not close a handle it does not own. The sidecar handle stands in
// for the caller's pool here so the test needs no database container.
func TestClosePostgresIndexLeavesTheCallersPoolOpen(t *testing.T) {
	ctx := t.Context()
	owner := openTestIndex(t)
	borrowed := &Index{db: owner.db, pg: &postgresIndex{db: owner.db}}

	if err := borrowed.Close(); err != nil {
		t.Fatalf("Close on a Postgres-backed index: %v", err)
	}
	if err := owner.db.PingContext(ctx); err != nil {
		t.Fatalf("caller's pool was closed by Index.Close: %v", err)
	}
}

func TestRefreshMirrorUpdatesProjectMoveWithoutRevisionBump(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{issues: []db.IssueContent{
		{ID: 1, UID: "u1", ProjectUID: "p1", Title: "a", Body: "b", ContentRevision: 1},
	}}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}

	// Move the issue to another project without a content edit: same
	// content_revision, changed ProjectUID. The mirror row must follow.
	st.issues[0].ProjectUID = "p2"
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	var projectUID string
	if err := ix.db.QueryRowContext(ctx,
		`SELECT project_uid FROM issue_mirror WHERE issue_uid = 'u1'`).Scan(&projectUID); err != nil {
		t.Fatal(err)
	}
	if projectUID != "p2" {
		t.Fatalf("project_uid = %q, want %q after a project move with unchanged revision", projectUID, "p2")
	}
}

func TestRefreshMirrorUpsertsAndDeletes(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{issues: []db.IssueContent{
		{ID: 1, UID: "u1", ProjectUID: "p1", Title: "a", Body: "b", ContentRevision: 1},
		{ID: 2, UID: "u2", ProjectUID: "p1", Title: "c", Body: "d", ContentRevision: 1},
	}}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := ix.db.QueryRowContext(ctx,
		`SELECT content FROM issue_mirror WHERE issue_uid = 'u1'`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "a\n\nb" {
		t.Fatalf("content = %q, want recipe-rendered text", content)
	}

	// Edit u1, delete u2.
	st.issues = []db.IssueContent{
		{ID: 1, UID: "u1", ProjectUID: "p1", Title: "a2", Body: "b", ContentRevision: 2},
	}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := ix.db.QueryRowContext(ctx, `SELECT count(*) FROM issue_mirror`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("mirror rows = %d, want 1 (u2 deleted)", n)
	}
	var rev int64
	if err := ix.db.QueryRowContext(ctx,
		`SELECT content_revision FROM issue_mirror WHERE issue_uid = 'u1'`).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if rev != 2 {
		t.Fatalf("revision = %d, want 2", rev)
	}
}

// A failure partway through a batch must keep every issue in it whole, with both
// its mirror row and its vectors.
func TestPruneMirrorFailureKeepsWholeBatch(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"mirror row", `CREATE TRIGGER fail_prune BEFORE DELETE ON issue_mirror
			WHEN OLD.issue_uid = 'u2' BEGIN SELECT RAISE(ABORT, 'prune interrupted'); END`},
		{"vectors", `CREATE TRIGGER fail_prune BEFORE DELETE ON issue_vectors_chunks
			WHEN OLD.doc_key = 'u2' BEGIN SELECT RAISE(ABORT, 'prune interrupted'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ix := openTestIndex(t)
			uids := []string{"u1", "u2"}
			st := &fakeStorage{}
			for i, uid := range uids {
				st.issues = append(st.issues, db.IssueContent{ID: int64(i + 1), UID: uid, ProjectUID: "p1", Title: uid, ContentRevision: 1})
			}
			_, err := ix.RefreshMirror(ctx, st, nil)
			require.NoError(t, err)
			gen := kitvec.Generation{Model: "example", Dimensions: 2}
			key := gen.Fingerprint()
			require.NoError(t, ix.EnsureBuilding(ctx, key, gen))
			_, err = ix.Fill(ctx, key, func(_ context.Context, texts []string) ([][]float32, error) {
				vectors := make([][]float32, len(texts))
				for i := range vectors {
					vectors[i] = []float32{1, 0}
				}
				return vectors, nil
			}, 0, nil, nil)
			require.NoError(t, err)
			_, err = ix.db.ExecContext(ctx, tc.trigger)
			require.NoError(t, err)

			require.ErrorContains(t, ix.pruneMirror(ctx, ix.documentStore, uids), "prune interrupted")
			changed, err := ix.RefreshMirror(ctx, &fakeStorage{}, nil)
			require.ErrorContains(t, err, "prune interrupted")
			require.Zero(t, changed)
			rows, err := ix.MirrorRowsForTest(ctx)
			require.NoError(t, err)
			require.ElementsMatch(t, uids, slices.Collect(maps.Keys(rows)))
			count, err := ix.VectorCountForTest(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, count)

			_, err = ix.db.ExecContext(ctx, `DROP TRIGGER fail_prune`)
			require.NoError(t, err)
			changed, err = ix.RefreshMirror(ctx, &fakeStorage{}, nil)
			require.NoError(t, err)
			require.Equal(t, 2, changed)
			rows, err = ix.MirrorRowsForTest(ctx)
			require.NoError(t, err)
			require.Empty(t, rows)
			count, err = ix.VectorCountForTest(ctx)
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
}

func TestRefreshMirrorProjectPolicyChangesBetweenPages(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{}
	for i := range mirrorPageSize + 1 {
		st.issues = append(st.issues, db.IssueContent{ID: int64(i + 1), UID: fmt.Sprint(i), ProjectUID: "project", Title: "issue", ContentRevision: 1})
	}
	calls := 0
	_, err := ix.RefreshMirror(ctx, st, func(_ context.Context, project string) (bool, error) {
		if project != "project" {
			t.Fatalf("unexpected project %q", project)
		}
		calls++
		return calls == 1, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := ix.MirrorRowsForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != mirrorPageSize {
		t.Fatalf("mirror rows = %d, want %d", len(rows), mirrorPageSize)
	}
	if _, ok := rows[fmt.Sprint(mirrorPageSize)]; ok {
		t.Fatal("issue on denied page was mirrored")
	}
}

func TestRefreshMirrorProjectPolicyErrorPreservesRows(t *testing.T) {
	ctx := t.Context()
	ix := openTestIndex(t)
	st := &fakeStorage{issues: []db.IssueContent{{ID: 1, UID: "u1", ProjectUID: "p1", Title: "one", ContentRevision: 1}}}
	if _, err := ix.RefreshMirror(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	policyErr := errors.New("policy unavailable")
	_, err := ix.RefreshMirror(ctx, st, func(context.Context, string) (bool, error) { return false, policyErr })
	if !errors.Is(err, policyErr) {
		t.Fatalf("error = %v", err)
	}
	rows, err := ix.MirrorRowsForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rows["u1"]; !ok {
		t.Fatal("policy error removed existing row")
	}
}
