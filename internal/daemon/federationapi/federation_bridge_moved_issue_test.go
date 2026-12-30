package federationapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
)

type movedIssue struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Title       string `json:"title"`
	ProjectName string `json:"project_name"`
}

// A task moved to a private project while the bridge was disconnected stays
// there after reconnecting, with the text written there. The hub keeps its own
// copy and learns nothing about the move, the private text or later comments.
func TestFederationBridgeReconnectLeavesMovedIssuesInPlace(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	store := daemontest.OpenReplicaServiceStore(t)
	local := newBridgeLocalDaemon(t, store, hub.catalog(hub.root.Server.URL))
	connect := func(preflight bool) []movedIssue {
		code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, preflight), bridgeOwnerHeaders)
		require.Equal(t, http.StatusOK, code, string(raw))
		var body struct {
			MovedIssues []movedIssue `json:"moved_issues"`
		}
		require.NoError(t, json.Unmarshal(raw, &body))
		return body.MovedIssues
	}
	shared := func() db.Project {
		project, err := store.ProjectByUID(ctx, hub.root.Private.UID)
		require.NoError(t, err)
		return project
	}
	sync := func() {
		t.Helper()
		binding, err := store.FederationBindingByProject(ctx, shared().ID)
		require.NoError(t, err)
		credential, found, err := config.DefaultFederationCredentialStore().FederationCredential(ctx, hub.root.Private.UID)
		require.NoError(t, err)
		require.True(t, found)
		require.NoError(t, federation.SyncFederationOnce(ctx, store, binding, credential))
	}
	require.Empty(t, connect(false))
	sync()
	fromSpoke, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared().ID, Title: "Created on the spoke", Body: "spoke text", Author: "local-member"})
	require.NoError(t, err)
	staying, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared().ID, Title: "Stays shared", Author: "local-member"})
	require.NoError(t, err)
	sync()
	code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges/shared-replica/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))

	private, err := store.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	offline, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared().ID, Title: "Created while disconnected", Author: "local-member"})
	require.NoError(t, err)
	body := "private text"
	var want []movedIssue
	for _, uid := range []string{hub.root.Issue.UID, fromSpoke.UID, offline.UID} {
		issue, err := store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: issue.ProjectID, ToProjectID: private.ID, IfMatchRev: issue.Revision, Actor: "local-member"})
		require.NoError(t, err)
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "local-member"})
		require.NoError(t, err)
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "local-member", Body: "private comment"})
		require.NoError(t, err)
		want = append(want, movedIssue{UID: uid, ShortID: moved.NewShortID, Title: issue.Title, ProjectName: private.Name})
	}

	require.ElementsMatch(t, want, connect(true), "preflight lists the tasks before anything changes")
	require.ElementsMatch(t, want, connect(false))
	sync()
	// A purge on the hub makes the bridge install a second, newer baseline.
	purged, _, err := hub.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.root.Private.ID, Title: "Purged later", Author: "member"})
	require.NoError(t, err)
	sync()
	_, err = hub.store.PurgeIssue(ctx, purged.ID, "admin", nil)
	require.NoError(t, err)
	sync()

	for _, item := range want {
		issue, err := store.IssueByUID(ctx, item.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, private.ID, issue.ProjectID, item.Title)
		require.Equal(t, body, issue.Body)
		require.Equal(t, item.ShortID, issue.ShortID)
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "local-member", Body: "comment after reconnecting"})
		require.NoError(t, err)
		comments, err := store.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 2)
	}
	sync()
	still, err := store.IssueByUID(ctx, staying.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, shared().ID, still.ProjectID)

	for uid, text := range map[string]string{hub.root.Issue.UID: hub.root.Issue.Body, fromSpoke.UID: "spoke text"} {
		issue, err := hub.store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err, "the hub keeps its copy")
		require.Equal(t, hub.root.Private.ID, issue.ProjectID)
		require.Equal(t, text, issue.Body)
		comments, err := hub.store.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Empty(t, comments)
	}
	_, err = hub.store.IssueByUID(ctx, offline.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound, "the hub never hears of a task it did not have")

	// The project that holds the tasks cannot be shared.
	code, _, raw = local.Request(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/federation/enable", private.ID), "", map[string]any{"actor": "local-member"}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusConflict, code, string(raw))
	require.Contains(t, string(raw), `"private_issues"`)
	require.Contains(t, string(raw), "disconnect shared-replica first")
}

// A task that returns to the shared project before a reconnect brings along
// what was written while it was private.
func TestFederationBridgeReconnectPublishesReturnedIssues(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	hub := newBridgeHubFixture(t)
	store := daemontest.OpenReplicaServiceStore(t)
	local := newBridgeLocalDaemon(t, store, hub.catalog(hub.root.Server.URL))
	reconnect := func() db.Project {
		t.Helper()
		code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges", "", bridgeConnectBody(hub.root.Private.Name, false), bridgeOwnerHeaders)
		require.Equal(t, http.StatusOK, code, string(raw))
		shared, err := store.ProjectByUID(ctx, hub.root.Private.UID)
		require.NoError(t, err)
		credential, found, err := config.DefaultFederationCredentialStore().FederationCredential(ctx, shared.UID)
		require.NoError(t, err)
		require.True(t, found)
		for range 2 {
			binding, err := store.FederationBindingByProject(ctx, shared.ID)
			require.NoError(t, err)
			require.NoError(t, federation.SyncFederationOnce(ctx, store, binding, credential))
		}
		return shared
	}
	disconnect := func() {
		t.Helper()
		code, _, raw := local.Request(t, http.MethodPost, "/api/v1/federation/bridges/shared-replica/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
		require.Equal(t, http.StatusOK, code, string(raw))
	}
	move := func(issueUID string, from, to db.Project) {
		t.Helper()
		issue, err := store.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: issue.Revision, Actor: "local-member"})
		require.NoError(t, err)
	}
	shared := reconnect()
	disconnect()
	private, err := store.CreateProject(ctx, "private-project")
	require.NoError(t, err)
	offline, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "Created while disconnected", Author: "local-member"})
	require.NoError(t, err)
	body := "private text"
	uids := []string{hub.root.Issue.UID, offline.UID}
	for _, uid := range uids {
		move(uid, shared, private)
		issue, err := store.IssueByUID(ctx, uid, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "local-member"})
		require.NoError(t, err)
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "local-member", Body: "private comment"})
		require.NoError(t, err)
	}
	// Reconnecting and disconnecting in between must not lose what was held back.
	reconnect()
	disconnect()
	for _, uid := range uids {
		move(uid, private, shared)
	}
	reconnect()
	for name, side := range map[string]db.Storage{"hub": hub.store, "spoke": store} {
		for _, uid := range uids {
			issue, err := side.IssueByUID(ctx, uid, db.IncludeDeletedNo)
			require.NoError(t, err, name)
			require.Equal(t, shared.UID, issue.ProjectUID, name)
			require.Equal(t, body, issue.Body, name)
			comments, err := side.CommentsByIssue(ctx, issue.ID)
			require.NoError(t, err)
			require.Len(t, comments, 1, name)
		}
	}
}
