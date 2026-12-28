package issueapi

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

// A keyed request cannot change either endpoint or kind while keeping its
// original receipt; every field is independently framed by JSON encoding.
func FuzzTypedCommentFingerprint(f *testing.F) {
	f.Add("body", "reviewer", byte(0), byte(0))
	f.Add("body\x00author", "", byte(1), byte(1))
	f.Fuzz(func(t *testing.T, body, tm string, targetIndex, kindIndex byte) {
		// HTTP JSON input is valid UTF-8; canonical targets/kinds are ASCII.
		if !utf8.ValidString(body) || !utf8.ValidString(tm) {
			return
		}
		targets := []string{"01AAAAAAAAAAAAAAAAAAAAAAAA", "01BBBBBBBBBBBBBBBBBBBBBBBB"}
		kinds := []string{"reply", "confirm", "refute", "supersede"}
		target, otherTarget := targets[int(targetIndex)%len(targets)], targets[(int(targetIndex)+1)%len(targets)]
		kind, otherKind := kinds[int(kindIndex)%len(kinds)], kinds[(int(kindIndex)+1)%len(kinds)]
		a := commentIdempotencyFingerprint("issue", "worker", body, tm, target, kind)
		b := commentIdempotencyFingerprint("issue", "worker", body, tm, otherTarget, kind)
		c := commentIdempotencyFingerprint("issue", "worker", body, tm, target, otherKind)
		if a == b || a == c {
			t.Fatal("changed reply identity reused fingerprint")
		}
	})
}

func TestTypedReplyTargetMembershipFence(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, store, project.ID, "Root", nil)
	source := testfix.CreateIssue(t, store, project.ID, "Source", &root)
	target := testfix.CreateIssue(t, store, project.ID, "Target", &root)
	finding, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: target.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	ctx := httpd.WithPrincipal(t.Context(), httpd.PrincipalFromAPIToken(testfix.CreateScopedToken(t, store, project, root)))
	handler := httpd.WithScopedPrincipalRevalidation(slog.Default(), store, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		require.NoError(t, httpd.AuthorizeIssueScopedIssue(r.Context(), store, source))
		require.NoError(t, httpd.AuthorizeIssueScopedIssue(r.Context(), store, target))
		parent, err := store.ParentOf(t.Context(), target.ID)
		require.NoError(t, err)
		require.NoError(t, store.DeleteLinkByID(t.Context(), parent.ID))
		_, _, err = store.CreateComment(r.Context(), db.CreateCommentParams{IssueID: source.ID, Author: "worker", Body: "Answer", ReplyToUID: finding.UID, ReplyKind: "reply", ValidateReply: true})
		require.Error(t, err)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil).WithContext(ctx))
	comments, err := store.CommentsByIssue(t.Context(), source.ID)
	require.NoError(t, err)
	require.Empty(t, comments)
}
