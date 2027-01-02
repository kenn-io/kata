package projectcmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestProjectsMetaScopedRead(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	root, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Delegated work", Author: "coordinator"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "full-token", Actor: "coordinator", AdminActor: db.BootstrapActor})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "full-token")
	realdaemon.RequireCmdOutput(t, env, "projects", "meta", "set", project.Name, "group", "research")
	assert.Equal(t, "research\n", realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, "group"))
	expiry := time.Now().Add(time.Hour)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "scoped-reader-token", Actor: "reader", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "scoped-reader-token")
	_, writeErr := realdaemon.RunCmdOutput(t, env, "projects", "meta", "unset", project.Name, "group")
	write := clitest.RequireCLIError(t, writeErr, cli.ExitAuth)
	assert.Equal(t, cli.KindAuth, write.Kind)
	out, err := realdaemon.RunCmdOutput(t, env, "projects", "meta", "get", project.Name, "group", "--json")
	read := clitest.RequireCLIError(t, err, write.ExitCode)
	assert.Equal(t, write.Kind, read.Kind)
	assert.Empty(t, out)
	assert.Contains(t, err.Error(), "project metadata")
}

func TestProjectsMetaUnknownScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects" {
			_, _ = w.Write([]byte(`{"projects":[{"id":7,"name":"example","aliases":[]}]}`))
			return
		}
		if r.URL.Path == "/api/v1/instance" {
			_, _ = w.Write([]byte(`{"auth":{"scope":{"kind":"future_scope"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"project":{"id":7,"name":"example","revision":1,"metadata":{}}}`))
	}))
	t.Cleanup(srv.Close)
	out, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL), "projects", "meta", "get", "7", "key")
	require.Error(t, err)
	assert.Empty(t, out)
}

func TestProjectsMetaIfMatch(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	ref := clitest.Itoa(project.ID)
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "meta", "set", ref, "key", "value", "--if-match", "rev-99")
	_ = clitest.RequireCLIError(t, err, cli.ExitConfirm)
	realdaemon.RequireCmdOutput(t, env, "projects", "meta", "set", ref, "key", "value", "--if-match", "1")
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "meta", "unset", ref, "key", "--if-match", "1")
	_ = clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, "value\n", realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", ref, "key"))
	realdaemon.RequireCmdOutput(t, env, "projects", "meta", "unset", ref, "key", "--if-match", "rev-2")
	_, err = realdaemon.RunCmdOutput(t, env, "projects", "meta", "set", ref, "key", "value", "--if-match", "")
	require.Error(t, err)
}

func TestProjectsMetaRoundTrip(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	alias := "github.com/example/metadata-fixture"
	_, err = env.DB.AttachAlias(t.Context(), project.ID, alias, "git")
	require.NoError(t, err)

	const (
		label    = "fixture.label"
		settings = "fixture.settings"
		raw      = `{"threshold":9007199254740993,"flags":[true,"true"]}`
	)
	realdaemon.RequireCmdOutput(t, env, "projects", "meta", "set", alias, label, "true")
	decode := func(s string) projectMetaOutput {
		t.Helper()
		var got projectMetaOutput
		require.NoError(t, json.Unmarshal([]byte(s), &got))
		assert.Equal(t, project.ID, got.ProjectID)
		assert.Equal(t, project.Name, got.Project)
		return got
	}

	labelJSON := decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, label, "--json"))
	assert.Equal(t, label, labelJSON.Key)
	assert.Equal(t, `"true"`, string(labelJSON.Value))
	assert.Nil(t, labelJSON.Changed)
	assert.Equal(t, "true\n", realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, label))

	saved := decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "set", clitest.Itoa(project.ID), settings, raw, "--json-value", "--json"))
	require.NotNil(t, saved.Changed)
	assert.True(t, *saved.Changed)
	got := decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, settings, "--json"))
	assert.Equal(t, saved.Revision, got.Revision)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(got.Value, &fields))
	assert.Equal(t, "9007199254740993", string(fields["threshold"]))
	assert.Equal(t, `[true,"true"]`, string(fields["flags"]))

	removed := decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "unset", alias, settings, "--json"))
	require.NotNil(t, removed.Changed)
	assert.True(t, *removed.Changed)
	assert.Equal(t, "null", string(removed.Value))
	assert.Empty(t, realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, settings))
	missing := decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, settings, "--json"))
	assert.Equal(t, "null", string(missing.Value))
	assert.Equal(t, `"true"`, string(decode(realdaemon.RequireCmdOutput(t, env, "projects", "meta", "get", project.Name, label, "--json")).Value))

	_, err = realdaemon.RunCmdOutput(t, env, "projects", "meta", "get", "absent-project", label)
	ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
	assert.Equal(t, cli.KindNotFound, ce.Kind)
}

func TestProjectsMetaRejectsInvalidValueBeforeDaemon(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected request", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		key, value, want string
	}{
		{"fixture.key", "null", "kata projects meta unset"},
		{"fixture.key", "true false", "trailing data"},
		{"fixture.key", "{", "invalid JSON"},
		{" ", "true", "key must be non-empty"},
	} {
		_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
			"projects", "meta", "set", "example-project", tc.key, tc.value, "--json-value")
		assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, tc.want)
	}
	assert.Zero(t, calls.Load())
}

func TestProjectsMetaMutationUsesTypedRouteWithoutPreRead(t *testing.T) {
	var writes atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			assert.Equal(t, "aliases", r.URL.Query().Get("include"))
			_, _ = w.Write([]byte(`{"projects":[{"id":7,"name":"example-project","aliases":[]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/7/metadata":
			writes.Add(1)
			var req struct {
				Actor string                    `json:"actor"`
				Patch map[string]jsontext.Value `json:"patch"`
			}
			if assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				assert.Equal(t, "test-actor", req.Actor)
				assert.Len(t, req.Patch, 1)
				assert.Equal(t, "true", string(req.Patch["fixture.flag"]))
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"not permitted"}}`))
		default:
			t.Errorf("unexpected metadata request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
		"--as", "test-actor", "projects", "meta", "set", "example-project", "fixture.flag", "true", "--json-value")
	var cliErr *cli.Error
	require.ErrorAs(t, err, &cliErr)
	assert.Equal(t, http.StatusForbidden, cliErr.HTTPStatus)
	assert.Equal(t, "forbidden", cliErr.Code)
	assert.Equal(t, int64(1), writes.Load())
}

func TestProjectsMetaPreservesTransportError(t *testing.T) {
	for _, tc := range []struct {
		action, route string
	}{
		{"get", "GET /api/v1/projects/7"},
		{"unset", "POST /api/v1/projects/7/metadata"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/instance", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"auth":{"kind":"local"}}`))
			})
			mux.HandleFunc("GET /api/v1/projects", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"projects":[{"id":7,"name":"example-project","aliases":[]}]}`))
			})
			mux.HandleFunc(tc.route, func(w http.ResponseWriter, _ *http.Request) {
				// A truncated body makes the generated client return a nil response.
				w.Header().Set("Content-Length", "10")
				_, _ = w.Write([]byte("short"))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			stdout, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), srv.URL),
				"--as", "test-actor", "projects", "meta", tc.action, "example-project", "fixture.flag")
			var transportErr *cli.DaemonTransportError
			require.ErrorAs(t, err, &transportErr)
			assert.Equal(t, "body", transportErr.Phase)
			assert.Equal(t, tc.action == "unset", transportErr.MutationOutcomeUnknown())
			assert.Empty(t, stdout)
		})
	}
}
