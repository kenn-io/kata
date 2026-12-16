package daemon_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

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
	require.Len(t, out.Status.Pending, 5)
	require.Equal(t, p.AttemptUID, out.Status.Pending["attempt_uid"])
	require.Equal(t, "github:source", out.Status.Pending["source_key"])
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
	require.Equal(t, "github:source", out.Status.Pending["source_key"])
	response, body := postJSON(t, h.server, issueSyncEndpoint(h.project.ID, "github", "publish"), map[string]any{"issue_ref": i.ShortID, "actor": "worker"})
	require.Equal(t, 409, response.StatusCode, string(body))
	require.Contains(t, string(body), "Inspect the provider first.")
	require.Contains(t, string(body), p.AttemptUID)
	require.Contains(t, string(body), "--source-key github:source")
	var pendingError struct {
		Error struct {
			Data map[string]any `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &pendingError))
	require.Equal(t, "github:source", pendingError.Error.Data["source_key"])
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

type sourcePublishFake struct {
	opened  []string
	creates int
}

func (f *sourcePublishFake) OpenPublish(_ context.Context, b db.IssueSyncBinding) (issuesync.PublishSession, error) {
	f.opened = append(f.opened, b.SourceKey)
	return f, nil
}
func (f *sourcePublishFake) Create(ctx context.Context, _ db.Issue, admit func(context.Context) error) (db.IssuePublicationRemote, error) {
	if err := admit(ctx); err != nil {
		return db.IssuePublicationRemote{}, err
	}
	f.creates++
	return db.IssuePublicationRemote{ExternalID: "issue:remote", Status: "open", Version: time.Now().UTC()}, nil
}
func (*sourcePublishFake) ReadCreated(context.Context, db.IssuePublicationRemote) (db.IssuePublicationRemote, error) {
	return db.IssuePublicationRemote{ExternalID: "issue:remote", Status: "open", Version: time.Now().UTC()}, nil
}

func TestIssuePublishSelectsSecondSource(t *testing.T) {
	fake := &sourcePublishFake{}
	h := newGitHubSyncHandlerHarnessWithOpts(t, gitHubSyncHarnessOpts{publishAdapter: fake})
	first, second := enableTwoGitHubSources(t, h)
	issue, _, err := h.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: h.project.ID, Title: "Native", Author: "worker"})
	require.NoError(t, err)
	resp, body := postJSON(t, h.server, issueSyncSourceEndpoint(h.project.ID, "publish", url.Values{"source_key": {second.SourceKey}}), map[string]any{"issue_ref": issue.ShortID, "actor": "worker"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "%s", body)
	var result struct {
		SourceKey  string `json:"source_key"`
		ExternalID string `json:"external_id"`
	}
	decodeJSON(t, body, &result)
	require.Equal(t, second.SourceKey, result.SourceKey)
	require.Equal(t, []string{second.SourceKey}, fake.opened)
	require.Equal(t, 1, fake.creates)
	mapping, err := h.store.ImportMappingBySource(t.Context(), h.project.ID, second.SourceKey, "issue", result.ExternalID)
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)
	require.Equal(t, issue.ID, *mapping.IssueID)
	_, err = h.store.ImportMappingBySource(t.Context(), h.project.ID, first.SourceKey, "issue", result.ExternalID)
	require.ErrorIs(t, err, db.ErrNotFound)
	status, err := h.store.IssueSyncStatusByBinding(t.Context(), first.ID)
	require.NoError(t, err)
	require.Nil(t, status.SyncStartedAt)
}
