package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/web"
)

func TestUICommandAssetRequirement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		assetErr   error
		wantAssets bool
	}{
		{"source", errors.New("stub"), false},
		{"release", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUICommandLaunch(t, client.PreparedWebUI{BaseURL: "https://daemon.example", ConfiguredRemote: true})
			validateWebUIAssetsForCommand = func() error { return tc.assetErr }
			prepareWebUIForCommand = func(_ context.Context, opts client.PrepareWebUIOptions) (client.PreparedWebUI, error) {
				assert.Equal(t, tc.wantAssets, opts.RequireWebAssets)
				return client.PreparedWebUI{}, errors.New("stop after selection")
			}
			_, err := realdaemon.RunCmdOutput(t, nil, "ui")
			require.ErrorContains(t, err, "stop after selection")
		})
	}
}

func TestUICommandRejectsCompilationStub(t *testing.T) {
	stubUICommandLaunch(t, client.PreparedWebUI{})
	validateWebUIAssetsForCommand = func() error { return errors.New("stub") }
	_, err := realdaemon.RunCmdOutput(t, nil, "ui")
	require.ErrorContains(t, err, "release binary")
}

func TestUICommandNoArgOpensInbox(t *testing.T) {
	stubUICommandLaunch(t, client.PreparedWebUI{
		BaseURL:          "https://daemon.example",
		ConfiguredRemote: true,
	})

	_, err := realdaemon.RunCmdOutput(t, nil, "ui")
	require.NoError(t, err)
	assert.Equal(t, "/kata", openedUIReturnPath)
	assert.Contains(t, openedUIURL, "https://daemon.example/kata#")
}

func TestUICommandBrowserFailurePrintsReachableURL(t *testing.T) {
	handler, err := web.NewEmbeddedHandler()
	require.NoError(t, err)
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.WebHandler = handler
	})
	for name, openerErr := range map[string]error{
		"missing": &exec.Error{Name: "xdg-open", Err: exec.ErrNotFound},
		"failed":  errors.New("exit status 3"),
	} {
		t.Run(name, func(t *testing.T) {
			stubUICommandLaunch(t, client.PreparedWebUI{
				BaseURL: env.URL, Client: env.HTTP,
				Runtime: client.DiscoveredWebRuntime{Origin: env.URL, OriginStable: true, Capabilities: []string{"loopback", "sse"}},
			})
			openWebBrowserForCommand = func(context.Context, client.WebUILaunch) error { return openerErr }
			stdout, stderr, err := realdaemon.RunCmdCapture(t, nil, "ui")
			require.NoError(t, err)
			assert.Equal(t, "Could not open a browser: "+openerErr.Error()+". Open the URL above.\n", stderr)
			printedURL := strings.TrimSpace(strings.TrimPrefix(stdout, "Opening "))
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, printedURL, nil)
			require.NoError(t, err)
			request.Header.Set("Accept", "text/html")
			response, err := env.HTTP.Do(request)
			require.NoError(t, err)
			defer func() { _ = response.Body.Close() }()
			assert.Equal(t, http.StatusOK, response.StatusCode)
		})
	}
}

func TestUICommandOutputModesBeforeBrowser(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"json", []string{"--json"}, "{\"kata_api_version\":1,\"url\":\"https://daemon.example/kata#login=1&return_path=%2Fkata\"}\n"},
		{"agent", []string{"--agent"}, "OK ui url=https://daemon.example/kata#login=1&return_path=%2Fkata\n"},
		{"human", nil, "Opening https://daemon.example/kata#login=1&return_path=%2Fkata\n"},
		{"quiet", []string{"-q"}, "Opening https://daemon.example/kata#login=1&return_path=%2Fkata\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubUICommandLaunch(t, client.PreparedWebUI{BaseURL: "https://daemon.example", ConfiguredRemote: true})
			clitest.ResetFlags(t)
			cmd := clitest.NewRootCmd()
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{"ui"}, tc.args...))
			cmd.SetContext(t.Context())
			openWebBrowserForCommand = func(_ context.Context, launch client.WebUILaunch) error {
				assert.Equal(t, "https://daemon.example/kata#login=1&return_path=%2Fkata", launch.PublicURL)
				assert.Equal(t, tc.want, stdout.String())
				return nil
			}
			require.NoError(t, cmd.Execute())
		})
	}
}

func TestUICommandPropagatesCancellation(t *testing.T) {
	stubUICommandLaunch(t, client.PreparedWebUI{BaseURL: "https://daemon.example", ConfiguredRemote: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	openWebBrowserForCommand = func(context.Context, client.WebUILaunch) error {
		cancel()
		return errors.New("signal: killed")
	}
	_, _, err := clitest.ExecuteRootCapture(t, ctx, "ui")
	require.ErrorIs(t, err, context.Canceled)
}

func TestUICommandOutputFailurePreventsBrowser(t *testing.T) {
	stubUICommandLaunch(t, client.PreparedWebUI{BaseURL: "https://daemon.example", ConfiguredRemote: true})
	openWebBrowserForCommand = func(context.Context, client.WebUILaunch) error {
		t.Fatal("browser launched after output failure")
		return nil
	}
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetOut(clitest.ExtraFailWriter{})
	cmd.SetArgs([]string{"ui"})
	cmd.SetContext(t.Context())
	require.ErrorIs(t, cmd.Execute(), io.ErrClosedPipe)
}

func TestUICommandResolvesRefsToCanonicalUIDRoutes(t *testing.T) {
	env := testenv.New(t)
	workspace, _ := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	created := realdaemon.CreateIssueViaHTTPFull(t, env, workspace, "Open in browser")

	stubUICommandLaunch(t, client.PreparedWebUI{
		BaseURL:          env.URL,
		ConfiguredRemote: true,
		Client:           env.HTTP,
	})

	for name, args := range map[string][]string{
		"bare":      {"--workspace", workspace, "ui", created.ShortID},
		"qualified": {"ui", "example-project#" + created.ShortID},
		"full":      {"--workspace", workspace, "ui", created.UID},
	} {
		t.Run(name, func(t *testing.T) {
			openedUIReturnPath = ""
			out, err := realdaemon.RunCmdOutput(t, nil, args...)
			require.NoError(t, err)
			assert.Equal(t, "/kata?scope="+created.ProjectUID+"&issue="+created.UID, openedUIReturnPath)
			assert.Equal(t, "Opening "+openedUIURL+"\n", out)
		})
	}
}

func TestUICommandRefusesUnresolvedOrAmbiguousBeforeOpen(t *testing.T) {
	env := testenv.New(t)
	stubUICommandLaunch(t, client.PreparedWebUI{
		BaseURL:          env.URL,
		ConfiguredRemote: true,
		Client:           env.HTTP,
	})

	_, err := realdaemon.RunCmdOutput(t, nil, "--workspace", t.TempDir(), "ui", "abc4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no project bound")
	assert.Empty(t, openedUIURL)

	_, err = realdaemon.RunCmdOutput(t, nil, "ui", "example-project#missing")
	require.Error(t, err)
	assert.Empty(t, openedUIURL)
}

func TestUICommandResolvesBeforeOpening(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/resolve":
			calls = append(calls, "resolve")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"project": map[string]any{"id": 7, "name": "example-project"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ui/issue-reference" &&
			r.URL.Query().Get("project_id") == "7" && r.URL.Query().Get("ref") == "abc4":
			calls = append(calls, "issue")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issue": map[string]any{
					"uid": "01HZNQ7VFPK1XGD8R5MABCD4EX", "project_uid": "01HZNQ7VFPK1XGD8R5MABCD4EY",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	stubUICommandLaunch(t, client.PreparedWebUI{
		BaseURL:          server.URL,
		ConfiguredRemote: true,
		Client:           server.Client(),
		Runtime: client.DiscoveredWebRuntime{
			Origin: server.URL, OriginStable: true,
			Capabilities: []string{"loopback", "sse"},
		},
	})
	_, err := realdaemon.RunCmdOutput(t, nil, "--project", "example-project", "ui", "abc4")
	require.NoError(t, err)
	assert.Equal(t, []string{"resolve", "issue"}, calls)
	assert.Equal(t,
		"/kata?scope=01HZNQ7VFPK1XGD8R5MABCD4EY&issue=01HZNQ7VFPK1XGD8R5MABCD4EX",
		openedUIReturnPath)
}

func TestUICommandScopedRemoteAfterRename(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	workspace, id := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	project, err := env.DB.RenameProject(t.Context(), id, "current-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: id, Title: "Scoped issue", Author: "alice"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "worker-token", Actor: "worker", AdminActor: db.BootstrapActor,
		Scope:     &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: issue.UID},
		ExpiresAt: new(time.Now().UTC().Add(time.Hour)),
	})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", "worker-token")
	stubUICommandLaunch(t, client.PreparedWebUI{BaseURL: env.URL, ConfiguredRemote: true})
	_, err = realdaemon.RunCmdOutput(t, nil, "--workspace", workspace, "ui", issue.ShortID)
	require.NoError(t, err)
	assert.Equal(t, "/kata?scope="+project.UID+"&issue="+issue.UID, openedUIReturnPath)

	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "example-remote", r.Header.Get("X-Kata-Web-Daemon"))
		r.Header.Set("Authorization", "Bearer worker-token")
		http.StripPrefix("/api/v1/ui/proxy", proxy).ServeHTTP(w, r)
	}))
	t.Cleanup(gateway.Close)
	fresh := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(fresh, project.Name))
	for label, dir := range map[string]string{"renamed": workspace, "unregistered": fresh} {
		t.Run(label, func(t *testing.T) {
			stubUICommandLaunch(t, client.PreparedWebUI{
				BaseURL: gateway.URL, Client: gateway.Client(), DaemonName: "example-remote",
				Runtime: client.DiscoveredWebRuntime{Origin: gateway.URL, OriginStable: true, Capabilities: []string{"loopback", "sse"}},
			})
			_, err := realdaemon.RunCmdOutput(t, nil, "--workspace", dir, "ui", issue.ShortID)
			require.NoError(t, err)
			assert.Equal(t, "/kata?scope="+project.UID+"&issue="+issue.UID, openedUIReturnPath)
		})
	}
	_, err = env.DB.AliasByIdentity(t.Context(), "local://"+fresh)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestResolveUIProjectRetriesNameForOlderScopedDaemon(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "example-project"))
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if calls == 1 {
			assert.Contains(t, body, "alias")
			assert.NotContains(t, body, "name")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":"scoped_operation_forbidden","message":"name required"}}`)
			return
		}
		assert.Equal(t, map[string]any{"name": "example-project"}, body)
		_, _ = io.WriteString(w, `{"project":{"id":7,"name":"example-project"}}`)
	}))
	t.Cleanup(server.Close)
	gateway := testenv.New(t, func(cfg *httpd.Config) {
		cfg.WebDaemons = []config.CatalogDaemonConfig{{
			Name: "example-remote", URL: server.URL, Token: "worker-token", AllowInsecure: true,
		}}
	})
	a := cli.DaemonAPI{Ctx: t.Context(), BaseURL: gateway.URL + "/api/v1/ui/proxy", Client: gateway.HTTP}
	id, err := resolveUIProject(a, dir, "example-project", true, false, map[string]string{"X-Kata-Web-Daemon": "example-remote"})
	require.NoError(t, err)
	assert.Equal(t, int64(7), id)
	assert.Equal(t, 2, calls)
}

func TestResolveUIProjectPreservesAliasFailure(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(dir, "old-name"))
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"alias lookup unavailable"}}`)
	}))
	t.Cleanup(server.Close)
	a := cli.DaemonAPI{Ctx: t.Context(), BaseURL: server.URL, Client: server.Client()}
	_, err := resolveUIProject(a, dir, "old-name", true, false, nil)
	require.ErrorContains(t, err, "alias lookup unavailable")
	assert.Equal(t, 1, calls)
}

func TestUICommandResolvesRefsThroughLocalDaemonGateway(t *testing.T) {
	env := testenv.New(t)
	workspace, id := realdaemon.InitLocalBoundWorkspace(t, env, "example-project")
	_, err := env.DB.RenameProject(t.Context(), id, "current-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	fresh := t.TempDir()
	require.NoError(t, config.WriteProjectConfig(fresh, "example-project"))
	checkout := t.TempDir()
	clitest.RunGit(t, checkout, "init")
	clitest.RunGit(t, checkout, "remote", "add", "origin", "https://git.example/team/repo.git")
	require.NoError(t, config.WriteProjectConfig(checkout, "example-project"))
	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	for _, tc := range []struct {
		dir       string
		projectID int64
		lookups   int
	}{{workspace, id, 1}, {fresh, other.ID, 2}, {checkout, other.ID, 2}} {
		t.Run(clitest.Itoa(tc.projectID), func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "example-remote", r.Header.Get("X-Kata-Web-Daemon"))
				switch r.URL.Path {
				case "/api/v1/ui/proxy/api/v1/projects/resolve":
					calls++
					r.URL.Path = "/api/v1/projects/resolve"
					proxy.ServeHTTP(w, r)
				case "/api/v1/ui/proxy/api/v1/ui/issue-reference":
					assert.Equal(t, strconv.FormatInt(tc.projectID, 10), r.URL.Query().Get("project_id"))
					assert.Equal(t, "abc4", r.URL.Query().Get("ref"))
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"issue":{"uid":"01HZNQ7VFPK1XGD8R5MABCD4EX","project_uid":"01HZNQ7VFPK1XGD8R5MABCD4EY"}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			stubUICommandLaunch(t, client.PreparedWebUI{
				BaseURL: server.URL, Client: server.Client(), DaemonName: "example-remote",
				Runtime: client.DiscoveredWebRuntime{Origin: server.URL, OriginStable: true, Capabilities: []string{"loopback", "sse"}},
			})
			_, err := realdaemon.RunCmdOutput(t, nil, "--workspace", tc.dir, "ui", "abc4")
			require.NoError(t, err)
			assert.Equal(t, tc.lookups, calls)
		})
	}
	_, err = env.DB.AliasByIdentity(t.Context(), "local://"+fresh)
	require.ErrorIs(t, err, db.ErrNotFound)
}

var (
	openedUIURL        string
	openedUIReturnPath string
)

func stubUICommandLaunch(t *testing.T, prepared client.PreparedWebUI) {
	t.Helper()
	if prepared.ConfiguredRemote && prepared.AnonymousClient == nil {
		prepared.AnonymousClient = &http.Client{Transport: clitest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
			header := make(http.Header)
			header.Set("X-Kata-Web-Origin", prepared.BaseURL)
			header.Set("X-Kata-Web-Authentication", "login")
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Body:       http.NoBody,
				Header:     header,
			}, nil
		})}
	}
	oldPrepare := prepareWebUIForCommand
	oldOpen := openWebUIForCommand
	oldBrowser := openWebBrowserForCommand
	oldValidate := validateWebUIAssetsForCommand
	validateWebUIAssetsForCommand = func() error { return nil }
	prepareWebUIForCommand = func(context.Context, client.PrepareWebUIOptions) (client.PreparedWebUI, error) {
		return prepared, nil
	}
	openWebUIForCommand = func(ctx context.Context, target client.PreparedWebUI, returnPath string, opener client.WebUIOpener) error {
		openedUIReturnPath = returnPath
		return client.OpenWebUI(ctx, target, returnPath, opener)
	}
	openWebBrowserForCommand = func(_ context.Context, target client.WebUILaunch) error {
		openedUIURL = target.PublicURL
		return nil
	}
	openedUIURL = ""
	openedUIReturnPath = ""
	t.Cleanup(func() {
		prepareWebUIForCommand = oldPrepare
		openWebUIForCommand = oldOpen
		openWebBrowserForCommand = oldBrowser
		validateWebUIAssetsForCommand = oldValidate
		openedUIURL = ""
		openedUIReturnPath = ""
	})
}
