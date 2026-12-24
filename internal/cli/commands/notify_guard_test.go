package commands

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

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestNotifyNoReplaceReportsHeldRequest(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "review the callback")
	clitest.RunCLIAs(t, env, dir, "agent-a", "notify", ref, "--to", "reviewer", "--message", "first pass")

	_, err := clitest.RunCLICapture(t, env, dir, "--as", "agent-b", "notify", ref, "--to", "reviewer", "--message", "second pass", "--no-replace")
	cli := clitest.RequireCLIError(t, err, cli.ExitConflict)
	assert.Equal(t, "notification_held", cli.Code)
	assert.Contains(t, cli.Hint, "--no-replace")
}

func TestNotifyNoReplaceRejectsOldDaemon(t *testing.T) {
	env, dir, _, ref := clitest.SetupWorkspaceWithIssue(t, "review the callback")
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
	_, err = clitest.RunCLICapture(t, &old, dir, "notify", ref, "--to", "reviewer", "--message", "m", "--no-replace")
	require.ErrorContains(t, err, "requires daemon API 0.78.0")
	assert.Zero(t, writes.Load())
}

func TestNotificationAPIErrorShowsStoredFederatedSender(t *testing.T) {
	const stored = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	body := []byte(`{"status":409,"error":{"code":"notification_held","message":"held","data":{"from":"` + stored + `","message":"first pass"}}}`)

	cli := notificationAPIError(http.StatusConflict, body)

	assert.Equal(t, "held: from "+stored+": first pass", cli.Message)
}

func TestNotifyClearIfFromUsesMetadataGuard(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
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
	var writes, reads atomic.Int32
	var patchBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/metadata") {
			writes.Add(1)
			patchBody, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(patchBody))
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/"+ref) {
			reads.Add(1)
		}
		// Keep the fixture request owner-local through the proxy.
		r.Host = target.Host
		r.Header["X-Forwarded-For"] = nil
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	proxied := *env
	proxied.URL = server.URL
	out, err := clitest.RunCLICapture(t, &proxied, dir, "notify", ref, "--to", "reader", "--clear", "--if-from", "Ana")
	require.NoError(t, err)
	require.Contains(t, out, "left unchanged")
	require.Zero(t, writes.Load())
	require.Equal(t, int32(1), reads.Load(), "an unchanged clear should reuse its first snapshot")
	out, err = clitest.RunCLICapture(t, &proxied, dir, "notify", ref, "--to", "reader", "--clear", "--if-from", sender)
	require.NoError(t, err)
	require.Contains(t, out, "cleared")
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

func TestNotifyClearIfFromMatchesTeammate(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspace(t)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: pid, Title: "Teammate request", Author: "worker"})
	require.NoError(t, err)
	key := notificationMetadataKey("reader")
	slot := jsontext.Value(`{"from":"lead","teammate":"reviewer","message":"replacement"}`)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "lead", Patch: map[string]jsontext.Value{key: slot}})
	require.NoError(t, err)
	for _, from := range []string{"lead/tester", "lead/reviewer"} {
		out, err := clitest.RunCLICapture(t, env, dir, "notify", issue.ShortID, "--to", "reader", "--clear", "--if-from", from)
		require.NoError(t, err)
		require.Contains(t, out, "left unchanged")
	}
	stored, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.JSONEq(t, string(slot), notificationMetadata(t, jsontext.Value(stored.Metadata))[key])
	out, err := clitest.RunCLICapture(t, env, dir, "notify", issue.ShortID, "--to", "reader", "--clear", "--if-from", "lead")
	require.NoError(t, err)
	require.Contains(t, out, "cleared")
}

func TestNotifyClearIfFromScopedReferences(t *testing.T) {
	env, dir, pid := clitest.SetupCLIWorkspaceOptions(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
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
			out, err := clitest.RunCLICapture(t, env, dir, "notify", root.ShortID, "--to", "reader", "--clear", "--if-from", "lead")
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
