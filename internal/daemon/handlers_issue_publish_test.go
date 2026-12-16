package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestIssueSyncHandlersRejectAmbiguousProvider(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	ctx := t.Context()
	issue, _, err := h.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native issue", Author: "worker"})
	require.NoError(t, err)
	_, err = h.store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "github", SourceKey: "github:first", RemoteID: "first", DisplayName: "First", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	writer := h.store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = writer.ExecContext(ctx, `INSERT INTO issue_sync_bindings (project_id, provider, source_key, remote_id, display_name, config_json, interval_seconds) VALUES ($1, $2, $3, $4, $5, $6, $7)`, h.project.ID, "github", "github:second", "second", "Second", `{}`, 60)
	require.NoError(t, err)
	for _, action := range []string{"enable", "disable", "once", "publish", "status"} {
		t.Run(action, func(t *testing.T) {
			var resp *http.Response
			var raw []byte
			if action == "status" {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+issueSyncEndpoint(h.project.ID, "github", action), nil)
				require.NoError(t, reqErr)
				resp, reqErr = http.DefaultClient.Do(req)
				require.NoError(t, reqErr)
				defer func() { _ = resp.Body.Close() }()
				raw, reqErr = io.ReadAll(resp.Body)
				require.NoError(t, reqErr)
			} else {
				body := map[string]any{}
				if action == "enable" {
					body["config"] = map[string]any{"owner": "example", "repo": "example"}
				} else if action == "publish" {
					body["issue_ref"], body["actor"] = issue.ShortID, "worker"
				}
				resp, raw = postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", action), body)
			}
			assertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "issue_sync_project_bound")
		})
	}
}

func TestIssuePublishRejectsInvalidRecoveryRequest(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	body := map[string]any{"issue_ref": "abc4", "actor": "worker", "resolve_not_created": true}
	resp, raw := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), body)
	assertAPIError(t, resp.StatusCode, raw, http.StatusBadRequest, "invalid_publish_request")
}

func TestIssuePublishRestoreAdoptionExplainsDisabledSync(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: h.project.ID, Title: "Native issue", Author: "worker",
	})
	require.NoError(t, err)
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
		ProjectID: h.project.ID, Provider: "github", SourceKey: "github:source", RemoteID: "source",
		DisplayName: "Example source", Config: []byte(`{"host":"github.com","owner":"example-owner","repo":"example-repo","repo_id":123,"title_prefix":true}`), IntervalSeconds: 300,
	})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{
		"issue_ref": issue.ShortID, "actor": "worker", "adopt": "issue-id:example",
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(body))
	require.Contains(t, string(body), "restore_adoption_requires_disabled_binding")
	require.Contains(t, string(body), "Disable sync before adopting a restored issue with --adopt.")
}

func TestIssuePublishStatusConflictAndResolution(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Private title", Body: "Private body", Author: "worker"})
	require.NoError(t, err)
	b, err := h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "github", SourceKey: "github:source", RemoteID: "source", DisplayName: "Example source", Config: []byte(`{"host":"github.com","owner":"example-owner","repo":"example-repo","repo_id":123,"title_prefix":true}`), IntervalSeconds: 300})
	require.NoError(t, err)
	s := h.store.(db.IssuePublicationStore)
	now := time.Now().UTC()
	claim, err := s.ClaimIssuePublication(t.Context(), db.IssuePublicationClaimParams{ProjectID: h.project.ID, IssueID: i.ID, Provider: "github", Now: now, StaleBefore: now.Add(-time.Hour)})
	require.NoError(t, err)
	p, err := s.BeginIssuePublication(t.Context(), claim.Guard, "01K00000000000000000000001")
	require.NoError(t, err)
	_, err = h.store.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{ProjectID: h.project.ID, Provider: "todoist", SourceKey: "todoist:source", RemoteID: "source", DisplayName: "Other source", Config: []byte(`{}`), IntervalSeconds: 300})
	require.NoError(t, err)
	require.NoError(t, s.ReleaseIssuePublication(t.Context(), claim.Guard))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+issueSyncEndpoint(h.project.ID, "github", "status"), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	require.NotContains(t, string(raw), "Private")
	var out struct {
		Status struct {
			Pending map[string]any `json:"pending_publication"`
		}
	}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Status.Pending, 4)
	require.Equal(t, p.AttemptUID, out.Status.Pending["attempt_uid"])
	otherReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.server.URL+issueSyncEndpoint(h.project.ID, "todoist", "status"), nil)
	require.NoError(t, err)
	otherResp, err := http.DefaultClient.Do(otherReq)
	require.NoError(t, err)
	defer func() { _ = otherResp.Body.Close() }()
	otherRaw, err := io.ReadAll(otherResp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, otherResp.StatusCode, string(otherRaw))
	out.Status.Pending = nil
	require.NoError(t, json.Unmarshal(otherRaw, &out))
	require.Equal(t, p.AttemptUID, out.Status.Pending["attempt_uid"])
	require.Equal(t, "github", out.Status.Pending["provider"])
	response, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
	require.Equal(t, 409, response.StatusCode, string(body))
	require.Contains(t, string(body), "Inspect the provider first.")
	require.Contains(t, string(body), p.AttemptUID)
	require.NotContains(t, string(body), "Private")
	_, err = h.store.DisableIssueSyncBindingByID(t.Context(), b.ID)
	require.NoError(t, err)
	// Rerunning a resolution for an older attempt must not hand back a ready
	// command for the newer attempt, whose provider state is uninspected.
	response, body = postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker", "resolve_not_created": true, "attempt": "01K00000000000000000000000", "message": "Inspected an earlier attempt"})
	require.Equal(t, http.StatusConflict, response.StatusCode, string(body))
	var mismatch struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &mismatch), string(body))
	require.Equal(t, "publication_attempt_mismatch", mismatch.Error.Code, string(body))
	require.Contains(t, mismatch.Error.Message, "01K00000000000000000000000")
	require.NotContains(t, string(body), "--attempt "+p.AttemptUID, "a stale resolution must not suggest resolving the newer attempt")
	require.Equal(t, p.AttemptUID, mismatch.Error.Data["attempt_uid"])
	require.Equal(t, i.UID, mismatch.Error.Data["issue_uid"])
	sub := h.broadcaster.Subscribe(daemon.SubFilter{ProjectID: h.project.ID})
	defer sub.Unsub()
	response, body = postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker", "resolve_not_created": true, "attempt": p.AttemptUID, "message": "Inspected source and found no matching item"})
	require.Equal(t, 200, response.StatusCode, string(body))
	require.Contains(t, string(body), "resolved_not_created")
	select {
	case <-sub.Ch:
	default:
		t.Fatal("resolution audit event was not broadcast")
	}
	require.Contains(t, eventTypesFromSink(h.hooks.snapshot()), "issue.publication_resolved")
}

func TestIssuePublishRequiresAttributedPrincipal(t *testing.T) {
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{trustedActorHeader: "X-Example-Actor"})
	resp, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": "abc4", "actor": "forged"})
	assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "actor_header_required")
}
func TestIssuePublishRejectsProjectMismatch(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	p, err := h.store.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Other issue", Author: "worker"})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.UID, "actor": "worker"})
	assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "issue_not_found")
}

func TestIssuePublishRejectsArchivedProject(t *testing.T) {
	h := newGitHubSyncHandlerHarness(t)
	i, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native issue", Author: "worker"})
	require.NoError(t, err)
	_, _, err = h.store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: h.project.ID, Actor: "worker", Force: true})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
	assertAPIError(t, resp.StatusCode, body, http.StatusNotFound, "project_not_found")
}
