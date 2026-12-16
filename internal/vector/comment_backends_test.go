package vector_test

import (
	"context"
	"database/sql"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
	kitvec "go.kenn.io/kit/vector"
)

func recordingCommentEncoder(sent *[]string) kitvec.EncodeFunc {
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		*sent = append(*sent, texts...)
		return constantEncoder(ctx, texts)
	}
}

func TestCommentVectorLifecycle(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store, idx := openVectorBackend(t, backend)
			project, err := store.CreateProject(ctx, "example")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
			require.NoError(t, err)
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "original"})
			require.NoError(t, err)
			gen := kitvec.Generation{Model: "example", Dimensions: 2}
			key := gen.Fingerprint()
			var sent []string
			encode := recordingCommentEncoder(&sent)
			refresh := func(n int) {
				t.Helper()
				changed, err := idx.RefreshCommentMirror(ctx, store, nil)
				require.NoError(t, err)
				require.Equal(t, n, changed)
			}
			fill := func(admit func(context.Context, string) (bool, error)) {
				t.Helper()
				err := idx.FillComments(ctx, key, gen, store, encode, 64, nil, admit)
				require.NoError(t, err)
			}
			counts := func(docs, chunks int) {
				t.Helper()
				d, v, err := idx.CommentCountsForTest(ctx)
				require.NoError(t, err)
				require.Equal(t, docs, d)
				require.Equal(t, chunks, v)
			}
			query := func(hit bool) {
				t.Helper()
				w, err := idx.QueryCommentsWithProbe(ctx, key, kitvec.Vector{1, 0}, 1)
				require.NoError(t, err)
				if !hit {
					require.Empty(t, w.Hits)
					return
				}
				require.Len(t, w.Hits, 1)
				require.Equal(t, issue.UID, w.Hits[0].Doc)
			}
			idx.SetCommentEmbeddings(true)
			refresh(1)
			query(false)
			fill(func(context.Context, string) (bool, error) { return false, nil })
			counts(1, 0)
			require.Empty(t, sent)
			admit := func(context.Context, string) (bool, error) { return true, nil }
			fill(admit)
			require.Equal(t, []string{"original"}, sent)
			query(true)
			idx.SetCommentEmbeddings(false)
			query(false)
			_, err = idx.RefreshCommentMirror(ctx, nil, nil)
			require.NoError(t, err)
			counts(0, 0)
			fill(nil)
			require.Len(t, sent, 1)
			idx.SetCommentEmbeddings(true)
			refresh(1)
			fill(admit)
			query(true)
			require.Len(t, sent, 2)
			_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "tester", "")
			require.NoError(t, err)
			refresh(1)
			counts(0, 0)
			_, _, _, err = store.RestoreIssue(ctx, issue.ID, "tester")
			require.NoError(t, err)
			refresh(1)
			fill(admit)
			counts(1, 1)
		})
	}
}

// A federation projection may change a comment's parent without changing its
// body. Override just that part of the live feed and dispatch lookup.
type projectedCommentStore struct {
	db.Storage
	parent string
}

func (s projectedCommentStore) ListCommentContent(ctx context.Context, afterID *int64, limit int) ([]db.CommentContent, error) {
	page, err := s.Storage.ListCommentContent(ctx, afterID, limit)
	for i := range page {
		page[i].IssueUID = s.parent
	}
	return page, err
}

func (s projectedCommentStore) CommentContentByUIDs(ctx context.Context, uids []string) ([]db.CommentContent, error) {
	page, err := s.Storage.CommentContentByUIDs(ctx, uids)
	for i := range page {
		page[i].IssueUID = s.parent
	}
	return page, err
}

func TestCommentProjectionAndGenerationChange(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store, idx := openVectorBackend(t, backend)
			project, err := store.CreateProject(ctx, "project")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Author: "tester", Title: "original"})
			require.NoError(t, err)
			target, err := store.CreateProject(ctx, "destination")
			require.NoError(t, err)
			other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Author: "tester", Title: "other"})
			require.NoError(t, err)
			c, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "same text"})
			require.NoError(t, err)
			source := projectedCommentStore{Storage: store, parent: issue.UID}
			idx.SetCommentEmbeddings(true)
			gen := kitvec.Generation{Model: "first", Dimensions: 2}
			refresh := func(want int) {
				t.Helper()
				n, err := idx.RefreshCommentMirror(ctx, source, nil)
				require.NoError(t, err)
				require.Equal(t, want, n)
			}
			query := func(projectUID, key, want string) {
				t.Helper()
				scope := db.WithAuthorizedProjects(ctx, []string{projectUID})
				w, err := idx.QueryCommentsWithProbe(scope, key, kitvec.Vector{1, 0}, 10)
				require.NoError(t, err)
				if want == "" {
					require.Empty(t, w.Hits)
					return
				}
				require.Len(t, w.Hits, 1)
				require.Equal(t, want, w.Hits[0].Doc)
			}
			var sent []string
			fill := func() {
				t.Helper()
				err := idx.FillComments(ctx, gen.Fingerprint(), gen, source, recordingCommentEncoder(&sent), 16, nil, nil)
				require.NoError(t, err)
			}
			key := gen.Fingerprint()
			refresh(1)
			fill()
			query(project.UID, key, issue.UID)
			query(target.UID, key, "")

			// Restoring the body still requires a fresh stamp.
			for _, body := range []string{"intermediate", c.Body} {
				_, _, _, err = store.EditComment(ctx, db.EditCommentParams{IssueID: issue.ID, CommentUID: c.UID, Actor: "tester", Body: body})
				require.NoError(t, err)
				refresh(1)
			}
			refresh(0)
			query(project.UID, key, "")
			fill()
			query(project.UID, key, issue.UID)

			// A project move changes visibility without invalidating the stamp.
			current, err := store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: target.ID, IfMatchRev: current.Revision, Actor: "tester"})
			require.NoError(t, err)
			refresh(1)
			query(project.UID, key, "")
			query(target.UID, key, issue.UID)
			fill()
			require.Equal(t, []string{c.Body, c.Body}, sent)

			source.parent = other.UID
			refresh(1)
			query(target.UID, key, "")
			fill()
			query(target.UID, key, other.UID)
			gen.Model = "second"
			fill()
			query(target.UID, gen.Fingerprint(), other.UID)
			query(target.UID, key, "")
			docs, chunks, err := idx.CommentCountsForTest(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, docs)
			require.Equal(t, 1, chunks)
		})
	}
}

func TestCommentDispatchRevalidatesBatch(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store, idx := openVectorBackend(t, backend)
			idx.SetCommentEmbeddings(true)
			gen := kitvec.Generation{Model: "example", Dimensions: 2}
			key := gen.Fingerprint()
			create := func(name string) (db.Project, db.Issue, db.Comment) {
				project, err := store.CreateProject(ctx, name)
				require.NoError(t, err)
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "topic", Author: "tester"})
				require.NoError(t, err)
				comment, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: name + " comment"})
				require.NoError(t, err)
				return project, issue, comment
			}
			revoked, _, _ := create("revoked")
			edited, issue, comment := create("edited")
			create("allowed")
			_, err := idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			changed := false
			admit := func(ctx context.Context, uid string) (bool, error) {
				if uid == edited.UID && !changed {
					changed = true
					_, _, _, err := store.EditComment(ctx, db.EditCommentParams{IssueID: issue.ID, CommentUID: comment.UID, Body: "replacement", Actor: "tester"})
					return true, err
				}
				return uid != revoked.UID, nil
			}
			var sent []string
			encode := recordingCommentEncoder(&sent)
			err = idx.FillComments(ctx, key, gen, store, encode, 64, []kitvec.BatchOption{kitvec.WithBatchSize(8)}, admit)
			require.NoError(t, err)
			require.Equal(t, []string{"allowed comment"}, sent)
			_, err = idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			err = idx.FillComments(ctx, key, gen, store, encode, 64, nil, nil)
			require.NoError(t, err)
			require.ElementsMatch(t, []string{"allowed comment", "revoked comment", "replacement"}, sent)
		})
	}
}

func TestCommentDispatchDefersAmbiguousTextUntilRefresh(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store, idx := openVectorBackend(t, backend)
			idx.SetCommentEmbeddings(true)
			gen := kitvec.Generation{Model: "example", Dimensions: 2}
			key := gen.Fingerprint()
			var revoked string
			for _, name := range []string{"allowed", "revoked"} {
				project, err := store.CreateProject(ctx, name)
				require.NoError(t, err)
				issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "topic", Author: "tester"})
				require.NoError(t, err)
				_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "same decision"})
				require.NoError(t, err)
				if name == "revoked" {
					revoked = project.UID
				}
			}
			_, err := idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			admit := func(_ context.Context, uid string) (bool, error) { return uid != revoked, nil }
			var sent []string
			fill := func() {
				err := idx.FillComments(ctx, key, gen, store, recordingCommentEncoder(&sent), 64, []kitvec.BatchOption{kitvec.WithBatchSize(1)}, admit)
				require.NoError(t, err)
			}
			fill()
			require.Empty(t, sent)
			docs, chunks, err := idx.CommentCountsForTest(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, docs)
			require.Zero(t, chunks)
			_, err = idx.RefreshCommentMirror(ctx, store, admit)
			require.NoError(t, err)
			fill()
			require.Equal(t, []string{"same decision"}, sent)
			docs, chunks, err = idx.CommentCountsForTest(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, docs)
			require.Equal(t, 1, chunks)
		})
	}
}

func TestCommentMirrorSignedIDs(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			store, idx := openVectorBackend(t, backend)
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "example")
			require.NoError(t, err)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "question", Author: "tester"})
			require.NoError(t, err)
			exec := store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			// Simulate imported keys, including both endpoints of the cursor range.
			ids := []int64{math.MinInt64, -1, 0, math.MaxInt64}
			insert := "INSERT INTO comments (id, uid, issue_id, author, body) "
			if backend == "postgres" {
				insert += "OVERRIDING SYSTEM VALUE "
			}
			for _, id := range ids {
				key, err := uid.New()
				require.NoError(t, err)
				_, err = exec.ExecContext(ctx, insert+"VALUES ($1, $2, $3, 'tester', 'decision')", id, key, issue.ID)
				require.NoError(t, err)
			}
			var after *int64
			for _, id := range ids {
				page, err := store.ListCommentContent(ctx, after, 1)
				require.NoError(t, err)
				require.Len(t, page, 1)
				require.Equal(t, id, page[0].ID)
				after = &page[0].ID
			}
			n, err := idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			require.Zero(t, n, "a newly opened index must ignore comments")
			idx.SetCommentEmbeddings(true)
			n, err = idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			require.Equal(t, len(ids), n)
			n, err = idx.RefreshCommentMirror(ctx, store, nil)
			require.NoError(t, err)
			require.Zero(t, n)
		})
	}
}
