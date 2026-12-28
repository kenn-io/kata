package issueapi_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type pendingRelayPurgeStore struct{ db.Storage }

func (s pendingRelayPurgeStore) PurgeIssue(context.Context, int64, string, *string) (db.PurgeLog, error) {
	return db.PurgeLog{}, db.ErrFederationResetBlockedByPendingPush
}

// The native purge guard retains pending artifact bytes. Its owner-facing
// route must report a retryable conflict rather than an internal failure.
func TestPurge_PendingRelayDeliveryIsConflict(t *testing.T) {
	h, projectID := daemontest.BootstrapProject(t, func(cfg *httpd.Config) {
		cfg.DB = pendingRelayPurgeStore{cfg.DB}
	})
	issue, _, err := h.DB().CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projectID, Title: "Pending delivery", Author: "member"})
	require.NoError(t, err)
	response := daemontest.PostWithHeader(t, h.Ts.(*httptest.Server), daemontest.IssueURLRef(projectID, issue.ShortID, "actions/purge"), map[string]string{"X-Kata-Confirm": confirmHeader(t, h, projectID, issue.ID, "PURGE")}, map[string]any{"actor": "member"})
	daemontest.AssertAPIError(t, response.Status, response.Body, http.StatusConflict, "federation_pending_delivery")
	_, err = h.DB().IssueByUID(t.Context(), issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
}

// confirmHeader builds the X-Kata-Confirm value for an issue. After Task 11
// the daemon expects "<verb> <project>#<short_id>" rather than the old
// "<verb> #N" form.
func confirmHeader(t *testing.T, h *daemontest.HttptestServerHandle, projectID, issueID int64, verb string) string {
	t.Helper()
	issue, err := h.DB().IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	project, err := h.DB().ProjectByID(t.Context(), projectID)
	require.NoError(t, err)
	return verb + " " + project.Name + "#" + issue.ShortID
}

func TestDelete_RequiresConfirmHeader(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		nil, // no header
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_required")
}

func TestDelete_RejectsWrongConfirmValue(t *testing.T) {
	_, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": "DELETE kata#zzzz"}, // wrong short_id
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_mismatch")
}

func TestDelete_AcceptsCorrectConfirmAndSoftDeletes(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "DELETE")},
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp.Status, string(resp.Body))
	assert.Contains(t, string(resp.Body), `"changed":true`)
	assert.Contains(t, string(resp.Body), `"issue.soft_deleted"`)

	// show without include_deleted now 404s.
	respShow, bs := daemontest.GetStatusBody(t, ts, daemontest.IssueURL(pid, num, ""))
	require.Equal(t, 404, respShow.StatusCode, string(bs))
}

func TestDestructiveActionsRecordTheReason(t *testing.T) {
	const reason = "duplicate of the import task"
	t.Run("delete", func(t *testing.T) {
		h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
		daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, issueID, "actions/delete"),
			map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, issueID, "DELETE")},
			map[string]any{"actor": "agent", "reason": reason}))
		events, err := h.DB().EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: pid, Types: []string{"issue.soft_deleted"}, Limit: 10})
		require.NoError(t, err)
		require.Len(t, events, 1)
		var payload struct {
			Reason string `json:"reason"`
		}
		require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
		assert.Equal(t, reason, payload.Reason)
	})
	t.Run("purge", func(t *testing.T) {
		h, ts, pid, issueID := daemontest.BootstrapProjectWithIssue(t)
		daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, issueID, "actions/purge"),
			map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, issueID, "PURGE")},
			map[string]any{"actor": "agent", "reason": reason}))
		var stored *string
		require.NoError(t, h.DB().QueryRowContext(t.Context(), `SELECT reason FROM purge_log`).Scan(&stored))
		require.NotNil(t, stored)
		assert.Equal(t, reason, *stored)
	})
}

func TestDelete_RequiresAdministratorToUnbindExternalRootFirst(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), num)
	require.NoError(t, err)
	binding, _, err := h.DB().CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: pid, IssueID: issue.ID,
		ConnectorInstance: "example", ExternalRootKey: "root-delete-guard",
		ExternalAccountKey: "example-account", Actor: "integration-admin",
		ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "DELETE")},
		map[string]any{"actor": "agent"})

	env := daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "external_root_content_owned")
	assert.Equal(t, "the issue is bound to an external root", env.Error.Message)
	assert.Equal(t, "run kata bridge unbind 'kata#"+issue.ShortID+"' before deleting or purging it", env.Error.Hint)
	retainedIssue, err := h.DB().IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Nil(t, retainedIssue.DeletedAt)
	retainedBinding, err := h.DB().ExternalRootBindingByID(t.Context(), binding.ID)
	require.NoError(t, err)
	assert.True(t, retainedBinding.Active)
}

func TestDelete_AlreadyDeletedIsNoOp(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	hdr := confirmHeader(t, h, pid, num, "DELETE")
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": hdr},
		map[string]any{"actor": "agent"}))

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": hdr},
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp.Status, string(resp.Body))
	assert.Contains(t, string(resp.Body), `"changed":false`)
	assert.Contains(t, string(resp.Body), `"event":null`)
}

func TestRestore_ClearsDeletedAt(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	daemontest.RequireOK(t, daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/delete"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "DELETE")},
		map[string]any{"actor": "agent"}))

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, num, "actions/restore"),
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), `"changed":true`)
	assert.Contains(t, string(bs), `"issue.restored"`)

	// show without include_deleted works again.
	respShow, bsShow := daemontest.GetStatusBody(t, ts, daemontest.IssueURL(pid, num, ""))
	require.Equal(t, 200, respShow.StatusCode, string(bsShow))
}

func TestPurge_RequiresConfirmHeaderAndRemovesAllRows(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), num)
	require.NoError(t, err)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)

	// Missing header → 412.
	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		nil, map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_required")

	// Wrong header → 412 confirm_mismatch.
	resp = daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": "DELETE kata#zzzz"},
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 412, "confirm_mismatch")

	// Correct header → 200 with purge_log.
	resp = daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "PURGE")},
		map[string]any{"actor": "agent"})
	require.Equal(t, 200, resp.Status, string(resp.Body))
	assert.Contains(t, string(resp.Body), `"purge_log"`)
	assert.Contains(t, string(resp.Body), `"purged_issue_id"`)
	assert.Contains(t, string(resp.Body), `"issue_uid":"`+issue.UID+`"`)
	assert.Contains(t, string(resp.Body), `"project_uid":"`+project.UID+`"`)

	// Subsequent show 404s — issue is gone.
	respShow, _ := daemontest.GetStatusBody(t, ts, daemontest.IssueURL(pid, num, "")+"?include_deleted=true")
	assert.Equal(t, 404, respShow.StatusCode)
}

func TestPurge_RequiresAdministratorToUnbindExternalRootFirst(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), num)
	require.NoError(t, err)
	binding, _, err := h.DB().CreateExternalRootBinding(t.Context(), db.CreateExternalRootBindingParams{
		ProjectID: pid, IssueID: issue.ID,
		ConnectorInstance: "example", ExternalRootKey: "root-purge-guard",
		ExternalAccountKey: "example-account", Actor: "integration-admin",
		ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "PURGE")},
		map[string]any{"actor": "agent"})

	env := daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "external_root_content_owned")
	assert.Equal(t, "the issue is bound to an external root", env.Error.Message)
	assert.Equal(t, "run kata bridge unbind 'kata#"+issue.ShortID+"' before deleting or purging it", env.Error.Hint)
	_, err = h.DB().IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	retainedBinding, err := h.DB().ExternalRootBindingByID(t.Context(), binding.ID)
	require.NoError(t, err)
	assert.True(t, retainedBinding.Active)
}

func TestPurge_FederatedSpokeRequiresHubAdmin(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	project, err := h.DB().ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	_, err = h.DB().UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "PURGE")},
		map[string]any{"actor": "agent"})

	daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "federated_admin_required")
}

func TestPurge_FederatedHubRequiresIssueClaim(t *testing.T) {
	h, ts, pid, num := daemontest.BootstrapProjectWithIssue(t)
	issue, err := h.DB().IssueByID(t.Context(), num)
	require.NoError(t, err)
	_, err = h.DB().EnableProjectFederation(t.Context(), pid, "tester")
	require.NoError(t, err)
	_, err = h.DB().AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: pid,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: h.DB().InstanceUID(),
			Holder:            "alice",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "PURGE")},
		map[string]any{"actor": "bob"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 409, "claim_denied")

	resp = daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, num, "actions/purge"),
		map[string]string{"X-Kata-Confirm": confirmHeader(t, h, pid, num, "PURGE")},
		map[string]any{"actor": "alice"})
	require.Equal(t, 200, resp.Status, string(resp.Body))
	assert.Contains(t, string(resp.Body), `"purge_log"`)
}

func TestPurge_FederatedHubUsesResolvedIdentityActorForClaimGate(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	ctx := t.Context()
	project, issue := daemontest.CreateClaimHubIssue(t, env)
	_, _, err := env.DB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	_, err = env.DB.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: env.DB.InstanceUID(),
			Holder:            "alice",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/purge"),
		map[string]any{"actor": ""}, map[string]string{
			"Authorization":  "Bearer alice-token",
			"X-Kata-Confirm": "PURGE " + project.Name + "#" + issue.ShortID,
		})

	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), `"purge_log"`)
}

// TestDelete_UnknownIssueIs404 covers the handler-level translation of
// db.ErrNotFound into the 404 issue_not_found wire envelope. The DB layer
// has its own no-op tests; this pins the handler edge.
func TestDelete_UnknownIssueIs404(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, 9999, "actions/delete"),
		map[string]string{"X-Kata-Confirm": "DELETE #9999"},
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 404, "issue_not_found")
}

// TestRestore_UnknownIssueIs404 mirrors TestDelete_UnknownIssueIs404 for the
// restore route (no confirm header gate, but the lookup still 404s).
func TestRestore_UnknownIssueIs404(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)

	resp, bs := daemontest.PostJSON(t, ts, daemontest.IssueURL(pid, 9999, "actions/restore"),
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.StatusCode, bs, 404, "issue_not_found")
}

// TestPurge_UnknownIssueIs404 mirrors the delete/restore 404 pin for purge.
func TestPurge_UnknownIssueIs404(t *testing.T) {
	h, pid := daemontest.BootstrapProject(t)
	ts := h.Ts.(*httptest.Server)

	resp := daemontest.PostWithHeader(t, ts, daemontest.IssueURL(pid, 9999, "actions/purge"),
		map[string]string{"X-Kata-Confirm": "PURGE #9999"},
		map[string]any{"actor": "agent"})
	daemontest.AssertAPIError(t, resp.Status, resp.Body, 404, "issue_not_found")
}
