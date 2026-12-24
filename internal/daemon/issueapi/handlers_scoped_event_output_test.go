package issueapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/transcript"
)

func TestIssueScopedRestoredLinkResetsPollAndSSE(t *testing.T) {
	source := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := source.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	hiddenProject, err := source.DB.CreateProject(t.Context(), "hidden-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, source.DB, project.ID, "Root", nil)
	hidden := testfix.CreateIssue(t, source.DB, hiddenProject.ID, "Hidden peer", nil)
	daemontest.NewScopedTokens(t, source, project, root)
	resp, body := daemontest.EnvDoRaw(t, source, http.MethodPost,
		daemontest.ScopedProjectPath(project.ID, "issues/"+root.ShortID+"/links"),
		map[string]any{"actor": "coordinator", "type": "blocks", "to_ref": hidden.UID},
		map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	linkCursor, err := source.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	query := "after_id=" + strconv.FormatInt(linkCursor-1, 10)

	// A project-only export omits the peer and clears its envelope identity,
	// while preserving the original link payload for replay.
	var exported bytes.Buffer
	require.NoError(t, jsonl.Export(t.Context(), source.DB, &exported,
		jsonl.ExportOptions{ProjectID: project.ID, IncludeDeleted: true}))
	target := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	require.NoError(t, jsonl.Import(t.Context(), &exported, target.DB))
	restoredRoot, err := target.DB.IssueByID(t.Context(), root.ID)
	require.NoError(t, err)
	restoredProject, err := target.DB.ProjectByID(t.Context(), project.ID)
	require.NoError(t, err)
	daemontest.NewScopedTokens(t, target, restoredProject, restoredRoot)

	for name, env := range map[string]*testenv.Env{"original": source, "restored": target} {
		t.Run(name, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
				daemontest.ScopedProjectPath(project.ID, "events")+"?"+query, nil,
				map[string]string{"Authorization": "Bearer worker-token"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var polled api.PollEventsResponse
			require.NoError(t, json.Unmarshal(body, &polled.Body))
			require.True(t, polled.Body.ResetRequired, string(body))
			require.Equal(t, linkCursor, polled.Body.ResetAfterID)
			require.Empty(t, polled.Body.Events)
			require.NotContains(t, string(body), hidden.UID)
			require.NotRegexp(t, `\b`+hidden.ShortID+`\b`, string(body))

			stream := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+query, http.Header{"Authorization": {"Bearer worker-token"}})
			defer func() { _ = stream.Body.Close() }()
			frame, ok := daemontest.NewSSEFramer(stream.Body).Next(t, 2*time.Second)
			require.True(t, ok)
			require.Equal(t, "sync.reset_required", frame.Event)
			require.Equal(t, strconv.FormatInt(linkCursor, 10), frame.ID)
			require.NotContains(t, frame.Data, hidden.UID)
			require.NotRegexp(t, `\b`+hidden.ShortID+`\b`, frame.Data)
		})
	}
}

func TestIssueScopedEventsResetForHiddenInitialLinks(t *testing.T) {
	for _, incoming := range []bool{false, true} {
		check := func(t *testing.T, filter string) {
			env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			other, err := env.DB.CreateProject(t.Context(), "other-project")
			require.NoError(t, err)
			root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
			daemontest.NewScopedTokens(t, env, project, root)
			afterID, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			query := filter + "after_id=" + strconv.FormatInt(afterID, 10)
			stream := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+query,
				http.Header{"Authorization": {"Bearer worker-token"}})
			defer func() { _ = stream.Body.Close() }()
			framer := daemontest.NewSSEFramer(stream.Body)

			resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(other.ID, "issues"),
				map[string]any{
					"actor": "coordinator", "title": "Hidden linked work",
					"links": []map[string]any{{"type": "blocks", "to_ref": root.UID, "incoming": incoming}},
				}, map[string]string{"Authorization": "Bearer coordinator-token"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var created struct {
				Issue db.Issue `json:"issue"`
				Event db.Event `json:"event"`
			}
			require.NoError(t, json.Unmarshal(body, &created))
			for _, path := range []string{"/api/v1/events", daemontest.ScopedProjectPath(project.ID, "events")} {
				resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet, path+"?"+query, nil,
					map[string]string{"Authorization": "Bearer worker-token"})
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				var polled api.PollEventsResponse
				require.NoError(t, json.Unmarshal(body, &polled.Body))
				require.True(t, polled.Body.ResetRequired, "initial links must invalidate the visible endpoint")
				require.Equal(t, created.Event.ID, polled.Body.ResetAfterID)
				require.Empty(t, polled.Body.Events)
				require.NotContains(t, string(body), created.Issue.UID)
				require.NotContains(t, string(body), other.UID)
			}
			frame, ok := framer.Next(t, 2*time.Second)
			require.True(t, ok, "live stream must reset for the initial link")
			require.Equal(t, "sync.reset_required", frame.Event)
			require.NotContains(t, frame.Data, created.Issue.UID)
		}
		for _, filter := range []string{"", "exclude_type=issue.&"} {
			t.Run(fmt.Sprintf("incoming=%t/filtered=%t", incoming, filter != ""), func(t *testing.T) {
				check(t, filter)
			})
		}
	}
}

func TestIssueScopedPollResetsForItsProjectRename(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	daemontest.NewScopedTokens(t, env, project, root)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	for _, tc := range []struct {
		project db.Project
		reset   bool
	}{{other, false}, {project, true}} {
		_, event, _, err := env.DB.RenameProjectAndEvent(t.Context(), tc.project.ID, tc.project.Name+"-renamed", "coordinator")
		require.NoError(t, err)
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, daemontest.ScopedProjectPath(project.ID, "events")+"?after_id="+strconv.FormatInt(afterID, 10), nil,
			map[string]string{"Authorization": "Bearer worker-token"})
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var polled api.PollEventsResponse
		require.NoError(t, json.Unmarshal(body, &polled.Body))
		require.Equal(t, tc.reset, polled.Body.ResetRequired)
		require.Equal(t, event.ID, polled.Body.NextAfterID)
		require.Empty(t, polled.Body.Events)
		require.NotContains(t, string(body), tc.project.Name)
		afterID = event.ID
	}
}

func TestIssueScopedCompoundLinksResetPollAndSSE(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	first := testfix.CreateIssue(t, env.DB, project.ID, "First peer", &root)
	second := testfix.CreateIssue(t, env.DB, project.ID, "Second peer", &root)
	daemontest.NewScopedTokens(t, env, project, root)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	query := "after_id=" + strconv.FormatInt(afterID, 10)
	stream := daemontest.OpenStream(t, env, "/api/v1/events/stream?"+query, http.Header{"Authorization": {"Bearer worker-token"}})
	defer func() { _ = stream.Body.Close() }()
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPatch,
		daemontest.ScopedProjectPath(project.ID, "issues/"+root.ShortID), map[string]any{
			"actor":       "coordinator",
			"links_delta": map[string]any{"add_related": []string{first.ShortID, second.ShortID}},
		}, map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var mutation struct {
		Event db.Event `json:"event"`
	}
	require.NoError(t, json.Unmarshal(body, &mutation))
	for _, path := range []string{"/api/v1/events", daemontest.ScopedProjectPath(project.ID, "events")} {
		t.Run(path, func(t *testing.T) {
			resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path+"?"+query, nil,
				map[string]string{"Authorization": "Bearer worker-token"})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			var polled api.PollEventsResponse
			require.NoError(t, json.Unmarshal(body, &polled.Body))
			require.True(t, polled.Body.ResetRequired, "linked peer details need a refresh")
			require.Equal(t, mutation.Event.ID, polled.Body.ResetAfterID)
			require.Equal(t, mutation.Event.ID, polled.Body.NextAfterID)
			require.Empty(t, polled.Body.Events)
		})
	}
	for _, phase := range []string{"live", "replay"} {
		t.Run(phase, func(t *testing.T) {
			response := stream
			if phase == "replay" {
				response = daemontest.OpenStream(t, env, "/api/v1/events/stream?"+query, http.Header{"Authorization": {"Bearer worker-token"}})
				defer func() { _ = response.Body.Close() }()
			}
			frame, ok := daemontest.NewSSEFramer(response.Body).Next(t, 2*time.Second)
			require.True(t, ok)
			require.Equal(t, "sync.reset_required", frame.Event)
			var reset api.EventReset
			require.NoError(t, json.Unmarshal([]byte(frame.Data), &reset))
			require.Equal(t, mutation.Event.ID, reset.ResetAfterID)
			require.NotContains(t, frame.Data, root.UID)
			require.NotContains(t, frame.Data, first.UID)
			require.NotContains(t, frame.Data, second.UID)
		})
	}
}

// Claim 1 + 3: catch-up and live scoped event output must both carry the
// typed safe projection — no content_hash, no origin_instance_uid, and a
// payload restricted to the event type's allowlist.
func TestIssueScopedPollAndLiveSSEUseTypedProjection(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	daemontest.NewScopedTokens(t, env, project, root)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	workerHeaders := map[string]string{"Authorization": "Bearer worker-token"}
	stream := daemontest.OpenStream(t, env,
		"/api/v1/events/stream?after_id="+strconv.FormatInt(afterID, 10),
		http.Header{"Authorization": []string{"Bearer worker-token"}})
	defer func() { _ = stream.Body.Close() }()
	framer := daemontest.NewSSEFramer(stream.Body)

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/comments"),
		map[string]any{"actor": "coordinator", "body": "status note"},
		map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	// Live phase: the comment must arrive through the same typed projection
	// as catch-up.
	frame, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "live scoped stream should deliver the comment event")
	require.Equal(t, "issue.commented", frame.Event)
	var liveEnvelope daemontest.ScopedEnvelope
	require.NoError(t, json.Unmarshal([]byte(frame.Data), &liveEnvelope))
	daemontest.RequireScopedEnvelopeRedacted(t, liveEnvelope)
	var livePayload map[string]any
	require.NoError(t, json.Unmarshal(liveEnvelope.Payload, &livePayload))
	for key := range livePayload {
		require.Contains(t,
			[]string{"comment_uid", "author", "body", "created_at", "attributed_teammate"}, key,
			"live scoped payload must be the typed projection")
	}

	// Catch-up: every polled event envelope must be redacted too.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/events?after_id=0&limit=100", nil, workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var polled struct {
		Events []daemontest.ScopedEnvelope `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &polled))
	require.NotEmpty(t, polled.Events)
	for _, event := range polled.Events {
		daemontest.RequireScopedEnvelopeRedacted(t, event)
	}
	require.NotContains(t, string(body), "origin_instance_uid\":\"0")

	t.Run("filtered poll advances past excluded comment", func(t *testing.T) {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, "/api/v1/events?type=issue.&exclude_type=issue.com", nil, workerHeaders)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var page api.PollEventsBody
		require.NoError(t, json.Unmarshal(body, &page))
		require.NotEmpty(t, page.Events)
		for _, event := range page.Events {
			require.Equal(t, "issue.created", event.Type)
		}
		require.Equal(t, liveEnvelope.EventID, page.NextAfterID)
	})
}

// Claim 1 (tail): an in-scope event whose payload cannot be safely projected
// (unknown issue.* type) must fail closed with sync.reset_required instead of
// surfacing as a hollow event frame.
func TestIssueScopedPollResetsOnUnprojectableEvent(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	daemontest.NewScopedTokens(t, env, project, root)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	// Simulate an event written by a future/unknown producer: an issue.*
	// type the scoped projection has no typed mapping for.
	_, err = env.DB.ExecContext(t.Context(), `
		INSERT INTO events(uid, origin_instance_uid, project_id, project_name,
			issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
		VALUES('01ARZ3NDEKTSV4RRFFQ69G5FAV', '01ARZ3NDEKTSV4RRFFQ69G5FAW', ?, ?,
			?, ?, 'issue.future_mutation', 'coordinator', '{"title":"secret"}', 1, 0, ?)`,
		project.ID, project.Name, child.ID, child.UID, strings.Repeat("a", 64))
	require.NoError(t, err)

	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/events?after_id="+strconv.FormatInt(afterID, 10), nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var polled struct {
		ResetRequired bool             `json:"reset_required"`
		ResetAfterID  int64            `json:"reset_after_id"`
		Events        []map[string]any `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &polled))
	require.True(t, polled.ResetRequired,
		"an unprojectable in-scope event must force a scoped reset")
	require.Empty(t, polled.Events)
	require.NotContains(t, string(body), "secret")
}

// Claim 2: every event-bearing issue-scoped mutation response must carry the
// typed safe projection, including multi-event PATCH batches and idempotent
// replay receipts. Unscoped responses keep their raw events.
func TestIssueScopedMutationResponsesProjectEvents(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	daemontest.NewScopedTokens(t, env, project, root)
	workerHeaders := map[string]string{"Authorization": "Bearer worker-token"}

	// Assignment is a separate ownership handler and must obey the same
	// response boundary as the generic action handlers.
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/actions/assign"),
		map[string]any{"actor": "worker-a", "owner": "worker-a"}, workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var assignResp struct {
		Event *daemontest.ScopedEnvelope `json:"event"`
	}
	require.NoError(t, json.Unmarshal(body, &assignResp))
	require.NotNil(t, assignResp.Event)
	daemontest.RequireScopedEnvelopeRedacted(t, *assignResp.Event)

	// Multi-event PATCH batch (issue.updated): the events array and the
	// compatibility event alias must both be projected.
	transport := struct {
		Events []daemontest.ScopedEnvelope `json:"events"`
		Event  *daemontest.ScopedEnvelope  `json:"event"`
	}{}
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID),
		map[string]any{"actor": "worker-a", "title": "Renamed child"},
		workerHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NoError(t, json.Unmarshal(body, &transport))
	require.NotEmpty(t, transport.Events)
	for _, event := range transport.Events {
		daemontest.RequireScopedEnvelopeRedacted(t, event)
	}
	daemontest.RequireScopedEnvelopeRedacted(t, *transport.Event)

	// Keyed comment: the stored issue.commented payload carries the caller's
	// idempotency key and fingerprint; the scoped response must strip them.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID+"/comments"),
		map[string]any{"actor": "worker-a", "body": "progress note", "teammate": "reviewer-7"},
		map[string]string{
			"Authorization":   "Bearer worker-token",
			"Idempotency-Key": "comment-retry-key",
		})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var commentResp struct {
		Event *daemontest.ScopedEnvelope `json:"event"`
	}
	require.NoError(t, json.Unmarshal(body, &commentResp))
	require.NotNil(t, commentResp.Event)
	daemontest.RequireScopedEnvelopeRedacted(t, *commentResp.Event)
	require.NotContains(t, string(commentResp.Event.Payload), "idempotency_key")
	require.NotContains(t, string(commentResp.Event.Payload), "idempotency_fingerprint")
	var commentPayload struct {
		Teammate string `json:"teammate"`
	}
	var commentPayloadJSON string
	require.NoError(t, json.Unmarshal(commentResp.Event.Payload, &commentPayloadJSON))
	require.NoError(t, json.Unmarshal([]byte(commentPayloadJSON), &commentPayload))
	require.Equal(t, "reviewer-7", commentPayload.Teammate)

	// Idempotent create replay: original_event is the stored issue.created
	// event and must go through the same projection.
	createBody := func() map[string]any {
		return map[string]any{
			"actor": "worker-a", "title": "Scoped replay child",
			"links": []map[string]any{{"type": "parent", "to_ref": root.ShortID}},
		}
	}
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID, "issues"),
		createBody(), map[string]string{
			"Authorization":   "Bearer worker-token",
			"Idempotency-Key": "create-retry-key",
		})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var fresh struct {
		Event *daemontest.ScopedEnvelope `json:"event"`
	}
	require.NoError(t, json.Unmarshal(body, &fresh))
	require.NotNil(t, fresh.Event)
	daemontest.RequireScopedEnvelopeRedacted(t, *fresh.Event)
	require.NotContains(t, string(fresh.Event.Payload), "idempotency_key")
	require.NotContains(t, string(fresh.Event.Payload), "idempotency_fingerprint")

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID, "issues"),
		createBody(), map[string]string{
			"Authorization":   "Bearer worker-token",
			"Idempotency-Key": "create-retry-key",
		})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var replay struct {
		OriginalEvent *daemontest.ScopedEnvelope `json:"original_event"`
	}
	require.NoError(t, json.Unmarshal(body, &replay))
	require.NotNil(t, replay.OriginalEvent, "replay must carry original_event")
	daemontest.RequireScopedEnvelopeRedacted(t, *replay.OriginalEvent)
	require.NotContains(t, string(replay.OriginalEvent.Payload), "idempotency_key")
	require.NotContains(t, string(replay.OriginalEvent.Payload), "idempotency_fingerprint")

	// Unscoped responses are unchanged: the coordinator still receives the
	// raw stored event with infrastructure identity intact.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID),
		map[string]any{"actor": "coordinator", "title": "Coordinator rename"},
		map[string]string{"Authorization": "Bearer coordinator-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var unscoped struct {
		Events []daemontest.ScopedEnvelope `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &unscoped))
	require.NotEmpty(t, unscoped.Events)
	require.NotEmpty(t, unscoped.Events[0].ContentHash,
		"unscoped mutation responses keep raw events")
	require.NotEmpty(t, unscoped.Events[0].OriginInstanceUID,
		"unscoped mutation responses keep raw events")
}

func TestIssueScopedTimedAssignmentEventsRemainVisible(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Timed work", nil)
	daemontest.NewScopedTokens(t, env, project, issue)
	headers := map[string]string{"Authorization": "Bearer worker-token"}

	for _, wantType := range []string{"issue.assigned", "issue.assignment_renewed"} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
			"issues/"+issue.ShortID+"/actions/claim"),
			map[string]any{"actor": "ignored", "ttl_seconds": 60}, headers)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
		var out struct {
			Event  *daemontest.ScopedEnvelope  `json:"event"`
			Events []daemontest.ScopedEnvelope `json:"events"`
		}
		require.NoError(t, json.Unmarshal(body, &out))
		require.NotNil(t, out.Event)
		require.Equal(t, wantType, out.Event.Type)
		require.Len(t, out.Events, 1)
		daemontest.RequireScopedEnvelopeRedacted(t, *out.Event)
		var payloadJSON string
		require.NoError(t, json.Unmarshal(out.Event.Payload, &payloadJSON))
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(payloadJSON), &payload))
		require.Equal(t, "worker-a", payload["owner"])
		require.NotEmpty(t, payload["assignment_expires_on"])
	}

	_, err = env.DB.ExpireAssignments(t.Context(), db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: time.Now().UTC().Add(2 * time.Minute), Limit: 10,
	})
	require.NoError(t, err)
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/events?after_id=0&limit=100", nil, headers)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var history struct {
		Events []daemontest.ScopedEnvelope `json:"events"`
	}
	require.NoError(t, json.Unmarshal(body, &history))
	var expired *daemontest.ScopedEnvelope
	for i := range history.Events {
		if history.Events[i].Type == "issue.assignment_expired" {
			expired = &history.Events[i]
		}
	}
	require.NotNil(t, expired)
	daemontest.RequireScopedEnvelopeRedacted(t, *expired)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(expired.Payload, &payload))
	require.Equal(t, "worker-a", payload["previous_owner"])
	require.NotEmpty(t, payload["assignment_expires_on"])
}

func newScopedReportFixture(t *testing.T) (*testenv.Env, db.Project, db.Issue, db.Issue, db.Issue) {
	t.Helper()
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	outside := testfix.CreateIssue(t, env.DB, project.ID, "Outside peer", nil)
	daemontest.NewScopedTokens(t, env, project, root)
	return env, project, root, child, outside
}

// Claim 4: scoped reports (digest, audit) must keep the typed safe
// projection, preserve only authorized link context (in-scope peers), and
// never surface hidden peer identities.
func TestIssueScopedReportsPreserveAuthorizedLinkContext(t *testing.T) {
	env, project, root, child, outside := newScopedReportFixture(t)
	coordinatorHeaders := map[string]string{"Authorization": "Bearer coordinator-token"}

	// Compound link edit mixing an authorized edge (child→root) with a hidden
	// peer (child→outside) in one issue.links_changed event.
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID),
		map[string]any{"actor": "coordinator", "links_delta": map[string]any{
			"add_related": []string{outside.ShortID},
		}}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPatch, daemontest.ScopedProjectPath(project.ID,
		"issues/"+child.ShortID),
		map[string]any{"actor": "coordinator", "links_delta": map[string]any{
			"add_related": []string{root.ShortID},
		}}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	// Create with an authorized initial link (related→child) and a hidden one
	// (blocked-by outside) folded into the issue.created payload.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID, "issues"),
		map[string]any{
			"actor": "coordinator", "title": "Linked work",
			"links": []map[string]any{
				{"type": "parent", "to_ref": root.ShortID},
				{"type": "related", "to_ref": child.ShortID},
				{"type": "blocks", "to_ref": outside.ShortID, "incoming": true},
			},
		}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	var created struct {
		Issue db.Issue `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(body, &created))

	// Close it so the audit projection has a parent context to preserve.
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.ScopedProjectPath(project.ID,
		"issues/"+created.Issue.ShortID+"/actions/close"),
		map[string]any{
			"actor": "coordinator", "reason": "done",
			"message":  "Work landed and was independently verified end to end.",
			"evidence": []map[string]any{{"type": "test", "command": "go test ./..."}},
		}, coordinatorHeaders)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)

	since := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		daemontest.ScopedProjectPath(project.ID, "digest")+"?since="+since, nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NotContains(t, string(body), outside.UID, "digest must hide hidden peer UIDs")
	require.NotRegexp(t, `\b`+outside.ShortID+`\b`, string(body), "digest must hide hidden peer refs")
	// Authorized link changes survive: the compound edit's child→root edge
	// and the created issue's related→child link must both be counted.
	require.Contains(t, string(body), "related:"+root.ShortID,
		"digest must preserve authorized issue.links_changed edges")
	require.Contains(t, string(body), "related:"+child.ShortID,
		"digest must preserve authorized issue.created initial links")

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodGet,
		"/api/v1/audit/closes?project_id="+strconv.FormatInt(project.ID, 10), nil,
		map[string]string{"Authorization": "Bearer worker-token"})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "body: %s", body)
	require.NotContains(t, string(body), outside.UID)
	require.NotRegexp(t, `\b`+outside.ShortID+`\b`, string(body))
	var audit struct {
		Rows []struct {
			Issue         string   `json:"issue"`
			Parent        string   `json:"parent"`
			ParentUID     string   `json:"parent_uid"`
			Reason        string   `json:"reason"`
			EvidenceTypes []string `json:"evidence_types"`
		} `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(body, &audit))
	var closedRow *struct {
		Issue         string   `json:"issue"`
		Parent        string   `json:"parent"`
		ParentUID     string   `json:"parent_uid"`
		Reason        string   `json:"reason"`
		EvidenceTypes []string `json:"evidence_types"`
	}
	for index := range audit.Rows {
		if audit.Rows[index].Issue == created.Issue.ShortID {
			closedRow = &audit.Rows[index]
		}
	}
	require.NotNil(t, closedRow, fmt.Sprintf("missing audit row for %s", created.Issue.ShortID))
	require.Equal(t, "done", closedRow.Reason)
	require.Equal(t, root.ShortID, closedRow.Parent,
		"audit must preserve the authorized (in-scope) parent context")
	require.Equal(t, root.UID, closedRow.ParentUID)
	require.Equal(t, []string{"test"}, closedRow.EvidenceTypes)
}

func TestIssueScopedAuditClosesTranscriptFilters(t *testing.T) {
	env, project, _, child, outside := newScopedReportFixture(t)
	headers := map[string]string{"Authorization": "Bearer worker-token"}
	session := transcript.Transcript{Agent: "pi", SessionID: "Example-1"}
	for _, issue := range []db.Issue{child, outside} {
		_, _, _, err := env.DB.CloseIssueGuarded(t.Context(), db.CloseIssueParams{
			IssueID: issue.ID, Actor: "operator", Reason: "done", Transcript: &session,
		})
		require.NoError(t, err)
	}
	path := "/api/v1/audit/closes?project_id=" + strconv.FormatInt(project.ID, 10)
	for _, query := range []string{"&issue=", "&session=", "&issue=%20", "&session=%20"} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path+query, nil, headers)
		require.Equalf(t, http.StatusBadRequest, resp.StatusCode, "%s", body)
		require.Contains(t, string(body), "validation")
	}
	for _, query := range []string{"&session=Example-1", "&issue=" + child.UID, "&issue=example-project%23" + child.ShortID} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path+query, nil, headers)
		require.Equalf(t, http.StatusOK, resp.StatusCode, "%s", body)
		var audit api.AuditClosesResponse
		require.NoError(t, json.Unmarshal(body, &audit.Body))
		require.Len(t, audit.Body.Rows, 1)
		require.Equal(t, child.ShortID, audit.Body.Rows[0].Issue)
		require.Equal(t, &session, audit.Body.Rows[0].Transcript)
	}
	for _, ref := range []string{outside.ShortID, outside.UID, "other-project%23" + child.ShortID} {
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path+"&issue="+ref, nil, headers)
		require.Equalf(t, http.StatusNotFound, resp.StatusCode, "%s", body)
	}
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, path+"&session=example-1", nil, headers)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, `{"rows":[]}`, string(body))
}
