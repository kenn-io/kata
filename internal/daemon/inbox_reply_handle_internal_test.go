package daemon

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/notification"
)

func TestInboxReplyUsesCurrentCommentHandle(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := createScopedAuthIssue(t, store, project.ID, "Request", nil)
	other := createScopedAuthIssue(t, store, project.ID, "Other", nil)
	reply, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "sender", Body: "Reply"})
	require.NoError(t, err)
	reply.UID = "01AAAAAAAAAAAAAAAAAAABCDEF"
	_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, reply.UID, reply.ID)
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "sender", Patch: map[string]jsontext.Value{
		notification.MetadataKey("reader"): jsontext.Value(fmt.Sprintf(`{"from":"sender","message":"latest: reply c:abcdef by sender","kind":"reply","re":%q}`, reply.UID)),
	}})
	require.NoError(t, err)
	collision, _, err := store.CreateComment(t.Context(), db.CreateCommentParams{IssueID: other.ID, Author: "sender", Body: "Collision"})
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `UPDATE comments SET uid=? WHERE id=?`, "01BBBBBBBBBBBBBBBBBBABCDEF", collision.ID)
	require.NoError(t, err)
	server := NewServer(ServerConfig{DB: store, StartedAt: time.Now(), InsecureReadonly: true})
	response := httptest.NewRecorder()
	server.baseHandler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/inbox?for=reader", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "latest: reply c:aabcdef by sender")
}
