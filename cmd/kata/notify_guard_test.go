package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestNotifyNoReplaceReportsHeldRequest(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "review the callback")
	runCLIAs(t, env, dir, "agent-a", "notify", ref, "--to", "reviewer", "--message", "first pass")

	_, err := runCLICapture(t, env, dir, "--as", "agent-b", "notify", ref, "--to", "reviewer", "--message", "second pass", "--no-replace")
	cli := requireCLIError(t, err, ExitConflict)
	assert.Equal(t, "notification_held", cli.Code)
	assert.Contains(t, cli.Hint, "--no-replace")
}

func TestNotifyClearIfFromLeavesOtherSendersRequest(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "review the callback")
	runCLIAs(t, env, dir, "agent-a", "notify", ref, "--to", "reviewer", "--message", "first pass")

	out := runCLIAs(t, env, dir, "agent-b", "notify", ref, "--to", "reviewer", "--clear", "--if-from", "agent-b")
	assert.Contains(t, out, "left unchanged")
}

func TestNotifyGuardFlagsRejectOldDaemon(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "review the callback")
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.77.0"}`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path != "/api/v1/projects/resolve" {
			writes.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	old := *env
	old.URL = server.URL
	for _, args := range [][]string{
		{"--message", "m", "--no-replace"},
		{"--clear", "--if-from", "agent-a"},
	} {
		_, err := runCLICapture(t, &old, dir, append([]string{"notify", ref, "--to", "reviewer"}, args...)...)
		require.ErrorContains(t, err, "requires daemon API 0.78.0")
	}
	assert.Zero(t, writes.Load())
}

func TestNotificationAPIErrorShowsStoredFederatedSender(t *testing.T) {
	const stored = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	body := []byte(`{"status":409,"error":{"code":"notification_held","message":"held","data":{"from":"` + stored + `","message":"first pass"}}}`)

	cli := notificationAPIError(http.StatusConflict, body)

	assert.Equal(t, "held: from "+stored+": first pass", cli.Message)
}

func TestNotifyClearIfFromOnClosedIssue(t *testing.T) {
	env, dir, _, ref := setupWorkspaceWithIssue(t, "closed request")
	runCLIAs(t, env, dir, "worker", "notify", ref, "--to", "reader", "--message", "look")
	runCLIAs(t, env, dir, "worker", "close", ref, "--done", "--message", "completed the requested work and checked its focused behavior", "--commit", "deadbeef")
	out := runCLIAs(t, env, dir, "worker", "notify", ref, "--to", "reader", "--clear", "--if-from", "worker")
	assert.Contains(t, out, "cleared")
	metadata := notificationMetadata(t, issueMetadataJSON(t, runCLI(t, env, dir, "--json", "show", ref)))
	assert.NotContains(t, metadata, "notify.cmVhZGVy")
}

func TestNotifyClearIfFromUsesMetadataGuard(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "guarded clear", Author: "worker"})
	require.NoError(t, err)
	ref := issue.ShortID
	const sender = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	const slot = `{"from":"Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]","message":"look"}`
	key := notificationMetadataKey("reader")
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{key: jsontext.Value(slot)}})
	require.NoError(t, err)
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var reads, writes atomic.Int32
	var patchBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/notifications/clear") {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/"+ref) {
			reads.Add(1)
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/metadata") {
			writes.Add(1)
			patchBody, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(patchBody))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	proxied := *env
	proxied.URL = server.URL
	out, err := runCLICapture(t, &proxied, dir, "notify", ref, "--to", "reader", "--clear", "--if-from", "Ana")
	require.NoError(t, err)
	require.Contains(t, out, "left unchanged")
	require.Zero(t, writes.Load())
	out, err = runCLICapture(t, &proxied, dir, "notify", ref, "--to", "reader", "--clear", "--if-from", sender)
	require.NoError(t, err)
	require.Contains(t, out, "cleared")
	require.GreaterOrEqual(t, reads.Load(), int32(2))
	require.Equal(t, int32(1), writes.Load())
	var patch struct {
		Patch map[string]jsontext.Value `json:"patch"`
		Guard struct {
			Key     string `json:"key"`
			IfValue string `json:"if_value"`
		} `json:"guard"`
	}
	require.NoError(t, json.Unmarshal(patchBody, &patch))
	require.JSONEq(t, "null", string(patch.Patch[key]))
	require.Equal(t, key, patch.Guard.Key)
	require.JSONEq(t, slot, patch.Guard.IfValue)
}

func TestNotifyClearIfFromScopedReferences(t *testing.T) {
	env, dir, pid := setupCLIWorkspaceOptions(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Scoped issue", Author: "worker"})
	require.NoError(t, err)
	outside, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Outside issue", Author: "worker"})
	require.NoError(t, err)
	hidden, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: outside.ID, Author: "lead", Body: "Hidden"})
	require.NoError(t, err)
	visible, _, err := env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: root.ID, Author: "lead", Body: "Visible"})
	require.NoError(t, err)
	expiry := time.Now().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "worker-token")
	key := notificationMetadataKey("reader")
	for _, tc := range []struct {
		name, ref string
		changed   bool
	}{{"hidden", hidden.UID, false}, {"visible", visible.UID, true}} {
		t.Run(tc.name, func(t *testing.T) {
			slot := jsontext.Value(fmt.Sprintf(`{"from":"lead","message":"look","re":%q}`, tc.ref))
			_, err := env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: root.ID, Actor: "lead", Patch: map[string]jsontext.Value{key: slot}})
			require.NoError(t, err)
			out, err := runCLICapture(t, env, dir, "notify", root.ShortID, "--to", "reader", "--clear", "--if-from", "lead")
			require.NoError(t, err)
			issue, err := env.DB.IssueByID(t.Context(), root.ID)
			require.NoError(t, err)
			metadata := notificationMetadata(t, jsontext.Value(issue.Metadata))
			if tc.changed {
				require.Contains(t, out, "cleared")
				require.NotContains(t, metadata, key)
			} else {
				require.Contains(t, out, "left unchanged")
				require.JSONEq(t, string(slot), metadata[key])
			}
		})
	}
}
