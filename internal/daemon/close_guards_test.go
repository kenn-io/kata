package daemon_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// throttledEventRecord captures the close.throttled events returned by the
// polling endpoint: only the fields the tests care about are decoded.
type throttledEventRecord struct {
	Type         string         `json:"type"`
	Actor        string         `json:"actor"`
	IssueShortID *string        `json:"issue_short_id"`
	Payload      jsontext.Value `json:"payload"`
}

func TestCloseIssue_RejectsWrongCaseDryRunField(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "example-workspace")
	issueID := createIssueViaHTTP(t, env, pid, "close me")

	resp, body := envDoRaw(t, env, http.MethodPost,
		issuePath(pid, issueID, "actions/close"),
		map[string]any{
			"actor":   "agent-a",
			"reason":  "done",
			"message": "Implemented and verified the requested change.",
			"evidence": []map[string]any{
				{"type": "commit", "sha": "abc1234"},
			},
			"Dry_Run": true,
		}, nil)

	assertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
	issue, err := env.DB.IssueByID(t.Context(), issueID)
	require.NoError(t, err)
	assert.Equal(t, "open", issue.Status)
}

func TestCloseIssue_NonLoopbackStaticTokenCannotForgeTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	server := daemon.NewServer(daemon.ServerConfig{
		DB:        d.db,
		StartedAt: d.now,
		Auth:      config.AuthConfig{Token: "static-token"},
	})
	t.Cleanup(func() { _ = server.Close() })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"agent","source":"tui","reason":"done"}`))
	request.Header.Set("Authorization", "Bearer static-token")
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "127.0.0.1:40123"
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 7777})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assertAPIError(t, response.Code, response.Body.Bytes(), http.StatusBadRequest, "validation")
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_NonLoopbackUnauthenticatedWritesCannotForgeTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	server := daemon.NewServer(daemon.ServerConfig{
		DB:        d.db,
		StartedAt: d.now,
		Auth: config.AuthConfig{
			AllowUnauthenticatedPrivateNetworkWrites: true,
		},
	})
	t.Cleanup(func() { _ = server.Close() })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"agent","source":"tui","reason":"done"}`))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 7777})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assertAPIError(t, response.Code, response.Body.Bytes(), http.StatusBadRequest, "validation")
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_LoopbackStaticTokenPreservesTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	server := daemon.NewServer(daemon.ServerConfig{
		DB:        d.db,
		StartedAt: d.now,
		Auth:      config.AuthConfig{Token: "static-token"},
	})
	t.Cleanup(func() { _ = server.Close() })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"agent","source":"tui","reason":"done"}`))
	request.Header.Set("Authorization", "Bearer static-token")
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "127.0.0.1:40123"
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "closed", got.Status)
}

func TestCloseIssue_StaticTokenBrowserSessionCannotForgeTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	manager, err := daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{
		Origin: "http://127.0.0.1:27123", InstanceID: "instance_a",
		Writable: true, Updates: "sse", Auth: config.AuthConfig{Token: "static-token"}, DB: d.db,
	})
	require.NoError(t, err)
	issued, err := manager.IssueSession(daemon.Principal{Kind: daemon.PrincipalStaticToken}, "/kata")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, WebSessions: manager,
		Auth: config.AuthConfig{Token: "static-token"},
	})
	t.Cleanup(func() { _ = server.Close() })
	handler, err := server.HandlerFor(daemon.ListenerPolicy{
		Kind: daemon.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
	})
	require.NoError(t, err)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://127.0.0.1:27123"+issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"forged","source":"tui","reason":"done"}`))
	request.Host = "127.0.0.1:27123"
	request.RemoteAddr = "127.0.0.1:40123"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://127.0.0.1:27123")
	request.Header.Set("X-Kata-Web-Session", issued.Session)
	request.Header.Set("X-Kata-CSRF", issued.CSRF)
	request.AddCookie(manager.Cookie(issued.Cookie))
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 27123})))
	response := httptest.NewRecorder()

	handler.ServeHTTP(response, request)

	assertAPIError(t, response.Code, response.Body.Bytes(), http.StatusBadRequest, "validation")
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_HostPrincipalCannotForgeTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	server := daemon.NewServer(daemon.ServerConfig{
		DB:        d.db,
		StartedAt: d.now,
	})
	t.Cleanup(func() { _ = server.Close() })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"forged","source":"tui","reason":"done"}`))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "127.0.0.1:40123"
	request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{
		Kind: daemon.PrincipalHost, Subject: "mounted-service", Actor: "host-actor",
	}))
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assertAPIError(t, response.Code, response.Body.Bytes(), http.StatusBadRequest, "validation")
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_HostSubjectBoundToIdempotencyReceipt(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: d.db, StartedAt: d.now})
	t.Cleanup(func() { _ = server.Close() })
	closeIssue := func(ref, key string, principal daemon.Principal) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			issuePathRef(project.ID, ref, "actions/close"),
			strings.NewReader(`{"actor":"Alex","reason":"wontfix","message":"Reviewed this task and recorded why the requested work should stop here.","retry_protocol":"close-v1"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		request = request.WithContext(daemon.WithPrincipal(request.Context(), principal))
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "host close", Author: "setup"})
	require.NoError(t, err)
	host := daemon.Principal{Kind: daemon.PrincipalHost, Actor: "Alex", Subject: "member-1"}
	first := closeIssue(issue.ShortID, "host-close", host)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	host.Subject = "member-2"
	other := closeIssue(issue.ShortID, "host-close", host)
	assertAPIError(t, other.Code, other.Body.Bytes(), http.StatusConflict, "idempotency_mismatch")

	legacy, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "existing receipt", Author: "setup"})
	require.NoError(t, err)
	response := closeIssue(legacy.ShortID, "existing", daemon.Principal{Kind: daemon.PrincipalStaticToken, Subject: "token-subject"})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result struct {
		Event struct {
			Payload string `json:"payload"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Event.Payload), &payload))
	require.NotContains(t, payload, "actor_subject")
	replayed := closeIssue(legacy.ShortID, "existing", daemon.Principal{Kind: daemon.PrincipalHost, Actor: "Alex", Subject: "member-1"})
	require.Equal(t, http.StatusOK, replayed.Code, replayed.Body.String())
	require.Contains(t, replayed.Body.String(), `"reused":true`)
}

func TestCloseIssue_MultiValueForwardedLoopbackCannotForgeTUIBypass(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "example-workspace")
	require.NoError(t, err)
	issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "close me",
		Author:    "setup",
	})
	require.NoError(t, err)

	server := daemon.NewServer(daemon.ServerConfig{
		DB:        d.db,
		StartedAt: d.now,
		Auth:      config.AuthConfig{Token: "static-token"},
	})
	t.Cleanup(func() { _ = server.Close() })

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		issuePathRef(project.ID, issue.ShortID, "actions/close"),
		strings.NewReader(`{"actor":"agent","source":"tui","reason":"done"}`))
	request.Header.Set("Authorization", "Bearer static-token")
	request.Header.Set("Content-Type", "application/json")
	request.Header["X-Forwarded-For"] = []string{"", "192.0.2.10"}
	request.RemoteAddr = "127.0.0.1:40123"
	request = request.WithContext(context.WithValue(request.Context(),
		http.LocalAddrContextKey,
		net.Addr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777})))
	response := httptest.NewRecorder()

	server.Handler().ServeHTTP(response, request)

	assertAPIError(t, response.Code, response.Body.Bytes(), http.StatusBadRequest, "validation")
	got, err := d.db.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_IdentityModeDoesNotTrustBodySourceTUI(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	pid := mkProject(t, env, "github.com/test/a", "a")
	issue := mkIssue(t, env, pid, "close me")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	resp, bs := envDoRaw(t, env, http.MethodPost,
		issuePathRef(pid, issue.ShortID, "actions/close"),
		map[string]any{"actor": "someone_else", "source": "tui"},
		map[string]string{"Authorization": "Bearer alice-token"})
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")

	got, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

func TestCloseIssue_IdentityModeDBTokenCannotUseTUIBypassForMatchingTokenActor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	pid := mkProject(t, env, "github.com/test/a", "a")
	issue := mkIssue(t, env, pid, "close me")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "alice-token",
		Actor:          "alice",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	resp, bs := envDoRaw(t, env, http.MethodPost,
		issuePathRef(pid, issue.ShortID, "actions/close"),
		map[string]any{"actor": "alice", "source": "tui"},
		map[string]string{"Authorization": "Bearer alice-token"})
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")

	got, err := env.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	assert.Equal(t, "open", got.Status)
}

// fetchEvents polls /api/v1/events for the project and returns every event in
// chronological (id ASC) order.
func fetchEvents(t *testing.T, env *testenv.Env, projectID int64) []throttledEventRecord {
	t.Helper()
	var body struct {
		Events []throttledEventRecord `json:"events"`
	}
	envGetJSON(t, env,
		"/api/v1/projects/"+strconv.FormatInt(projectID, 10)+"/events?after_id=0&limit=1000",
		&body)
	return body.Events
}

// closeIssueWithEvidence posts a close request and returns the response paired
// with the body. Unlike closeIssueAs it does not assert 200, so callers can
// inspect refusals (e.g. 409 parent-has-open-children).
func closeIssueWithEvidence(
	t *testing.T, env *testenv.Env, projectID, issueNumber int64,
	actor, reason, message string, evidence []map[string]any,
) (*http.Response, []byte) {
	t.Helper()
	body := map[string]any{
		"actor":   actor,
		"reason":  reason,
		"message": message,
	}
	if evidence != nil {
		body["evidence"] = evidence
	}
	return envDoRaw(t, env, http.MethodPost,
		issuePath(projectID, issueNumber, "actions/close"), body, nil)
}

func TestParentCloseCompleteness_RefusesWhenOpenChildrenExist(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	child := createIssueViaHTTP(t, env, pid, "first child")
	postLink(t, env, pid, child, "parent", parent)

	resp, bs := closeIssueWithEvidence(t, env, pid, parent, "tester",
		"done",
		"Reviewed parent scope and confirmed all children are completed.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusConflict, "parent_has_open_children")
	assert.Contains(t, string(bs), "open children")
	assert.Contains(t, string(bs), "first child")
}

func TestParentCloseCompleteness_AllowsWhenChildrenClosed(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent")
	child := createIssueViaHTTP(t, env, pid, "child")
	postLink(t, env, pid, child, "parent", parent)

	// Close the child first with done + evidence.
	childResp, childBody := closeIssueWithEvidence(t, env, pid, child, "tester",
		"done",
		"Implemented the schema review and verified tests pass.",
		[]map[string]any{{"type": "commit", "sha": "def5678"}})
	require.Equalf(t, http.StatusOK, childResp.StatusCode, "child close: %s", string(childBody))

	// Parent close now succeeds because all children are closed.
	parentResp, parentBody := closeIssueWithEvidence(t, env, pid, parent, "tester",
		"done",
		"All children completed; reviewed the integrated outcome thoroughly.",
		[]map[string]any{{"type": "reviewed-paths", "paths": []string{"a.go"}}})
	require.Equalf(t, http.StatusOK, parentResp.StatusCode, "parent close: %s", string(parentBody))
}

func TestParentCloseCompleteness_TruncatesLongChildList(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent with many children")
	// Create more children than the sample limit (10) so the suffix renders.
	const totalChildren = 12
	for i := range totalChildren {
		child := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i))
		postLink(t, env, pid, child, "parent", parent)
	}

	resp, bs := closeIssueWithEvidence(t, env, pid, parent, "tester",
		"done",
		"Reviewed every child and confirmed all work is done.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusConflict, resp.StatusCode, string(bs))
	body := string(bs)
	assert.Contains(t, body, "open children")
	// 2 more = total - sample limit (12 - 10).
	assert.Truef(t, strings.Contains(body, "2 more"),
		"expected truncation suffix mentioning '2 more': %s", body)
	// The hint should reference the user-facing parent ref so the
	// suggested command is something the user can actually run.
	parentHint := fmt.Sprintf("kata show %s --json", refForIssue(t, env, parent))
	assert.Truef(t, strings.Contains(body, parentHint),
		"expected suffix hint %q: %s", parentHint, body)
}

func TestCloseDuplicateOf_RejectsMissingTarget(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	issue := createIssueViaHTTP(t, env, pid, "issue")

	// Target #999 does not exist in this project.
	resp, bs := closeIssueWithEvidence(t, env, pid, issue, "tester",
		"duplicate",
		"Same Safari race; merge there.",
		[]map[string]any{{"type": "duplicate-of", "issue_ref": "nope"}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	assert.Contains(t, string(bs), "does not exist")
}

func TestCloseDuplicateOf_RejectsSelfTarget(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	issue := createIssueViaHTTP(t, env, pid, "issue")

	resp, bs := closeIssueWithEvidence(t, env, pid, issue, "tester",
		"duplicate",
		"Same Safari race; merge there.",
		[]map[string]any{{"type": "duplicate-of", "issue_ref": refForIssue(t, env, issue)}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	assert.Contains(t, string(bs), "issue being closed")
}

func TestCloseSupersededBy_RejectsMissingTarget(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	issue := createIssueViaHTTP(t, env, pid, "issue")

	resp, bs := closeIssueWithEvidence(t, env, pid, issue, "tester",
		"superseded",
		"Replaced by the rewrite tracked elsewhere.",
		[]map[string]any{{"type": "superseded-by", "issue_ref": "nope"}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	assert.Contains(t, string(bs), "does not exist")
}

func TestCloseSupersededBy_RejectsSelfTarget(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	issue := createIssueViaHTTP(t, env, pid, "issue")

	resp, bs := closeIssueWithEvidence(t, env, pid, issue, "tester",
		"superseded",
		"Replaced by the rewrite tracked elsewhere.",
		[]map[string]any{{"type": "superseded-by", "issue_ref": refForIssue(t, env, issue)}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusBadRequest, "validation")
	assert.Contains(t, string(bs), "issue being closed")
}

func TestCloseDuplicateOf_AcceptsExistingTarget(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	other := createIssueViaHTTP(t, env, pid, "real target")
	issue := createIssueViaHTTP(t, env, pid, "duplicate of the other")

	resp, bs := closeIssueWithEvidence(t, env, pid, issue, "tester",
		"duplicate",
		"Same Safari race; merge there.",
		[]map[string]any{{"type": "duplicate-of", "issue_ref": refForIssue(t, env, other)}})
	require.Equalf(t, http.StatusOK, resp.StatusCode, "duplicate close: %s", string(bs))
}

func TestSiblingThrottle_DefaultAllowsBurstWithDistinctEvidence(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 5)
	for i := range 5 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	for i, c := range children {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"default policy should allow distinct-evidence sibling close %d: %s",
			i+1, string(bs))
	}
}

func TestSiblingThrottle_FourthCloseUnderSameParentRefusedWhenEnabled(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	// First three siblings close successfully with the same actor.
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	// Fourth close by the same actor under the same parent is refused.
	resp, bs := closeIssueWithEvidence(t, env, pid, children[3], "agent-a",
		"done",
		"Implementation of child 4 complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusTooManyRequests, "sibling_throttle")
	body := string(bs)
	assert.Contains(t, body, "sibling-close throttle")
	// The error should reference the parent issue short_id.
	assert.Contains(t, body, refForIssue(t, env, parent))
	assert.Contains(t, body, "last 60 sec")
}

// Parent links may span projects, so the sibling cohort can too. The
// throttle counts closes of all children under the shared parent regardless
// of which project each child lives in — distributing sibling closes across
// projects must not reset the counter.
func TestSiblingThrottle_CountsCrossProjectSiblings(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pidA := initLocalWorkspace(t, env, "hub-project")
	pidB := mkProject(t, env, "github.com/example/spoke-project", "spoke-project")
	parent := createIssueViaHTTP(t, env, pidA, "parent issue")
	parentIssue, err := env.DB.IssueByID(t.Context(), parent)
	require.NoError(t, err)

	spokeRefs := make([]string, 0, 3)
	for i := range 3 {
		c := createIssueViaHTTP(t, env, pidB, fmt.Sprintf("spoke child %d", i+1))
		spokeRefs = append(spokeRefs, "spoke-project#"+refForIssue(t, env, c))
		resp, _ := postLinkRaw(t, env, pidB, c, map[string]any{
			"actor": "agent-a", "type": "parent", "to_ref": parentIssue.UID})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		closeResp, bs := closeIssueWithEvidence(t, env, pidB, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of spoke child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, closeResp.StatusCode,
			"close spoke child %d: %s", i+1, string(bs))
	}

	hubChild := createIssueViaHTTP(t, env, pidA, "hub child")
	postLinkAs(t, env, pidA, hubChild, "agent-a", "parent", parent)
	resp, bs := closeIssueWithEvidence(t, env, pidA, hubChild, "agent-a",
		"done",
		"Implementation of hub child complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	assertAPIError(t, resp.StatusCode, bs, http.StatusTooManyRequests, "sibling_throttle")

	// Short_ids are only unique within a project, so the refusal text and
	// the close.throttled audit payload must qualify foreign cohort
	// members; a bare spoke sid could point a reviewer at the wrong hub
	// issue. The parent shares the refused close's project and stays bare.
	body := string(bs)
	for _, ref := range spokeRefs {
		assert.Contains(t, body, ref,
			"refusal must reference foreign siblings qualified")
	}
	assert.Contains(t, body, refForIssue(t, env, parent))

	events := fetchEvents(t, env, pidA)
	var throttled *throttledEventRecord
	for i := range events {
		if events[i].Type == "close.throttled" {
			throttled = &events[i]
			break
		}
	}
	require.NotNil(t, throttled, "expected a close.throttled event")
	var payload struct {
		Parent string   `json:"parent"`
		Cohort []string `json:"cohort"`
	}
	require.NoError(t, json.Unmarshal(throttled.Payload, &payload),
		"payload: %s", string(throttled.Payload))
	assert.Equal(t, refForIssue(t, env, parent), payload.Parent,
		"same-project parent stays bare")
	assert.ElementsMatch(t, spokeRefs, payload.Cohort,
		"foreign cohort members must be qualified in the audit payload")
}

// Same cross-project cohort rule for the repeated-message guard: an
// identical close message on a sibling in another project is still a
// duplicate.
func TestRepeatedMessageGuard_CountsCrossProjectSiblings(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pidA := initLocalWorkspace(t, env, "hub-project")
	pidB := mkProject(t, env, "github.com/example/spoke-project", "spoke-project")
	parent := createIssueViaHTTP(t, env, pidA, "parent issue")
	parentIssue, err := env.DB.IssueByID(t.Context(), parent)
	require.NoError(t, err)

	const message = "Verified fix across the shared component and tests pass."

	spokeChild := createIssueViaHTTP(t, env, pidB, "spoke child")
	resp, _ := postLinkRaw(t, env, pidB, spokeChild, map[string]any{
		"actor": "agent-a", "type": "parent", "to_ref": parentIssue.UID})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	closeResp, bs := closeIssueWithEvidence(t, env, pidB, spokeChild, "agent-a",
		"done", message,
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equalf(t, http.StatusOK, closeResp.StatusCode, "close spoke child: %s", string(bs))

	hubChild := createIssueViaHTTP(t, env, pidA, "hub child")
	postLinkAs(t, env, pidA, hubChild, "agent-a", "parent", parent)
	closeResp, bs = closeIssueWithEvidence(t, env, pidA, hubChild, "agent-a",
		"done", message,
		[]map[string]any{{"type": "commit", "sha": "def5678"}})
	assertAPIError(t, closeResp.StatusCode, bs, http.StatusTooManyRequests, "duplicate_message")

	// The prior close lives in another project: the refusal text and the
	// close.throttled payload must reference it qualified, not by a bare
	// short_id that is only unique within the hub project.
	spokeRef := "spoke-project#" + refForIssue(t, env, spokeChild)
	assert.Contains(t, string(bs), spokeRef,
		"refusal must reference the prior foreign close qualified")

	events := fetchEvents(t, env, pidA)
	var throttled *throttledEventRecord
	for i := range events {
		if events[i].Type == "close.throttled" {
			throttled = &events[i]
			break
		}
	}
	require.NotNil(t, throttled, "expected a close.throttled event")
	var payload struct {
		Parent string  `json:"parent"`
		Prior  *string `json:"prior"`
	}
	require.NoError(t, json.Unmarshal(throttled.Payload, &payload),
		"payload: %s", string(throttled.Payload))
	assert.Equal(t, refForIssue(t, env, parent), payload.Parent,
		"same-project parent stays bare")
	require.NotNil(t, payload.Prior, "duplicate-message path must set prior")
	assert.Equal(t, spokeRef, *payload.Prior,
		"foreign prior must be qualified in the audit payload")
}

func TestSiblingThrottle_AllowsFourthCloseWhenOldestSiblingIsOutsideDefaultWindow(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	resp, bs := closeIssueWithEvidence(t, env, pid, children[0], "agent-a",
		"done",
		"Implementation of child 1 complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1231"}})
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"close child 1: %s", string(bs))

	oldestOutsideWindow := time.Now().Add(-2 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	_, err := env.DB.ExecContext(t.Context(), `
		UPDATE events
		   SET created_at = ?
		 WHERE project_id = ?
		   AND issue_id = ?
		   AND type = 'issue.closed'`,
		oldestOutsideWindow, pid, children[0])
	require.NoError(t, err)

	for i, c := range children[1:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+2),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+2)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+2, string(bs))
	}

	resp, bs = closeIssueWithEvidence(t, env, pid, children[3], "agent-a",
		"done",
		"Implementation of child 4 complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"oldest sibling close should be outside the default throttle window: %s",
		string(bs))
}

func TestSiblingThrottle_UsesConfiguredWindowInRefusal(t *testing.T) {
	env := testenv.New(t,
		testenv.WithCloseThrottleEnabled(),
		testenv.WithCloseThrottleWindow(2*time.Minute))
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	resp, bs := closeIssueWithEvidence(t, env, pid, children[3], "agent-a",
		"done",
		"Implementation of child 4 complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))
	assert.Contains(t, string(bs), "last 2 min")
}

func TestSiblingThrottle_DifferentActorNotThrottled(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	// agent-a closes the first three.
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	// A different actor's fourth close is not throttled — the rule is per-actor.
	resp, bs := closeIssueWithEvidence(t, env, pid, children[3], "agent-b",
		"done",
		"Independent review by another actor of child 4 confirms it is done.",
		[]map[string]any{{"type": "commit", "sha": "def5678"}})
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"different actor close should succeed: %s", string(bs))
}

func TestSiblingThrottle_UnparentedIssuesNotThrottled(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	// Four issues with no parent link — the throttle only applies to siblings
	// under a shared parent, so all four closes should succeed.
	issues := make([]int64, 0, 4)
	for i := range 4 {
		issues = append(issues, createIssueViaHTTP(t, env, pid,
			fmt.Sprintf("standalone %d", i+1)))
	}
	for i, n := range issues {
		resp, bs := closeIssueWithEvidence(t, env, pid, n, "agent-a",
			"done",
			fmt.Sprintf("Standalone issue %d implementation complete and verified.", i+1),
			[]map[string]any{{"type": "commit", "sha": "abc1234"}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close standalone %d: %s", i+1, string(bs))
	}
}

func TestRepeatedMessageGuard_RefusesIdenticalSiblingMessage(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	b := createIssueViaHTTP(t, env, pid, "child b")
	postLink(t, env, pid, a, "parent", parent)
	postLink(t, env, pid, b, "parent", parent)

	msg := "Schema review complete; table remains metadata-only and unchanged."
	// First close succeeds.
	firstResp, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata-a"}})
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first close: %s", string(firstBody))

	// Second close with the same message under the same parent by the same
	// actor is refused with 429 duplicate_message.
	resp, bs := closeIssueWithEvidence(t, env, pid, b, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata-b"}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))
	assertAPIError(t, resp.StatusCode, bs, http.StatusTooManyRequests, "duplicate_message")
	body := string(bs)
	assert.Contains(t, body, "identical close message")
	// The refusal should reference the prior close's issue short_id.
	assert.Contains(t, body, refForIssue(t, env, a))
}

func TestClose_DefaultAllowsSiblingClosesWithSameCommitEvidence(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	b := createIssueViaHTTP(t, env, pid, "child b")
	postLink(t, env, pid, a, "parent", parent)
	postLink(t, env, pid, b, "parent", parent)

	firstResp, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"done",
		"Implementation of child a complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first close: %s", string(firstBody))

	resp, bs := closeIssueWithEvidence(t, env, pid, b, "agent-a",
		"done",
		"Implementation of child b complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(bs))
}

func TestRepeatedMessageGuard_SkipsForWontfix(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	b := createIssueViaHTTP(t, env, pid, "child b")
	postLink(t, env, pid, a, "parent", parent)
	postLink(t, env, pid, b, "parent", parent)

	msg := "Decided not to fix this issue; it falls outside of the current milestone scope."
	// Both wontfix closes with identical messages succeed — the guard only
	// applies to done / audit-no-change reasons.
	firstResp, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"wontfix", msg, nil)
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first wontfix close: %s", string(firstBody))
	secondResp, secondBody := closeIssueWithEvidence(t, env, pid, b, "agent-a",
		"wontfix", msg, nil)
	require.Equalf(t, http.StatusOK, secondResp.StatusCode,
		"second wontfix close: %s", string(secondBody))
}

func TestRepeatedMessageGuard_SkipsForUnparentedIssues(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	// Two issues with no parent link — the rule applies only to siblings
	// under a shared parent, so identical messages should be allowed.
	a := createIssueViaHTTP(t, env, pid, "standalone a")
	b := createIssueViaHTTP(t, env, pid, "standalone b")

	msg := "Fixed the issue and verified the auth tests pass cleanly across the suite."
	firstResp, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"done", msg,
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first close: %s", string(firstBody))
	secondResp, secondBody := closeIssueWithEvidence(t, env, pid, b, "agent-a",
		"done", msg,
		[]map[string]any{{"type": "commit", "sha": "def5678"}})
	require.Equalf(t, http.StatusOK, secondResp.StatusCode,
		"second close: %s", string(secondBody))
}

// TestRepeatedMessageGuard_SkipsSelfAfterReopen pins the
// reopen-then-reclose path: when an issue is closed with message M,
// reopened, and then re-closed with the same message M, the guard
// must NOT match against the issue's OWN prior close. The repeated-
// message rule is intended to catch identical prose across SIBLING
// issues, not to block a legitimate re-close of one issue.
func TestRepeatedMessageGuard_SkipsSelfAfterReopen(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	postLink(t, env, pid, a, "parent", parent)

	msg := "Schema review complete; table remains metadata-only and unchanged."
	first, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata"}})
	require.Equalf(t, http.StatusOK, first.StatusCode,
		"first close: %s", string(firstBody))

	reopen, reopenBody := envDoRaw(t, env, http.MethodPost,
		issuePath(pid, a, "actions/reopen"),
		map[string]any{"actor": "agent-a"}, nil)
	require.Equalf(t, http.StatusOK, reopen.StatusCode,
		"reopen: %s", string(reopenBody))

	// Re-closing with the same message under the same actor must
	// succeed — the prior close is on THIS issue, not a sibling.
	second, secondBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata"}})
	require.Equalf(t, http.StatusOK, second.StatusCode,
		"re-close after reopen must not match against the issue's own prior close: %s",
		string(secondBody))
}

// TestSiblingThrottle_SkipsSelfAfterReopen pins that an issue's own
// prior close does not count toward the burst-throttle quota after
// reopen. Otherwise an actor could exhaust the limit by repeatedly
// reopening one issue.
func TestSiblingThrottle_SkipsSelfAfterReopen(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	// Close all four children — the fourth would trip the throttle.
	// Close only the first three for now to stay under the limit.
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and verified.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	// Reopen + re-close children[0] with a distinct message. Without
	// the self-exclude filter, children[0]'s prior close would still
	// count, putting recent siblings at 3 and the re-close at #4 →
	// 429. With the filter it counts at 2 prior siblings (children[1],
	// [2]) and succeeds.
	reopen, reopenBody := envDoRaw(t, env, http.MethodPost,
		issuePath(pid, children[0], "actions/reopen"),
		map[string]any{"actor": "agent-a"}, nil)
	require.Equalf(t, http.StatusOK, reopen.StatusCode,
		"reopen: %s", string(reopenBody))

	resp, bs := closeIssueWithEvidence(t, env, pid, children[0], "agent-a",
		"done",
		"Re-closing after reopen with new prose verifying the fix sticks.",
		[]map[string]any{{"type": "commit", "sha": "def5678"}})
	require.Equalf(t, http.StatusOK, resp.StatusCode,
		"re-close after reopen must not count own prior close: %s",
		string(bs))
}

// TestRepeatedMessageGuard_SkipsTUIBypassEmptyMessage pins the
// TUI-consecutive-close path: two TUI closes of sibling issues under
// the same parent within the 30-min window each carry an empty
// message (the TUI bypass stores reason="done", message=""). Without
// the empty-norm short-circuit in CheckRepeatedMessageGuard, the
// second close would match the first's empty message and be refused
// as duplicate_message, breaking the interactive close keystroke.
func TestRepeatedMessageGuard_SkipsTUIBypassEmptyMessage(t *testing.T) {
	env := testenv.New(t)
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	b := createIssueViaHTTP(t, env, pid, "child b")
	postLink(t, env, pid, a, "parent", parent)
	postLink(t, env, pid, b, "parent", parent)

	tuiClose := func(issueID int64) (*http.Response, []byte) {
		return envDoRaw(t, env, http.MethodPost,
			issuePath(pid, issueID, "actions/close"),
			map[string]any{"actor": "agent-a", "source": "tui"}, nil)
	}
	firstResp, firstBody := tuiClose(a)
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first TUI close: %s", string(firstBody))
	secondResp, secondBody := tuiClose(b)
	require.Equalf(t, http.StatusOK, secondResp.StatusCode,
		"second TUI close must not 429 on empty-message match: %s",
		string(secondBody))
}

func TestThrottle_EmitsCloseThrottledEvent_SiblingBurst(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}

	// First three siblings close successfully.
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	// Fourth close is throttled.
	resp, bs := closeIssueWithEvidence(t, env, pid, children[3], "agent-a",
		"done",
		"Implementation of child 4 complete and tested.",
		[]map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))

	// The throttle should have emitted a close.throttled event for the
	// refused issue (children[3]) with reason=sibling-burst, parent ==
	// the parent's user-facing number, and the recent-sibling cohort.
	events := fetchEvents(t, env, pid)
	var throttled *throttledEventRecord
	for i := range events {
		if events[i].Type == "close.throttled" {
			throttled = &events[i]
			break
		}
	}
	require.NotNil(t, throttled, "expected one close.throttled event")
	assert.Equal(t, "agent-a", throttled.Actor)
	require.NotNil(t, throttled.IssueShortID)
	assert.Equal(t, refForIssue(t, env, children[3]), *throttled.IssueShortID,
		"event should be attached to the refused issue")

	var payload struct {
		Reason string   `json:"reason"`
		Parent string   `json:"parent"`
		Cohort []string `json:"cohort"`
		Prior  *string  `json:"prior,omitempty"`
	}
	require.NoError(t, json.Unmarshal(throttled.Payload, &payload),
		"payload: %s", string(throttled.Payload))
	assert.Equal(t, "sibling-burst", payload.Reason)
	assert.Equal(t, refForIssue(t, env, parent), payload.Parent)
	assert.Nil(t, payload.Prior, "sibling-burst path should not set prior")
	// cohort = the three closes that triggered the throttle, in some order.
	wantCohort := make([]string, 0, 3)
	for _, c := range children[:3] {
		wantCohort = append(wantCohort, refForIssue(t, env, c))
	}
	assert.ElementsMatch(t, wantCohort, payload.Cohort,
		"cohort should list the recent sibling closes")
}

func TestThrottle_EmitsCloseThrottledEvent_DuplicateMessage(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	a := createIssueViaHTTP(t, env, pid, "child a")
	b := createIssueViaHTTP(t, env, pid, "child b")
	postLink(t, env, pid, a, "parent", parent)
	postLink(t, env, pid, b, "parent", parent)

	msg := "Schema review complete; table remains metadata-only and unchanged."
	firstResp, firstBody := closeIssueWithEvidence(t, env, pid, a, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata-a"}})
	require.Equalf(t, http.StatusOK, firstResp.StatusCode,
		"first close: %s", string(firstBody))

	resp, bs := closeIssueWithEvidence(t, env, pid, b, "agent-a",
		"audit-no-change", msg,
		[]map[string]any{{"type": "no-change-audit", "rationale": "metadata-b"}})
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))

	events := fetchEvents(t, env, pid)
	var throttled *throttledEventRecord
	for i := range events {
		if events[i].Type == "close.throttled" {
			throttled = &events[i]
			break
		}
	}
	require.NotNil(t, throttled, "expected one close.throttled event")
	require.NotNil(t, throttled.IssueShortID)
	assert.Equal(t, refForIssue(t, env, b), *throttled.IssueShortID)

	var payload struct {
		Reason string   `json:"reason"`
		Parent string   `json:"parent"`
		Cohort []string `json:"cohort"`
		Prior  *string  `json:"prior,omitempty"`
	}
	require.NoError(t, json.Unmarshal(throttled.Payload, &payload),
		"payload: %s", string(throttled.Payload))
	assert.Equal(t, "duplicate-message", payload.Reason)
	assert.Equal(t, refForIssue(t, env, parent), payload.Parent)
	assert.Empty(t, payload.Cohort,
		"duplicate-message path should not set cohort")
	require.NotNil(t, payload.Prior,
		"duplicate-message path should set prior to the matching close")
	assert.Equal(t, refForIssue(t, env, a), *payload.Prior)
}

func TestThrottle_DryRunDoesNotEmitEvent(t *testing.T) {
	env := testenv.New(t, testenv.WithCloseThrottleEnabled())
	pid := initLocalWorkspace(t, env, "kata")
	parent := createIssueViaHTTP(t, env, pid, "parent issue")
	children := make([]int64, 0, 4)
	for i := range 4 {
		c := createIssueViaHTTP(t, env, pid, fmt.Sprintf("child %d", i+1))
		postLink(t, env, pid, c, "parent", parent)
		children = append(children, c)
	}
	for i, c := range children[:3] {
		resp, bs := closeIssueWithEvidence(t, env, pid, c, "agent-a",
			"done",
			fmt.Sprintf("Implementation of child %d complete and tested.", i+1),
			[]map[string]any{{"type": "commit", "sha": fmt.Sprintf("abc123%d", i+1)}})
		require.Equalf(t, http.StatusOK, resp.StatusCode,
			"close child %d: %s", i+1, string(bs))
	}

	resp, bs := envDoRaw(t, env, http.MethodPost,
		issuePath(pid, children[3], "actions/close"),
		map[string]any{
			"actor":   "agent-a",
			"reason":  "done",
			"message": "Implementation of child 4 complete and tested.",
			"evidence": []map[string]any{
				{"type": "commit", "sha": "abc1234"},
			},
			"dry_run": true,
		}, nil)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode, string(bs))

	for _, ev := range fetchEvents(t, env, pid) {
		assert.NotEqualf(t, "close.throttled", ev.Type,
			"dry-run throttle must not emit close.throttled (got payload %s)",
			string(ev.Payload))
	}
}

type afterCloseStore struct {
	db.Storage
	after func(context.Context, int64) error
}

func (s *afterCloseStore) CloseIssueGuarded(ctx context.Context, p db.CloseIssueParams) (db.Issue, []db.Event, bool, error) {
	issue, events, changed, err := s.Storage.CloseIssueGuarded(ctx, p)
	if err == nil && changed && s.after != nil {
		err = s.after(ctx, p.IssueID)
	}
	return issue, events, changed, err
}

func TestCloseParentHint_ParentAtClose(t *testing.T) {
	var wrapped *afterCloseStore
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		wrapped = &afterCloseStore{Storage: cfg.DB}
		cfg.DB = wrapped
	})
	pid := initLocalWorkspace(t, env, "kata")
	original := createIssueViaHTTP(t, env, pid, "original parent")
	other := createIssueViaHTTP(t, env, pid, "other parent")
	child := createIssueViaHTTP(t, env, pid, "child")
	postLink(t, env, pid, child, "parent", original)
	wrapped.after = func(ctx context.Context, issueID int64) error {
		link, err := env.DB.ParentOf(ctx, issueID)
		if err != nil {
			return err
		}
		if err := env.DB.DeleteLinkByID(ctx, link.ID); err != nil {
			return err
		}
		_, err = env.DB.CreateLink(ctx, db.CreateLinkParams{FromIssueID: issueID, ToIssueID: other, Type: "parent", Author: "tester"})
		return err
	}
	resp, result := closeIssueWithEvidence(t, env, pid, child, "tester", "done", "Completed the requested work and verified the result.", []map[string]any{{"type": "commit", "sha": "abc1234"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(result))
	assert.Contains(t, string(result), `"qualified_id":"kata#`+refForIssue(t, env, original)+`"`)
	assert.NotContains(t, string(result), `"qualified_id":"kata#`+refForIssue(t, env, other)+`"`)
}

func TestCloseParentHint_ConcurrentStores(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		project, err := store.CreateProject(t.Context(), "example-project")
		require.NoError(t, err)
		parent, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Parent", Author: "tester"})
		require.NoError(t, err)
		var children []db.Issue
		for _, title := range []string{"First", "Last"} {
			child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "tester"})
			require.NoError(t, err)
			_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester"})
			require.NoError(t, err)
			children = append(children, child)
		}
		type result struct {
			events []db.Event
			err    error
		}
		results := make(chan result, len(children))
		start := make(chan struct{})
		for _, child := range children {
			go func() {
				<-start
				var events []db.Event
				err := store.RetryTransient(t.Context(), func() error {
					var err error
					_, events, _, err = store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{IssueID: child.ID, Reason: "done", Actor: "tester", Message: "Completed and verified the requested work."})
					return err
				})
				results <- result{events, err}
			}()
		}
		close(start)
		ready := 0
		for range children {
			select {
			case result := <-results:
				require.NoError(t, result.err)
				require.NotEmpty(t, result.events)
				if result.events[0].ReadyParentID == parent.ID {
					ready++
				}
			case <-time.After(30 * time.Second):
				t.Fatal("concurrent closes did not finish")
			}
		}
		assert.Equal(t, 1, ready)
		for _, state := range []string{"closed", "archived", "other-project-child"} {
			t.Run(state, func(t *testing.T) {
				parentProject, err := store.CreateProject(t.Context(), "parent-"+state)
				require.NoError(t, err)
				parent, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Parent", Author: "tester"})
				require.NoError(t, err)
				if state == "closed" {
					_, _, _, err = store.CloseIssue(t.Context(), parent.ID, "done", "tester", "Completed the parent work and verified the result.", nil)
					require.NoError(t, err)
				}
				child, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Child", Author: "tester"})
				require.NoError(t, err)
				_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester"})
				require.NoError(t, err)
				if state == "archived" {
					_, _, err = store.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: parentProject.ID, Actor: "tester", Force: true})
					require.NoError(t, err)
				}
				if state == "other-project-child" {
					sibling, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: parentProject.ID, Title: "Sibling", Author: "tester"})
					require.NoError(t, err)
					_, err = store.CreateLink(t.Context(), db.CreateLinkParams{FromIssueID: sibling.ID, ToIssueID: parent.ID, Type: "parent", Author: "tester"})
					require.NoError(t, err)
				}
				_, events, changed, err := store.CloseIssueGuarded(t.Context(), db.CloseIssueParams{IssueID: child.ID, Reason: "done", Actor: "tester", Message: "Completed the requested work and verified the result."})
				require.NoError(t, err)
				require.True(t, changed)
				require.NotEmpty(t, events)
				assert.Zero(t, events[0].ReadyParentID)
			})
		}
	})
}

func TestCloseIssue_ProofOptionalForLocalBrowserDone(t *testing.T) {
	const localBrowser = daemon.PrincipalWebLocal
	for _, tc := range []struct {
		name      string
		principal daemon.PrincipalKind // empty: no browser session, as CLI and MCP close
		token     string
		body      string
		verify    bool
		status    int
		code      string
	}{
		{name: "blank done", principal: localBrowser, body: `"reason":"done"`, status: http.StatusOK},
		{name: "commit without a note", principal: localBrowser, status: http.StatusOK,
			body: `"reason":"done","evidence":[{"type":"commit","sha":"1a2b3c4d"}]`},
		{name: "malformed commit", principal: localBrowser, status: http.StatusBadRequest, code: "validation",
			body: `"reason":"done","evidence":[{"type":"commit","sha":"fixed"}]`},
		{name: "duplicate without a target", principal: localBrowser, body: `"reason":"duplicate"`,
			status: http.StatusBadRequest, code: "validation"},
		{name: "needs confirmation", principal: localBrowser, body: `"reason":"done"`, verify: true,
			status: http.StatusConflict, code: "confirmation_required"},
		{name: "no session", body: `"reason":"done"`, status: http.StatusBadRequest, code: "validation"},
		{name: "static token sign-in", principal: daemon.PrincipalStaticToken, token: "static-token",
			body: `"reason":"done"`, status: http.StatusBadRequest, code: "validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			project, err := d.db.CreateProject(t.Context(), "example-workspace")
			require.NoError(t, err)
			issue, _, err := d.db.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: project.ID, Title: "Buy a domain", Author: "setup",
			})
			require.NoError(t, err)
			if tc.verify {
				_, err = d.db.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
					IssueID: issue.ID, Actor: "setup",
					Patch: map[string]jsontext.Value{"verify.required": jsontext.Value("true")},
				})
				require.NoError(t, err)
			}
			cfg := daemon.ServerConfig{
				DB: d.db, StartedAt: d.now, Auth: config.AuthConfig{Token: tc.token},
			}
			policy := daemon.ListenerPolicy{Kind: daemon.ListenerSocket}
			var issued daemon.IssuedWebSession
			if tc.principal != "" {
				manager, err := daemon.NewWebSessionManager(daemon.WebSessionManagerConfig{
					Origin: "http://127.0.0.1:27123", InstanceID: "instance_a",
					Writable: true, Updates: "sse", Auth: cfg.Auth, DB: d.db,
				})
				require.NoError(t, err)
				issued, err = manager.IssueSession(daemon.Principal{Kind: tc.principal}, "/kata")
				require.NoError(t, err)
				cfg.WebSessions = manager
				policy = daemon.ListenerPolicy{
					Kind: daemon.ListenerBrowser, Origin: "http://127.0.0.1:27123", RequireBrowserSession: true,
				}
			}
			server := daemon.NewServer(cfg)
			t.Cleanup(func() { _ = server.Close() })
			handler, err := server.HandlerFor(policy)
			require.NoError(t, err)

			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"http://127.0.0.1:27123"+issuePathRef(project.ID, issue.ShortID, "actions/close"),
				strings.NewReader(`{"actor":"owner",`+tc.body+`}`))
			request.Host = "127.0.0.1:27123"
			request.RemoteAddr = "127.0.0.1:40123"
			request.Header.Set("Content-Type", "application/json")
			if tc.principal != "" {
				request.Header.Set("Origin", "http://127.0.0.1:27123")
				request.Header.Set("X-Kata-Web-Session", issued.Session)
				request.Header.Set("X-Kata-CSRF", issued.CSRF)
				request.AddCookie(cfg.WebSessions.Cookie(issued.Cookie))
			}
			response := httptest.NewRecorder()

			handler.ServeHTTP(response, request)

			got, err := d.db.IssueByID(t.Context(), issue.ID)
			require.NoError(t, err)
			if tc.status == http.StatusOK {
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				assert.Equal(t, "closed", got.Status)
				return
			}
			assertAPIError(t, response.Code, response.Body.Bytes(), tc.status, tc.code)
			assert.Equal(t, "open", got.Status)
		})
	}
}
