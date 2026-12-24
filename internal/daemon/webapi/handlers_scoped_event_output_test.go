package webapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedLifecycleEventsSurvivePollHistoryAndDigest(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, other.ID, "Incoming child", &root)
	daemontest.NewScopedTokens(t, env, project, root)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: child.ID, FromProjectID: other.ID, ToProjectID: project.ID,
		IfMatchRev: child.Revision, Actor: "coordinator",
	})
	require.NoError(t, err)
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), child.ID, "coordinator", "")
	require.NoError(t, err)
	_, _, _, err = env.DB.RestoreIssue(t.Context(), child.ID, "coordinator")
	require.NoError(t, err)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	for _, path := range []string{
		"/api/v1/events?after_id=" + strconv.FormatInt(afterID, 10),
		"/api/v1/ui/snapshot?view=all-open&selected_issue_uid=" + child.UID + "&include_history=true",
	} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path, nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var response struct {
			ResetRequired bool                        `json:"reset_required"`
			Events        []daemontest.ScopedEnvelope `json:"events"`
			Selected      struct {
				History []db.Event `json:"history"`
			} `json:"selected"`
		}
		require.NoError(t, json.Unmarshal(body, &response))
		require.False(t, response.ResetRequired)
		events := response.Events
		for _, event := range response.Selected.History {
			events = append(events, daemontest.ScopedEnvelope{
				Type: event.Type, Payload: json.RawMessage(event.Payload),
				OriginInstanceUID: event.OriginInstanceUID, ContentHash: event.ContentHash,
			})
		}
		payloads := make(map[string]map[string]any)
		for _, event := range events {
			daemontest.RequireScopedEnvelopeRedacted(t, event)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(event.Payload, &payload))
			payloads[event.Type] = payload
		}
		for eventType, keys := range map[string][]string{
			"issue.moved":        {"to_project_uid", "to_short_id", "updated_at"},
			"issue.soft_deleted": {"deleted_at"},
			"issue.restored":     {"restored_at", "updated_at"},
		} {
			require.Contains(t, payloads, eventType)
			require.Len(t, payloads[eventType], len(keys))
			for _, key := range keys {
				require.NotEmpty(t, payloads[eventType][key])
			}
		}
		require.NotContains(t, string(body), other.UID)
	}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ScopedProjectPath(project.ID, "digest")+"?since="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var digest api.DigestResponse
	require.NoError(t, json.Unmarshal(body, &digest.Body))
	require.Equal(t, 1, digest.Body.Totals.Deleted)
	require.Equal(t, 1, digest.Body.Totals.Restored)
}

// Regression for the typed scoped projection omitting issue.soft_deleted,
// issue.restored, and issue.moved: authorized lifecycle and move events
// vanished from scoped outputs — polling degraded to sync.reset_required,
// UI history and digest/audit report projections dropped the rows. The
// scoped client must instead receive the typed safe payloads, and a move
// into the granted project must not leak the source project's identity.
func TestIssueScopedLifecycleAndMoveEventsReachScopedClients(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	hub, err := env.DB.CreateProject(t.Context(), "hub-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	arrival := testfix.CreateIssue(t, env.DB, hub.ID, "Arrival", nil)
	daemontest.NewScopedTokens(t, env, project, root)
	workerHeaders := map[string]string{"Authorization": "Bearer worker-token"}
	coordinatorHeaders := map[string]string{"Authorization": "Bearer coordinator-token"}

	// Close the child so the scoped audit projection has an authorized close
	// row that must survive alongside the lifecycle events.
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/actions/close"),
		map[string]any{
			"actor": "coordinator", "reason": "done",
			"message":  "Scoped close retained alongside lifecycle events.",
			"evidence": []map[string]any{{"type": "test", "command": "go test ./..."}},
		}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	// Soft delete then restore the child as an unscoped coordinator.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/actions/delete"),
		map[string]any{"actor": "coordinator"},
		map[string]string{
			"Authorization":  "Bearer coordinator-token",
			"X-Kata-Confirm": "DELETE example-project#" + child.ShortID,
		})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/actions/restore"),
		map[string]any{"actor": "coordinator"}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	// Move the arrival issue into the scoped project, then attach it to the
	// granted subtree. Once linked, the move is authorized history for the
	// scoped client rather than a hidden membership change.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost,
		"/api/v1/projects/"+strconv.FormatInt(hub.ID, 10)+
			"/issues/"+arrival.ShortID+"/actions/move",
		map[string]any{"actor": "coordinator", "to_project_uid": project.UID},
		map[string]string{
			"Authorization": "Bearer coordinator-token",
			"If-Match":      fmt.Sprintf(`"rev-%d"`, arrival.Revision),
		})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var moveResp struct {
		NewShortID string `json:"new_short_id"`
	}
	require.NoError(t, json.Unmarshal(body, &moveResp))
	moved, err := env.DB.IssueByID(t.Context(), arrival.ID)
	require.NoError(t, err)
	_, _, err = env.DB.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
		FromIssueID: moved.ID, ToIssueID: root.ID, Type: "parent", Author: "coordinator",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: moved.ID,
		FromShortID: moved.ShortID, FromUID: moved.UID,
		ToShortID: root.ShortID, ToUID: root.UID, Actor: "coordinator",
	})
	require.NoError(t, err)

	// Polling: the lifecycle and move events must arrive with typed safe
	// payloads instead of forcing a scoped reset.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/events?after_id=0&limit=200", nil, workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var polled struct {
		ResetRequired bool                        `json:"reset_required"`
		Events        []daemontest.ScopedEnvelope `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &polled))
	require.False(t, polled.ResetRequired,
		"authorized lifecycle/move events must project, not force a scoped reset")
	byType := map[string][]daemontest.ScopedEnvelope{}
	for _, event := range polled.Events {
		daemontest.RequireScopedEnvelopeRedacted(t, event)
		byType[event.Type] = append(byType[event.Type], event)
	}
	require.Len(t, byType["issue.soft_deleted"], 1, "soft delete must reach the scoped poll")
	require.Len(t, byType["issue.restored"], 1, "restore must reach the scoped poll")
	require.Len(t, byType["issue.moved"], 1, "move into the granted project must reach the scoped poll")

	var deletedPayload map[string]any
	require.NoError(t, json.Unmarshal(byType["issue.soft_deleted"][0].Payload, &deletedPayload))
	require.Equal(t, map[string]any{"deleted_at": deletedPayload["deleted_at"]}, deletedPayload)
	require.NotEmpty(t, deletedPayload["deleted_at"])

	var restoredPayload map[string]any
	require.NoError(t, json.Unmarshal(byType["issue.restored"][0].Payload, &restoredPayload))
	require.Len(t, restoredPayload, 2)
	require.NotEmpty(t, restoredPayload["restored_at"])
	require.NotEmpty(t, restoredPayload["updated_at"])

	var movedPayload map[string]any
	require.NoError(t, json.Unmarshal(byType["issue.moved"][0].Payload, &movedPayload))
	require.Equal(t, map[string]any{
		"to_project_uid": project.UID,
		"to_short_id":    moveResp.NewShortID,
		"updated_at":     movedPayload["updated_at"],
	}, movedPayload)
	require.NotEmpty(t, movedPayload["updated_at"])
	require.NotContains(t, string(byType["issue.moved"][0].Payload), "from_",
		"scoped move payloads must not carry source-project fields")
	require.NotContains(t, string(body), hub.UID,
		"scoped move payloads must not leak the source project UID")

	// History: the scoped UI snapshot must retain the lifecycle events for
	// the restored child and the safe move payload for the arrival issue.
	for _, selected := range []struct {
		uid      string
		wantType []string
	}{
		{uid: child.UID, wantType: []string{"issue.closed", "issue.soft_deleted", "issue.restored"}},
		{uid: moved.UID, wantType: []string{"issue.moved"}},
	} {
		resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
			"/api/v1/ui/snapshot?view=all-open&selected_issue_uid="+selected.uid+"&include_history=true",
			nil, workerHeaders)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
		var snapshot struct {
			Selected struct {
				History []db.Event `json:"history"`
			} `json:"selected"`
		}
		require.NoError(t, json.Unmarshal(body, &snapshot))
		historyTypes := map[string]int{}
		for _, event := range snapshot.Selected.History {
			historyTypes[event.Type]++
			require.Empty(t, event.ContentHash, "scoped history must drop content_hash")
			require.Empty(t, event.OriginInstanceUID, "scoped history must drop origin_instance_uid")
		}
		for _, want := range selected.wantType {
			require.Equal(t, 1, historyTypes[want],
				"scoped history for %s must retain %s", selected.uid, want)
		}
		require.NotContains(t, string(body), hub.UID, "scoped history must not leak the source project UID")
	}

	// Digest: the scoped report projection must count the lifecycle events
	// and the move instead of dropping them.
	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ScopedProjectPath(project.ID, "digest")+"?since="+since, nil, workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var digest struct {
		Totals struct {
			Deleted  int `json:"deleted"`
			Restored int `json:"restored"`
			Other    int `json:"other"`
		} `json:"totals"`
	}
	require.NoError(t, json.Unmarshal(body, &digest))
	require.Equal(t, 1, digest.Totals.Deleted, "scoped digest must count the soft delete")
	require.Equal(t, 1, digest.Totals.Restored, "scoped digest must count the restore")
	require.Equal(t, 1, digest.Totals.Other, "scoped digest must count the move")
	require.NotContains(t, string(body), hub.UID, "scoped digest must not leak the source project UID")

	// Audit: the shared scoped report filter must keep the authorized close
	// row while the lifecycle and move events flow through it.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/audit/closes?project_id="+strconv.FormatInt(project.ID, 10), nil, workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var audit struct {
		Rows []struct {
			Issue  string `json:"issue"`
			Reason string `json:"reason"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(body, &audit))
	require.Len(t, audit.Rows, 1)
	require.Equal(t, child.ShortID, audit.Rows[0].Issue)
	require.Equal(t, "done", audit.Rows[0].Reason)
}
