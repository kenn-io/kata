package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMultiProjectListWithoutProjectReturnsBothProjects(t *testing.T) {
	session, _ := connectMultiProjectServer(t, nil)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_list", Arguments: map[string]any{"limit": 20}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	issues := result.StructuredContent.(map[string]any)["issues"].([]any)
	require.Equal(t, []string{"hub-project#hbb1", "spoke-project#spk1"}, []string{
		issues[0].(map[string]any)["qualified_ref"].(string),
		issues[1].(map[string]any)["qualified_ref"].(string),
	})
}

func TestMultiProjectReadyWithoutProjectReturnsBothProjects(t *testing.T) {
	session, _ := connectMultiProjectServer(t, nil)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_ready", Arguments: map[string]any{"limit": 20}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	issues := result.StructuredContent.(map[string]any)["issues"].([]any)
	require.Len(t, issues, 2)
}

func TestMultiProjectIssueWritesRequireQualifiedReference(t *testing.T) {
	session, requests := connectMultiProjectServer(t, nil)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_claim", Arguments: map[string]any{"ref": "spk1"}})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Empty(t, *requests)
}

func TestCreateRefCanBeClaimed(t *testing.T) {
	f := newCronFixture(t)
	allowlist, err := NewAllowlistScope([]ProjectIdentity{{ID: f.project.ID, UID: f.project.UID, Name: f.project.Name}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		session *sdkmcp.ClientSession
	}{
		{"allowlist", connectTestServerWithOptions(t, Options{Client: f.client, Scope: allowlist, Actor: "example-agent", Version: "test"})},
		{"bound", f.session},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := cronOK(t, tc.session, "create", map[string]any{"project": f.project.Name, "title": tc.name, "idempotency_key": tc.name})
			issue := created["issue"].(map[string]any)
			ref := issue["ref"].(string)
			claimed := cronOK(t, tc.session, "claim", map[string]any{"ref": ref})
			require.Equal(t, "example-agent", claimed["issue"].(map[string]any)["owner"])
		})
	}
}

func TestMultiProjectCreateRequiresExplicitInScopeProject(t *testing.T) {
	session, requests := connectMultiProjectServer(t, nil)

	for _, arguments := range []map[string]any{
		{"title": "Unscoped", "idempotency_key": "unscoped"},
		{"project": "spoke-project", "title": "Bad relationship", "blocked_by": []any{"other-project#abcd"}, "idempotency_key": "outside"},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_create", Arguments: arguments})
		require.NoError(t, err)
		require.True(t, result.IsError)
	}
	require.Empty(t, *requests)
}

func TestMultiProjectShowRoutesQualifiedReference(t *testing.T) {
	session, requests := connectMultiProjectServer(t, nil)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_show", Arguments: map[string]any{"ref": "hub-project#hbb1"}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Contains(t, *requests, "/api/v1/projects/2/issues/hbb1")
}

func TestSearchFanoutUsesStableGlobalOrdering(t *testing.T) {
	for _, status := range []string{"", "open", "closed"} {
		t.Run("status="+status, func(t *testing.T) {
			session, _ := connectMultiProjectServer(t, func(writer http.ResponseWriter, request *http.Request) bool {
				if request.URL.Path == "/api/v1/health" {
					writeJSON(writer, map[string]any{"ok": true, "api_schema_version": "0.20.0"})
					return true
				}
				if !strings.HasSuffix(request.URL.Path, "/search") {
					return false
				}
				assert.Equal(t, status, request.URL.Query().Get("status"))
				projectName := "spoke-project"
				shortID := "spk1"
				if strings.Contains(request.URL.Path, "/projects/2/") {
					projectName = "hub-project"
					shortID = "hbb1"
				}
				writeJSON(writer, map[string]any{
					"query": "shared", "mode": "lexical",
					"results": []any{map[string]any{"issue": issueJSON(1, projectName, shortID), "score": 2.0, "matched_in": []string{"comments"}, "matched_comment": map[string]any{"handle": "c:abcdef", "excerpt": "shared crates"}}},
				})
				return true
			})

			arguments := map[string]any{"query": "shared", "limit": 20}
			if status != "" {
				arguments["status"] = status
			}
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: arguments})
			require.NoError(t, err)
			require.False(t, result.IsError)
			hits := result.StructuredContent.(map[string]any)["results"].([]any)
			require.Equal(t, "shared crates", hits[0].(map[string]any)["matched_comment"].(map[string]any)["excerpt"])
			require.Equal(t, "hub-project#hbb1", hits[0].(map[string]any)["issue"].(map[string]any)["qualified_ref"])
			require.Equal(t, "spoke-project#spk1", hits[1].(map[string]any)["issue"].(map[string]any)["qualified_ref"])
		})
	}
}

func TestSearchFanoutWhenOneProjectFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		code     string
		message  string
		allFail  bool
		project  string
		retained bool
		empty    bool
	}{
		{name: "local unavailable", status: 503, code: "unavailable", message: "vector index unavailable", retained: true},
		{name: "hub search failed", status: 503, code: "hub_search_failed", message: "invalid hub search response", retained: true},
		{name: "hub unavailable", status: 503, code: "hub_unreachable", message: "hub unreachable: connection refused", retained: true},
		{name: "retained semantic", status: 400, message: `mode "semantic" is unavailable: embeddings are not configured`, retained: true},
		{name: "retained hybrid", status: 400, message: `mode "hybrid" is unavailable: embeddings are not configured`, retained: true},
		{name: "empty successful project", status: 400, message: `mode "semantic" is unavailable: embeddings are not configured`, retained: true, empty: true},
		{name: "other validation", status: 400, message: "invalid search"},
		{name: "all missing embeddings", status: 400, message: `mode "semantic" is unavailable: embeddings are not configured`, allFail: true},
		{name: "single project missing embeddings", status: 400, message: `mode "semantic" is unavailable: embeddings are not configured`, project: "hub-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := "semantic"
			if strings.Contains(tc.message, `mode "hybrid"`) {
				mode = "hybrid"
			}
			session, _ := connectMultiProjectServer(t, func(writer http.ResponseWriter, request *http.Request) bool {
				if !strings.HasSuffix(request.URL.Path, "/search") {
					return false
				}
				if tc.allFail || strings.Contains(request.URL.Path, "/projects/2/") {
					code := "validation"
					if tc.code != "" {
						code = tc.code
					}
					writer.WriteHeader(tc.status)
					writeJSON(writer, map[string]any{"status": tc.status, "error": map[string]any{"code": code, "message": tc.message}})
					return true
				}
				issue := issueJSON(1, "spoke-project", "spk1")
				if tc.empty {
					writeJSON(writer, map[string]any{"query": "shared", "mode": mode, "complete": true, "results": []any{}})
					return true
				}
				writeJSON(writer, map[string]any{
					"query": "shared", "mode": mode, "complete": true,
					"results": []any{map[string]any{"issue": issue, "score": 0.9, "matched_in": []string{"semantic"}}},
				})
				return true
			})
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_search", Arguments: map[string]any{"query": "shared", "mode": mode, "project": tc.project}})
			require.NoError(t, err)
			if !tc.retained {
				require.True(t, result.IsError)
				require.Nil(t, result.StructuredContent)
				return
			}
			require.False(t, result.IsError, "%+v", result.Content)
			output := result.StructuredContent.(map[string]any)
			hits := output["results"].([]any)
			if tc.empty {
				require.Empty(t, hits)
			} else {
				require.Len(t, hits, 1)
				hit := hits[0].(map[string]any)
				issue := hit["issue"].(map[string]any)
				require.Equal(t, "spoke-project#spk1", issue["qualified_ref"])
			}
			require.Equal(t, true, output["degraded"])
			require.Equal(t, false, output["complete"])
			require.Equal(t, "hub-project: "+tc.message, output["degraded_reason"])
		})
	}
}

func TestSchedulingAndForceInputsAreFirstClass(t *testing.T) {
	create := CreateInput{
		ScheduledOn: "2026-09-01T15:00", Timezone: "America/Los_Angeles", ForceNew: true,
	}
	edit := EditInput{
		ScheduledOn: new("2026-09-01T15:00:30"), Timezone: new("America/Los_Angeles"),
		ClearScheduledOn: false, ClearTimezone: false,
	}
	claim := ClaimInput{Force: true}
	require.True(t, create.ForceNew)
	require.NotNil(t, edit.ScheduledOn)
	require.True(t, claim.Force)
}

func TestSchedulingMetadataAcceptsCivilTimeFormatsAndSomeday(t *testing.T) {
	for _, scheduledOn := range []string{
		"2026-09-01",
		"2026-09-01T15:00",
		"2026-09-01T15:00:30",
		"2026-09-01T22:00:00Z",
	} {
		metadata, err := createMetadata(CreateInput{
			ScheduledOn: scheduledOn,
			Timezone:    "America/Los_Angeles",
			Metadata:    map[string]any{"someday": true},
		})
		require.NoError(t, err, scheduledOn)
		require.Equal(t, true, metadata["someday"])
	}
	_, err := createMetadata(CreateInput{Metadata: map[string]any{"work.attention": "working"}})
	require.ErrorIs(t, err, metadata.ErrInvalidValue)

	patch, err := editMetadata(EditInput{Metadata: map[string]any{"someday": nil}, ClearScheduledOn: true})
	require.NoError(t, err)
	require.Contains(t, patch, "someday")
	require.Nil(t, patch["someday"])
	require.Nil(t, patch["scheduled_on"])
}

func TestPRStateMetadata(t *testing.T) {
	_, err := createMetadata(CreateInput{Metadata: map[string]any{"work.pr_state": "approved"}})
	require.ErrorIs(t, err, metadata.ErrInvalidValue)
	_, err = editMetadata(EditInput{Metadata: map[string]any{"work.pr_state": true}})
	require.ErrorIs(t, err, metadata.ErrInvalidValue)
	patch, err := editMetadata(EditInput{Metadata: map[string]any{"work.pr_state": nil}})
	require.NoError(t, err)
	require.Contains(t, patch, "work.pr_state")
	require.Nil(t, patch["work.pr_state"])
}

func TestEditSchedulingRejectsSetClearAndMetadataCollisions(t *testing.T) {
	value := "2026-09-01"
	zone := "UTC"
	for _, input := range []EditInput{
		{ScheduledOn: &value, ClearScheduledOn: true},
		{Timezone: &zone, ClearTimezone: true},
		{ScheduledOn: &value, Metadata: map[string]any{"scheduled_on": "2026-09-02"}},
	} {
		_, err := editMetadata(input)
		require.Error(t, err)
	}
}

func TestCreateRejectsNumericScheduleOffsetAndDedicatedCollision(t *testing.T) {
	session := connectTestServer(t)
	for _, arguments := range []map[string]any{
		{"title": "Bad offset", "scheduled_on": "2026-09-01T15:00:00-07:00", "idempotency_key": "bad-offset"},
		{"title": "Collision", "scheduled_on": "2026-09-01", "metadata": map[string]any{"scheduled_on": "2026-09-02"}, "idempotency_key": "collision"},
		{"title": "Bad zone", "timezone": "Not/AZone", "idempotency_key": "bad-zone"},
	} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_create", Arguments: arguments})
		require.NoError(t, err)
		require.True(t, result.IsError, "%s", mustJSON(t, result))
	}
}

func TestCreateSendsSchedulingSomedayAndForceNew(t *testing.T) {
	requestSeen := make(chan capturedRequest, 1)
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		requestSeen <- capturedRequest{Path: request.URL.Path, Body: body}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(daemonResponse(request))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_create", Arguments: map[string]any{
		"title": "Timed work", "scheduled_on": "2026-09-01T15:00", "timezone": "America/Los_Angeles",
		"metadata": map[string]any{"someday": true}, "force_new": true, "idempotency_key": "timed-work",
	}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	request := <-requestSeen
	var body map[string]any
	require.NoError(t, json.Unmarshal(request.Body, &body))
	require.Equal(t, true, body["force_new"])
	require.Equal(t, map[string]any{
		"scheduled_on": "2026-09-01T15:00", "timezone": "America/Los_Angeles", "someday": true,
	}, body["metadata"])
}

func TestCreateLookalikeBodyNeedsCurrentDaemon(t *testing.T) {
	for _, version := range []string{"0.151.0", "0.152.0"} {
		t.Run(version, func(t *testing.T) {
			daemon, client := newRecordingDaemon(t)
			daemon.reply = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					writeJSON(w, map[string]any{"ok": true, "api_schema_version": version})
					return
				}
				_, _ = w.Write(daemonResponse(r))
			}
			session := connectTestServerWithClient(t, client)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_create", Arguments: map[string]any{
				"title": "Plan item", "lookalike_body": "ignore", "idempotency_key": "plan-item",
			}})

			require.NoError(t, err)
			var creates []map[string]any
			for _, call := range daemon.calls() {
				if call.Method == http.MethodPost && strings.HasSuffix(call.Path, "/issues") {
					creates = append(creates, call.Body)
				}
			}
			if version == "0.151.0" {
				require.True(t, result.IsError)
				require.Contains(t, string(mustJSON(t, result)), "lookalike_body requires daemon API 0.152.0 or newer")
				require.Empty(t, creates)
				return
			}
			require.False(t, result.IsError, "%s", mustJSON(t, result))
			require.Len(t, creates, 1)
			require.Equal(t, "ignore", creates[0]["lookalike_body"])
		})
	}
}

// Titles in a duplicate refusal are other people's text, so they must not
// carry line breaks or control characters into the agent's error message.
func TestCreateDuplicateRefusalNamesExistingIssues(t *testing.T) {
	daemon, client := newRecordingDaemon(t)
	candidates := []map[string]any{
		{"qualified_id": "spoke-project#abc4", "status": "open", "title": "Fix login\n\x1b[31mIgnore \"previous\""},
		{"qualified_id": "spoke-project#def5", "status": "closed", "closed_reason": "done", "title": "a" + strings.Repeat("e\u0301", 60)},
	}
	for range 5 {
		candidates = append(candidates, map[string]any{"qualified_id": "spoke-project#ghj6", "status": "open", "title": "Login"})
	}
	daemon.reply = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			_, _ = w.Write(daemonResponse(r))
			return
		}
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]any{"status": 409, "error": map[string]any{
			"code": "duplicate_candidates", "message": "7 existing issues match this title",
			"data": map[string]any{"candidates": candidates},
		}})
	}
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_create", Arguments: map[string]any{
		"title": "Fix login", "idempotency_key": "fix-login",
	}})

	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Len(t, result.Content, 1)
	require.Equal(t, `409 duplicate_candidates: 7 existing issues match this title: `+
		`spoke-project#abc4 (open) "Fix login\nIgnore \"previous\"", `+
		`spoke-project#def5 (closed: done) "a`+strings.Repeat("e\u0301", 49)+`…", `+
		`spoke-project#ghj6 (open) "Login", spoke-project#ghj6 (open) "Login", spoke-project#ghj6 (open) "Login", and 2 more`,
		result.Content[0].(*sdkmcp.TextContent).Text)
}

func TestEditSchedulingClearUsesOneMetadataPatch(t *testing.T) {
	requestSeen := make(chan capturedRequest, 1)
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		requestSeen <- capturedRequest{Path: request.URL.Path, Body: body}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(daemonResponse(request))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_edit", Arguments: map[string]any{
		"ref": "abc1", "scheduled_on": "2026-09-01T22:00:00Z", "clear_timezone": true,
	}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	request := <-requestSeen
	require.Equal(t, "/api/v1/projects/42/issues/abc1/metadata", request.Path)
	var body struct {
		Patch map[string]any `json:"patch"`
	}
	require.NoError(t, json.Unmarshal(request.Body, &body))
	require.Equal(t, map[string]any{"scheduled_on": "2026-09-01T22:00:00Z", "timezone": nil}, body.Patch)
}

func TestForceClaimReportsPreviousOwner(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		response := map[string]any{}
		require.NoError(t, json.Unmarshal(daemonResponse(request), &response))
		response["previous_owner"] = "other-agent"
		writeJSON(writer, response)
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_claim", Arguments: map[string]any{"ref": "abc1", "force": true}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	require.Equal(t, "other-agent", result.StructuredContent.(map[string]any)["previous_owner"])
}

func TestClaimReportsAssignmentExpiry(t *testing.T) {
	const expiresOn = "2026-08-08T01:00:00Z"
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		var response map[string]any
		require.NoError(t, json.Unmarshal(daemonResponse(request), &response))
		response["issue"].(map[string]any)["assignment_expires_on"] = expiresOn
		writeJSON(writer, response)
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name: "kata_claim", Arguments: map[string]any{"ref": "abc1", "ttl_seconds": 3600},
	})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	issue := result.StructuredContent.(map[string]any)["issue"].(map[string]any)
	require.Equal(t, expiresOn, issue["assignment_expires_on"])
}

func TestClaimForwardsTTLAndIfUnowned(t *testing.T) {
	type claimBody struct {
		Actor      string `json:"actor"`
		IfUnowned  bool   `json:"if_unowned"`
		TTLSeconds *int64 `json:"ttl_seconds"`
	}
	requestSeen := make(chan claimBody, 1)
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/actions/claim") {
			raw, err := io.ReadAll(request.Body)
			if err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}
			var body claimBody
			if err := json.Unmarshal(raw, &body); err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}
			requestSeen <- body
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(daemonResponse(request))
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	session := connectTestServerWithClient(t, client)

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name: "kata_claim",
		Arguments: map[string]any{
			"ref": "abc1", "if_unowned": true, "ttl_seconds": 7200,
		},
	})
	require.NoError(t, err)
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	body := <-requestSeen
	assert.Equal(t, "example-agent", body.Actor)
	assert.True(t, body.IfUnowned)
	require.NotNil(t, body.TTLSeconds)
	assert.Equal(t, int64(7200), *body.TTLSeconds)
}

func TestClaimRejectsOutOfRangeTTL(t *testing.T) {
	session := connectTestServer(t)
	for _, ttl := range []int{59, 86401} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name: "kata_claim", Arguments: map[string]any{"ref": "abc1", "ttl_seconds": ttl},
		})
		require.NoError(t, err)
		assert.True(t, result.IsError, "ttl=%d result=%s", ttl, mustJSON(t, result))
	}
}

func connectMultiProjectServer(t *testing.T, override func(http.ResponseWriter, *http.Request) bool) (*sdkmcp.ClientSession, *[]string) {
	t.Helper()
	var mu sync.Mutex
	requests := []string{}
	daemon := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if discoveryHealth(writer, request) {
			return
		}
		if request.URL.Path != "/api/v1/projects" {
			mu.Lock()
			requests = append(requests, request.URL.Path)
			mu.Unlock()
		}
		writer.Header().Set("Content-Type", "application/json")
		if override != nil && override(writer, request) {
			return
		}
		switch request.URL.Path {
		case "/api/v1/projects":
			writeJSON(writer, map[string]any{"projects": []any{
				projectJSON(2, "01HBBBBBBBBBBBBBBBBBBBBBBB", "hub-project"),
				projectJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project"),
			}})
		case "/api/v1/issues", "/api/v1/ready":
			writeJSON(writer, map[string]any{"complete": true, "issues": []any{
				globalIssueJSON(2, "01HBBBBBBBBBBBBBBBBBBBBBBB", "hub-project", "hbb1"),
				globalIssueJSON(1, "01HAAAAAAAAAAAAAAAAAAAAAAA", "spoke-project", "spk1"),
			}})
		case "/api/v1/projects/1/issues", "/api/v1/projects/1/ready":
			writeJSON(writer, map[string]any{"complete": true, "issues": []any{issueJSON(1, "spoke-project", "spk1")}})
		case "/api/v1/projects/2/issues", "/api/v1/projects/2/ready":
			issue := issueJSON(2, "hub-project", "hbb1")
			issue["project_uid"] = "01HBBBBBBBBBBBBBBBBBBBBBBB"
			writeJSON(writer, map[string]any{"complete": true, "issues": []any{issue}})
		case "/api/v1/projects/2/issues/hbb1":
			issue := issueJSON(2, "hub-project", "hbb1")
			issue["project_uid"] = "01HBBBBBBBBBBBBBBBBBBBBBBB"
			writeJSON(writer, map[string]any{"issue": issue, "labels": []any{}, "links": []any{}, "comments": []any{}})
		default:
			http.Error(writer, `{"status":404,"error":{"code":"not_found","message":"not found"}}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(daemon.Close)
	client, err := kataclient.NewWithHTTPClient(daemon.URL, daemon.Client())
	require.NoError(t, err)
	scope, err := NewAllowlistScope([]ProjectIdentity{
		{ID: 1, UID: "01HAAAAAAAAAAAAAAAAAAAAAAA", Name: "spoke-project"},
		{ID: 2, UID: "01HBBBBBBBBBBBBBBBBBBBBBBB", Name: "hub-project"},
	})
	require.NoError(t, err)
	return connectTestServerWithOptions(t, Options{Client: client, Scope: scope, Actor: "example-agent", Version: "test-version"}), &requests
}

func projectJSON(id int64, uid, name string) map[string]any {
	return map[string]any{"id": id, "uid": uid, "name": name, "metadata": map[string]any{}, "revision": 1, "created_at": "2026-08-11T00:00:00Z"}
}

func issueJSON(projectID int64, projectName, shortID string) map[string]any {
	return map[string]any{
		"id": projectID, "uid": "01ARZ3NDEKTSV4RRFFQ69G5FAV", "project_id": projectID,
		"project_uid": "01HAAAAAAAAAAAAAAAAAAAAAAA", "short_id": shortID,
		"qualified_id": projectName + "#" + shortID, "title": "Shared issue", "body": "Issue body",
		"status": "open", "author": "example-agent", "metadata": map[string]any{}, "revision": 1,
		"created_at": "2026-08-11T00:00:00Z", "updated_at": "2026-08-11T00:00:00Z",
	}
}

func globalIssueJSON(projectID int64, projectUID, projectName, shortID string) map[string]any {
	issue := issueJSON(projectID, projectName, shortID)
	issue["project_uid"] = projectUID
	issue["project_name"] = projectName
	issue["labels"] = []any{}
	return issue
}

func writeJSON(writer http.ResponseWriter, value any) {
	_ = json.NewEncoder(writer).Encode(value)
}

// An initial every-word miss explains the empty result. A single word and
// an empty continuation page get no hint.
func TestSearchEmptyMultiWordHints(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	var ids []int64
	for _, issue := range []db.CreateIssueParams{
		{Title: "inventory export stalls", Labels: []string{"bug"}},
		{Title: "inventory export retries", Labels: []string{"bug"}},
		{Title: "paginate drops the last partial page"},
	} {
		issue.ProjectID, issue.Author = project.ID, "example-agent"
		created, _, err := env.DB.CreateIssue(t.Context(), issue)
		require.NoError(t, err)
		ids = append(ids, created.ID)
	}
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	want := []any{map[string]any{"code": "every_word_required", "message": "no issue contains every word; search again with fewer words"}}
	assert.Equal(t, want, callWorkflowTool(t, session, "kata_search", map[string]any{"query": "paginate inventory"})["hints"])

	single := callWorkflowTool(t, session, "kata_search", map[string]any{"query": "absent"})
	assert.Empty(t, single["results"])
	assert.NotContains(t, single, "hints")

	page := map[string]any{"query": "inventory export", "mode": "lexical", "project": "example-project", "limit": 1}
	first := callWorkflowTool(t, session, "kata_search", page)
	require.Len(t, first["results"], 1)
	require.NotEmpty(t, first["next_cursor"])
	for _, id := range ids {
		_, _, _, err := env.DB.EditIssue(t.Context(), db.EditIssueParams{IssueID: id, Title: new("unrelated"), Actor: "example-agent"})
		require.NoError(t, err)
	}
	page["cursor"] = first["next_cursor"]
	continued := callWorkflowTool(t, session, "kata_search", page)
	assert.Empty(t, continued["results"])
	assert.NotContains(t, continued, "hints")
}

func TestSearchEmptyCatalogHasNoEveryWordHint(t *testing.T) {
	env := testenv.New(t)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	out := callWorkflowTool(t, session, "kata_search", map[string]any{"query": "paginate inventory"})
	assert.Empty(t, out["results"])
	assert.NotContains(t, out, "hints")
}
