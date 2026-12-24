package projectapi_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/rootbridge"
)

func purgeProjectPath(projectID int64) string {
	return fmt.Sprintf("/api/v1/projects/%d/actions/purge", projectID)
}

// TestPurgeProjectHandler_PurgesArchived exercises the purgeProject route
// across the happy path and every gated failure. Each subtest bootstraps its
// own server so project state never leaks between cases.
func TestPurgeProjectHandler_PurgesArchived(t *testing.T) {
	t.Run("archived project purges and frees the name", func(t *testing.T) {
		h, pid := daemontest.BootstrapProject(t)
		ts := h.Ts.(*httptest.Server)
		daemontest.ArchiveProject(t, h, pid, false)

		resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			map[string]string{"X-Kata-Confirm": "PURGE kata"},
			map[string]any{"actor": "tester"})
		require.Equalf(t, 200, resp.Status, "purge status: %s", string(resp.Body))

		var body struct {
			ProjectPurgeLog struct {
				ProjectName string `json:"project_name"`
			} `json:"project_purge_log"`
		}
		require.NoError(t, json.Unmarshal(resp.Body, &body), string(resp.Body))
		assert.Equal(t, "kata", body.ProjectPurgeLog.ProjectName)

		_, err := h.DB().ProjectByNameIncludingArchived(t.Context(), "kata")
		assert.True(t, errors.Is(err, db.ErrNotFound),
			"name should be freed after purge, got err=%v", err)
	})

	t.Run("re-purging a gone project returns 404", func(t *testing.T) {
		h, pid := daemontest.BootstrapProject(t)
		ts := h.Ts.(*httptest.Server)
		daemontest.ArchiveProject(t, h, pid, false)

		first := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			map[string]string{"X-Kata-Confirm": "PURGE kata"},
			map[string]any{"actor": "tester"})
		require.Equalf(t, 200, first.Status, "first purge: %s", string(first.Body))

		second := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			map[string]string{"X-Kata-Confirm": "PURGE kata"},
			map[string]any{"actor": "tester"})
		daemontest.AssertAPIError(t, second.Status, second.Body, 404, "not_found")
	})

	t.Run("active project with correct confirm returns 409", func(t *testing.T) {
		h, pid := daemontest.NewServerWithLocalWorkspace(t, "review notes")
		ts := h.Ts.(*httptest.Server)

		resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			map[string]string{"X-Kata-Confirm": "PURGE review notes"},
			map[string]any{"actor": "tester"})
		envelope := daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "project_not_archived")
		require.Contains(t, envelope.Error.Hint, fmt.Sprintf("`kata projects remove id:%d`", pid))
	})

	t.Run("missing confirm header returns 412", func(t *testing.T) {
		h, pid := daemontest.BootstrapProject(t)
		ts := h.Ts.(*httptest.Server)
		daemontest.ArchiveProject(t, h, pid, false)

		resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			nil, map[string]any{"actor": "tester"})
		daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_required")
	})

	t.Run("wrong confirm header returns 412", func(t *testing.T) {
		h, pid := daemontest.BootstrapProject(t)
		ts := h.Ts.(*httptest.Server)
		daemontest.ArchiveProject(t, h, pid, false)

		resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
			map[string]string{"X-Kata-Confirm": "PURGE wrong-name"},
			map[string]any{"actor": "tester"})
		daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_mismatch")
	})

	for _, tc := range []struct {
		role         string
		hubURL       string
		hubProjectID int
	}{
		{role: "hub"},
		{role: "spoke", hubURL: "https://hub.example", hubProjectID: 1},
	} {
		t.Run("federated "+tc.role, func(t *testing.T) {
			h, pid := daemontest.NewServerWithLocalWorkspace(t, "review notes")
			ts := h.Ts.(*httptest.Server)
			daemontest.ArchiveProject(t, h, pid, false)
			_, err := h.DB().ExecContext(t.Context(),
				`INSERT INTO federation_bindings(project_id, role, hub_url, hub_project_id, hub_project_uid, enabled, push_enabled)
				 VALUES(?, ?, ?, ?, '0000000000000000000000000A', 1, 0)`, pid, tc.role, tc.hubURL, tc.hubProjectID)
			require.NoError(t, err)

			resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
				map[string]string{"X-Kata-Confirm": "PURGE review notes"},
				map[string]any{"actor": "tester"})
			envelope := daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "project_federated")
			assert.Equal(t, tc.role, envelope.Error.Data["role"])
			if tc.role == "spoke" {
				require.Contains(t, envelope.Error.Hint, fmt.Sprintf("`kata federation leave id:%d`", pid))
			}
		})
	}
}

func TestPurgeProjectHandler_RequiresExternalRootsToBeUnboundFirst(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t, func(cfg *httpd.Config) {
		cfg.ExternalRootService = rootbridge.NewService(cfg.DB, nil, nil)
	})
	ts := h.Ts.(*httptest.Server)
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid, Title: "Bound issue", Author: "tester",
	})
	require.NoError(t, err)
	binding, _, err := h.DB().CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: pid, IssueID: issue.ID,
		ConnectorInstance: "example", ExternalRootKey: "root-project-purge-guard",
		ExternalAccountKey: "example-account", Actor: "integration-admin",
		ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	daemontest.ArchiveProject(t, h, pid, true)

	resp := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
		map[string]string{"X-Kata-Confirm": "PURGE kata"},
		map[string]any{"actor": "tester"})

	daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "external_root_content_owned")
	_, err = h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	retainedBinding, err := h.DB().ExternalRootBindingByID(t.Context(), binding.ID)
	require.NoError(t, err)
	assert.True(t, retainedBinding.Active)

	bridgePath := fmt.Sprintf("/api/v1/projects/%d/issues/%s/bridge?actor=tester", pid, issue.ShortID)
	unbindStatus, unbindBody := daemontest.RequestExternalRootJSON(t, ts.URL, http.MethodDelete, bridgePath, nil)
	require.Equal(t, http.StatusOK, unbindStatus, string(unbindBody))

	resp = daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
		map[string]string{"X-Kata-Confirm": "PURGE kata"},
		map[string]any{"actor": "tester"})
	require.Equal(t, http.StatusOK, resp.Status, string(resp.Body))
	_, err = h.DB().ProjectByID(t.Context(), pid)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

// TestPurgeProjectHandler_BroadcastsResetToScopedSubscribers locks in the
// SubFilter scoping the purge depends on: a global subscriber and a subscriber
// scoped to the purged project both receive the reset frame, while a subscriber
// scoped to an unrelated project receives nothing.
func TestPurgeProjectHandler_BroadcastsResetToScopedSubscribers(t *testing.T) {
	bcast := httpd.NewEventBroadcaster()
	h, pid := daemontest.BootstrapProject(t, daemontest.WithBroadcaster(bcast))
	ts := h.Ts.(*httptest.Server)

	// Seed an event so the purge reserves a reset cursor.
	resp, bs := daemontest.PostJSON(t, ts, fmt.Sprintf("/api/v1/projects/%d/issues", pid),
		map[string]any{"actor": "tester", "title": "doomed"})
	require.Equalf(t, 200, resp.StatusCode, "seed issue: %s", string(bs))

	daemontest.ArchiveProject(t, h, pid, true)

	globalSub := bcast.Subscribe(httpd.SubFilter{})
	defer globalSub.Unsub()
	purgedSub := bcast.Subscribe(httpd.SubFilter{ProjectID: pid})
	defer purgedSub.Unsub()
	otherSub := bcast.Subscribe(httpd.SubFilter{ProjectID: pid + 1000})
	defer otherSub.Unsub()

	purge := daemontest.PostWithHeader(t, ts, purgeProjectPath(pid),
		map[string]string{"X-Kata-Confirm": "PURGE kata"},
		map[string]any{"actor": "tester"})
	require.Equalf(t, 200, purge.Status, "purge status: %s", string(purge.Body))

	globalMsg := daemontest.ReceiveMsg(t, globalSub.Ch, time.Second, "global reset")
	assert.Equal(t, httpd.StreamKindReset, globalMsg.Kind)
	assert.Equal(t, pid, globalMsg.ProjectID)
	assert.NotZero(t, globalMsg.ResetID)

	purgedMsg := daemontest.ReceiveMsg(t, purgedSub.Ch, time.Second, "purged-project reset")
	assert.Equal(t, httpd.StreamKindReset, purgedMsg.Kind)
	assert.Equal(t, pid, purgedMsg.ProjectID)
	assert.NotZero(t, purgedMsg.ResetID)

	daemontest.AssertNoReceive(t, otherSub.Ch, 100*time.Millisecond, "unrelated-project reset") //nolint:kennlint // deadlinetest: bounded absence checks that purge sends no reset to an unrelated project
}
