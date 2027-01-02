package issueapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssueScopedTokenCannotAttachAliasThroughProjectResolution(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	otherProject, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)

	expiresAt := time.Now().UTC().Add(time.Hour)
	token, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker-a", AdminActor: db.BootstrapActor,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)

	cfg := httpd.Config{DB: env.DB}
	server := testenv.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{
			Kind: httpd.PrincipalDBToken, Subject: token.Actor, Actor: token.Actor,
			TokenID: token.ID, Scope: token.Scope, ExpiresAt: token.ExpiresAt,
		})
		server.Handler().ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)

	aliasIdentity := "https://daemon.example/example-workspace.git"
	headers := map[string]string{
		"X-Kata-Project-Alias":      aliasIdentity,
		"X-Kata-Project-Alias-Kind": "git",
	}
	comments := "/api/v1/projects/name:example-project/issues/" + root.ShortID + "/comments"
	body := map[string]string{"actor": "worker-a", "body": "progress"}
	resp := daemontest.PostWithHeader(t, ts, comments, headers, body)
	require.Equal(t, http.StatusOK, resp.Status, string(resp.Body))
	_, err = env.DB.AliasByIdentity(t.Context(), aliasIdentity)
	require.ErrorIs(t, err, db.ErrNotFound)

	for _, name := range []string{"missing-project", "other-project"} {
		resp = daemontest.PostWithHeader(t, ts, "/api/v1/projects/"+nameSelector(name)+"/issues", headers,
			map[string]string{"actor": "worker-a", "title": "never created"})
		require.Equal(t, http.StatusNotFound, resp.Status, string(resp.Body))
		require.JSONEq(t, `{"status":404,"error":{"code":"not_found","message":"resource not found"}}`, string(resp.Body), name)
	}

	_, err = env.DB.AliasByIdentity(t.Context(), aliasIdentity)
	require.ErrorIs(t, err, db.ErrNotFound,
		"a rejected scoped request must not leave an alias attached")
	aliases, err := env.DB.ProjectAliases(t.Context(), otherProject.ID)
	require.NoError(t, err)
	require.Empty(t, aliases)

	// A shared remote must not override the granted project name.
	_, err = env.DB.AttachAlias(t.Context(), otherProject.ID, aliasIdentity, "git")
	require.NoError(t, err)
	resp = daemontest.PostWithHeader(t, ts, comments, headers, body)
	require.Equal(t, http.StatusOK, resp.Status, string(resp.Body))
	alias, err := env.DB.AliasByIdentity(t.Context(), aliasIdentity)
	require.NoError(t, err)
	require.Equal(t, otherProject.ID, alias.ProjectID)

	// The grant itself still resolves its own project through the same
	// wrapper without an alias.
	numeric := "/api/v1/projects/" + nameSelector("example-project") + "/issues"
	resp = daemontest.PostWithHeader(t, ts, numeric, nil, map[string]any{
		"actor": "worker-a", "title": "in-scope child",
		"links": []map[string]any{{"type": "parent", "to_ref": root.ShortID}},
	})
	require.Equal(t, http.StatusOK, resp.Status, string(resp.Body))
}

func nameSelector(name string) string { return "name:" + name }
