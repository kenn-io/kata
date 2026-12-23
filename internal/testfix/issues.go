package testfix

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

// OpenStore opens a fresh SQLite store with KATA_HOME set to its own empty
// directory. It does not flush commits to disk, because fixtures that seed a
// thousand issues spend most of their time there. The store closes when the
// test ends.
func OpenStore(t *testing.T) *sqlitestore.Store {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_TEST_FAST_SQLITE", "1")
	store, err := OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// CreateIssue creates an issue, under parent when parent is not nil.
func CreateIssue(t *testing.T, store db.Storage, projectID int64, title string, parent *db.Issue) db.Issue {
	t.Helper()
	params := db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "coordinator"}
	if parent != nil {
		params.Links = []db.InitialLink{{Type: "parent", ToNumber: parent.ID}}
	}
	issue, _, err := store.CreateIssue(t.Context(), params)
	require.NoError(t, err)
	return issue
}

// CreateScopedToken creates a one-hour token limited to root and its subtree.
func CreateScopedToken(t *testing.T, store db.Storage, project db.Project, root db.Issue) db.APIToken {
	t.Helper()
	expiresAt := time.Now().UTC().Add(time.Hour)
	token, _, err := store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "scoped-authorization-test-token", Actor: "worker-a",
		AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	return token
}

// LateReplyTarget is a comment that replied to a comment UID before that
// target existed. The target now sits on its own issue below the same root.
type LateReplyTarget struct {
	Store        *sqlitestore.Store
	Token        db.APIToken // limited to the root issue
	Project      db.Project
	Source       db.Issue
	Event        db.Event // the reply, which names no related issue
	ParentLinkID int64    // links the target's issue to the root
	TargetUID    string
}

// NewLateReplyTarget creates a LateReplyTarget in a fresh store.
func NewLateReplyTarget(t *testing.T) LateReplyTarget {
	t.Helper()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := CreateIssue(t, store, project.ID, "Root", nil)
	source := CreateIssue(t, store, project.ID, "Reply source", &root)
	targetIssue := CreateIssue(t, store, project.ID, "Reply target", &root)
	parent, err := store.ParentOf(t.Context(), targetIssue.ID)
	require.NoError(t, err)
	targetUID := "01EEEEEEEEEEEEEEEEEEEEEEEE"
	_, event, err := store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: source.ID, Author: "worker-a", Body: "Reply before target",
		ReplyToUID: targetUID, ReplyKind: "reply",
	})
	require.NoError(t, err)
	require.Nil(t, event.RelatedIssueID)
	require.Nil(t, event.RelatedIssueUID)
	_, err = store.ExecContext(t.Context(),
		`INSERT INTO comments(uid, issue_id, author, body) VALUES (?, ?, ?, ?)`,
		targetUID, targetIssue.ID, "worker-a", "Late target comment")
	require.NoError(t, err)
	return LateReplyTarget{
		Store: store, Token: CreateScopedToken(t, store, project, root), Project: project,
		Source: source, Event: event, ParentLinkID: parent.ID, TargetUID: targetUID,
	}
}
