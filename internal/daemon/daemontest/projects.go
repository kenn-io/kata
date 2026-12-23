package daemontest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// ProjectAccessCanary is text that only members of the private project may see.
const ProjectAccessCanary = "relay-private-canary"

// ProjectAccessFixture is a daemon with a private and a public project.
type ProjectAccessFixture struct {
	Store           db.Storage
	Server          *httptest.Server
	Private, Public db.Project
	Issue, Visible  db.Issue
	Team            db.Team
	TokenSuffix     string
	Broadcaster     *httpd.EventBroadcaster
	Handler         http.Handler
	API             huma.API
}

// NewProjectAccessFixture starts the daemon on store. An optional suffix keeps
// names and tokens unique when tests share a database.
func NewProjectAccessFixture(t *testing.T, store db.Storage, suffix ...string) ProjectAccessFixture {
	t.Helper()
	ctx := t.Context()
	privateName, publicName := "restricted-project", "shared-project"
	teamName := "engineering"
	tokenSuffix := ""
	if len(suffix) > 0 && suffix[0] != "" {
		privateName += "-" + suffix[0]
		publicName += "-" + suffix[0]
		teamName += "-" + suffix[0]
		tokenSuffix = suffix[0]
	}
	private, err := store.CreateProject(ctx, privateName)
	require.NoError(t, err)
	public, err := store.CreateProject(ctx, publicName)
	require.NoError(t, err)
	visible, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: public.ID, Title: "Visible task", Author: "member"})
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: private.ID, Title: ProjectAccessCanary, Body: ProjectAccessCanary, Author: "member"})
	require.NoError(t, err)
	team, _, err := store.CreateTeam(ctx, teamName, "admin")
	require.NoError(t, err)
	_, err = store.SetTeamMembership(ctx, team.UID, "member", true, "admin")
	require.NoError(t, err)
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: private.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "admin")
	require.NoError(t, err)
	for _, actor := range []string{"member", "nonmember"} {
		plaintext := actor + "-test-token"
		if tokenSuffix != "" {
			plaintext = actor + "-" + tokenSuffix + "-test-token"
		}
		_, _, err = store.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: plaintext, Actor: actor, AdminActor: "admin"})
		require.NoError(t, err)
	}
	broadcaster := httpd.NewEventBroadcaster()
	server := daemon.NewServer(httpd.Config{DB: store, Broadcaster: broadcaster, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	handler := server.Handler()
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	return ProjectAccessFixture{Store: store, Server: httpServer, Private: private, Public: public, Issue: issue, Visible: visible, Team: team, TokenSuffix: tokenSuffix, Broadcaster: broadcaster, Handler: handler, API: server.API()}
}

// Request sends a request as actor and returns the status, headers, and body.
func (f ProjectAccessFixture) Request(t *testing.T, method, path, actor string, body any, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, f.Server.URL+path, bytes.NewReader(data))
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if actor != "" {
		token := actor + "-test-token"
		if f.TokenSuffix != "" && actor != "admin" {
			token = actor + "-" + f.TokenSuffix + "-test-token"
		}
		if actor == "admin" {
			token = "bootstrap-test-token"
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := f.Server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, raw
}

// CommentProjectHostAccess is a host access policy that denies one project.
type CommentProjectHostAccess struct {
	DeniedProjectID int64
}

// Authorize denies requests that touch the denied project.
func (a CommentProjectHostAccess) Authorize(
	_ context.Context,
	request httpd.HostAccessRequest,
) (httpd.HostAccessDecision, error) {
	if slices.Contains(request.Operation.ProjectIDs, a.DeniedProjectID) {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

// SeedProjectAndIssue creates a project with one issue.
func SeedProjectAndIssue(t *testing.T, env *testenv.Env) (db.Project, db.Issue) {
	t.Helper()
	p := SeedProject(t, env, "mp")
	iss, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: p.ID, Title: "x", Author: "tester",
	})
	require.NoError(t, err)
	return p, iss
}

// ImportEndpointItem returns a valid import item with overrides applied.
func ImportEndpointItem(overrides map[string]any) map[string]any {
	item := map[string]any{
		"external_id": "beads-invalid",
		"title":       "Imported",
		"body":        "body",
		"author":      "alice",
		"status":      "open",
		"created_at":  "2026-05-01T10:00:00Z",
		"updated_at":  "2026-05-01T10:00:00Z",
	}
	maps.Copy(item, overrides)
	return item
}

// ImportEndpointPath returns the import URL path of a project.
func ImportEndpointPath(projectID int64) string {
	return "/api/v1/projects/" + strconv.FormatInt(projectID, 10) + "/imports"
}

// CreateImportTestProject creates a project named name.
func CreateImportTestProject(t *testing.T, env *testenv.Env, _ string, name string) db.Project {
	t.Helper()
	p, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	return p
}

// RequestProjectScopeHeader is the header that limits a request to some projects.
const RequestProjectScopeHeader = "X-Kata-Project-Scope"

// RequestScopeValue encodes project references for RequestProjectScopeHeader.
func RequestScopeValue(t *testing.T, refs ...string) string {
	t.Helper()
	raw, err := json.Marshal(refs)
	require.NoError(t, err)
	return string(raw)
}
