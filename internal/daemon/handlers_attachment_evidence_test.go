package daemon_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
)

func TestCloseAttachmentSnapshotDryRunAndReceipt(t *testing.T) {
	env := testenv.New(t) // No Docbank client: citing an existing reference is offline.
	p, iss := daemontest.SeedProjectAndIssue(t, env)
	endpoint := fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", p.ID, iss.ShortID)
	input := map[string]any{"actor": "operator", "reason": "done", "message": "Delivered the requested report and checked its final contents carefully.", "evidence": []any{map[string]any{"type": "attachment", "attachment_id": daemontest.CloseAttachmentID}}, "dry_run": true, "retry_protocol": api.CloseRetryProtocol}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, endpoint, input, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, 400, "validation")
	entry := daemontest.CloseAttachmentEntry()
	encoded, err := json.Marshal(entry)
	require.NoError(t, err)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: iss.ID, Actor: "operator", Patch: map[string]jsontext.Value{metadata.AttachmentPrefix + daemontest.CloseAttachmentID: encoded}})
	require.NoError(t, err)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, endpoint, input, nil)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "dry-run emits nothing")
	input["dry_run"] = false
	headers := map[string]string{"Idempotency-Key": "attachment-close"}
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, endpoint, input, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	closed := api.MutationResponse{}.Body
	require.NoError(t, json.Unmarshal(raw, &closed))
	require.True(t, closed.Changed)
	require.NotNil(t, closed.Event)
	var payload struct {
		Evidence []db.Evidence `json:"evidence"`
	}
	require.NoError(t, json.Unmarshal([]byte(closed.Event.Payload), &payload))
	require.Len(t, payload.Evidence, 1)
	require.Equal(t, &entry, payload.Evidence[0].Attachment)
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: iss.ID, Actor: "operator", Patch: map[string]jsontext.Value{metadata.AttachmentPrefix + daemontest.CloseAttachmentID: nil}})
	require.NoError(t, err)
	resp, raw = daemontest.EnvDoRaw(t, env, http.MethodPost, endpoint, input, headers)
	require.Equal(t, 200, resp.StatusCode, string(raw))
	replayed := api.MutationResponse{}.Body
	require.NoError(t, json.Unmarshal(raw, &replayed))
	require.NotNil(t, replayed.OriginalEvent)
	require.Equal(t, closed.Event.UID, replayed.OriginalEvent.UID)
}

func TestMovedIssueHistoryRetainsAttachmentEvidence(t *testing.T) {
	env := testenv.New(t)
	project, issue := daemontest.SeedProjectAndIssue(t, env)
	destination, err := env.DB.CreateProject(t.Context(), "destination-project")
	require.NoError(t, err)
	encoded, err := json.Marshal(daemontest.CloseAttachmentEntry())
	require.NoError(t, err)
	key := metadata.AttachmentPrefix + daemontest.CloseAttachmentID
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{key: encoded}})
	require.NoError(t, err)
	input := map[string]any{"actor": "operator", "reason": "done", "message": daemontest.AttachmentCloseTestMessage, "evidence": []any{map[string]any{"type": "attachment", "attachment_id": daemontest.CloseAttachmentID}}}
	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/issues/%s/actions/close", project.ID, issue.ShortID), input, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	_, err = env.DB.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "operator", Patch: map[string]jsontext.Value{key: nil}})
	require.NoError(t, err)
	current, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	_, err = env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: destination.ID, IfMatchRev: current.Revision, Actor: "operator"})
	require.NoError(t, err)
	resp, raw = daemontest.EnvGetRaw(t, env, fmt.Sprintf("/api/v1/projects/%d/events?issue=%s", destination.ID, issue.UID))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	require.Equal(t, issue.UID, resp.Header.Get("X-Kata-Events-Issue-UID"))
	var page api.PollEventsBody
	require.NoError(t, json.Unmarshal(raw, &page))
	for _, event := range page.Events {
		if event.Type != "issue.closed" {
			continue
		}
		var payload struct {
			Evidence []db.Evidence `json:"evidence"`
		}
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		require.Len(t, payload.Evidence, 1)
		require.Equal(t, daemontest.CloseAttachmentEntry(), *payload.Evidence[0].Attachment)
		return
	}
	t.Fatal("moved issue history omitted the close event")
}
