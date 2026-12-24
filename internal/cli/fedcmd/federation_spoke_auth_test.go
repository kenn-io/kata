//go:build !windows

package fedcmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/testenv"
)

func TestFederationEnrollFailsWhenWorkspaceLocalDaemonIsStopped(t *testing.T) {
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	workspace := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version=1\n[project]\nname=\"spoke-project\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte("version=1\n[server]\ndaemon=\"chosen\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("autostart=false\n[[daemon]]\nname=\"chosen\"\nlocal=true\ntoken=\"chosen-token\"\n"), 0600))
	cmd := clitest.NewRootCmd()
	cmd.SetArgs([]string{"--workspace", workspace, "--project", "spoke-project", "federation", "enroll", "--spoke-instance", "01HZZZZZZZZZZZZZZZZZZZZZ01", "--hub-url", hub.URL, "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--actor", "operator"})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	require.ErrorContains(t, err, "kata daemon is not ready; it is managed externally")
	enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	assert.Empty(t, enrollments)
}

func TestFederationEnrollAnonymousSpokeIgnoresUnselectedCredentialFailure(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		for _, source := range []string{"environment", "workspace"} {
			t.Run(network+"/"+source, func(t *testing.T) {
				clitest.ResetFlags(t)
				hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
				const spokeUID = "01HZZZZZZZZZZZZZZZZZZZZZ01"
				var mu sync.Mutex
				var paths, authorizations []string
				spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					paths = append(paths, r.URL.Path)
					authorizations = append(authorizations, r.Header.Get("Authorization"))
					mu.Unlock()
					switch r.URL.Path {
					case "/api/v1/ping":
						_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
					case "/api/v1/instance":
						_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, spokeUID)
					case "/api/v1/projects":
						_, _ = fmt.Fprint(w, `{"projects":[{"name":"spoke-project","uid":"01HZZZZZZZZZZZZZZZZZZZZZ02"}]}`)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(spoke.Close)
				endpoint := spoke.URL
				if network == "unix" {
					socket, _ := realdaemon.UnixConsumerEndpoint(t, spoke.URL)
					endpoint = "unix://" + socket
				}
				workspace := t.TempDir()
				// A higher-priority URL must not inspect an unrelated active
				// catalog entry, even when its transport and credential differ.
				inactive := fmt.Sprintf("active_daemon = \"unselected\"\n[[daemon]]\nname = \"unselected\"\nurl = %q\ntoken_file = %q\n",
					"unix://"+filepath.Join(hub.Home, "unused.sock"), filepath.Join(hub.Home, "missing-unselected-token"))
				require.NoError(t, os.WriteFile(filepath.Join(hub.Home, "config.toml"), []byte(inactive), 0600))
				require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0600))
				t.Setenv("KATA_SERVER", "")
				if source == "environment" {
					t.Setenv("KATA_SERVER", endpoint)
				} else {
					require.NoError(t, os.WriteFile(filepath.Join(workspace, ".kata.local.toml"), []byte(fmt.Sprintf("version = 1\n[server]\nurl = %q\n", endpoint)), 0600))
				}
				t.Setenv("KATA_AUTH_TOKEN", "")
				t.Setenv("KATA_AUTH_TOKEN_FILE", filepath.Join(t.TempDir(), "missing-ambient-token"))
				t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
				cmd := clitest.NewRootCmd()
				var output strings.Builder
				cmd.SetOut(&output)
				cmd.SetErr(&output)
				cmd.SetArgs([]string{"--workspace", workspace, "--project", "spoke-project", "federation", "enroll", "--spoke-instance", spokeUID, "--hub-url", hub.URL, "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--actor", "operator"})

				require.NoError(t, cmd.Execute())
				assert.Contains(t, output.String(), "--adopt-existing")
				enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
				require.NoError(t, err)
				require.Len(t, enrollments, 1)
				assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)
				mu.Lock()
				defer mu.Unlock()
				assert.Contains(t, paths, "/api/v1/instance")
				assert.Contains(t, paths, "/api/v1/projects")
				for _, authorization := range authorizations {
					assert.Empty(t, authorization, "anonymous spoke probes must not inherit ambient or hub credentials")
				}
			})
		}
	}
}

func TestFederationEnrollSelectedSpokeCredentialFailureIsNotDiscarded(t *testing.T) {
	clitest.ResetFlags(t)
	hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
	spoke := testenv.New(t)
	selectedFile := filepath.Join(t.TempDir(), "missing-selected-token")
	t.Setenv("KATA_AUTH_TOKEN", "")
	t.Setenv("KATA_AUTH_TOKEN_FILE", "")
	t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
	require.NoError(t, os.WriteFile(filepath.Join(spoke.Home, "config.toml"), []byte(fmt.Sprintf("[[daemon]]\nname = \"spoke\"\nurl = %q\ntoken_file = %q\n", spoke.URL, selectedFile)), 0600))
	cmd := clitest.NewRootCmd()
	cmd.SetArgs([]string{"--daemon", "spoke", "--project", "spoke-project", "federation", "enroll", "--spoke-instance", spoke.DB.InstanceUID(), "--hub-url", hub.URL, "--hub-token-env", "EXAMPLE_HUB_TOKEN", "--actor", "operator"})

	err := cmd.Execute()
	require.ErrorIs(t, err, config.ErrCredentialSource)
	assert.Contains(t, err.Error(), "file is missing")
	assert.NotContains(t, err.Error(), selectedFile)
	enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
	require.NoError(t, err)
	assert.Empty(t, enrollments)
}

func TestFederationEnrollUnixCatalogSpokeKeepsIndependentHubAuth(t *testing.T) {
	for _, hubSource := range []string{"environment", "catalog"} {
		t.Run(hubSource, func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Workspace = t.TempDir()
			hub := testenv.New(t, testenv.WithAuthToken("hub-token"))
			spoke := testenv.New(t, testenv.WithAuthToken("spoke-token"))
			_, err := spoke.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			socket, _ := realdaemon.UnixConsumerEndpoint(t, spoke.URL)
			configBody := fmt.Sprintf("[[daemon]]\nname = \"spoke\"\nurl = %q\ntoken = \"spoke-token\"\n", "unix://"+socket)
			if hubSource == "catalog" {
				configBody += fmt.Sprintf("[[daemon]]\nname = \"hub\"\nurl = %q\ntoken = \"hub-token\"\n", hub.URL)
			}
			require.NoError(t, os.WriteFile(filepath.Join(spoke.Home, "config.toml"), []byte(configBody), 0600))
			t.Setenv("KATA_AUTH_TOKEN", "hub-token")
			args := []string{"--daemon", "spoke", "--project", "spoke-project", "federation", "enroll", "--spoke-instance", spoke.DB.InstanceUID(), "--hub-url", hub.URL, "--actor", "operator"}
			if hubSource == "environment" {
				t.Setenv("EXAMPLE_HUB_TOKEN", "hub-token")
				args = append(args, "--hub-token-env", "EXAMPLE_HUB_TOKEN")
			}
			cmd := clitest.NewRootCmd()
			var output strings.Builder
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs(args)

			require.NoError(t, cmd.Execute())
			assert.Contains(t, output.String(), "--adopt-existing")
			enrollments, err := hub.DB.ListFederationEnrollments(t.Context())
			require.NoError(t, err)
			require.Len(t, enrollments, 1)
			assert.True(t, enrollments[0].AllowAdoptionSnapshotAuthors)
		})
	}
}

func TestFederationWorkspaceHTTPSpokeDoesNotInheritActiveCatalogToken(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	authorization := make(chan []string, 1)
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			authorization <- r.Header.Values("Authorization")
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
	}))
	t.Cleanup(spoke.Close)
	cli.Flags.Workspace = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cli.Flags.Workspace, ".kata.toml"), []byte("version=1\n[project]\nname=\"spoke-project\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(cli.Flags.Workspace, ".kata.local.toml"), []byte(fmt.Sprintf("version=1\n[server]\nurl=%q\n", spoke.URL)), 0600))
	catalog := fmt.Sprintf("active_daemon=\"unselected\"\n[[daemon]]\nname=\"unselected\"\nurl=%q\ntoken=\"unselected-token\"\n", spoke.URL)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(catalog), 0600))
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	ctx, base, err := ensureSpokeDaemonContext(t.Context())
	require.NoError(t, err)
	hc, err := federationSpokeHTTPClient(ctx, base)
	require.NoError(t, err)
	t.Cleanup(hc.CloseIdleConnections)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/projects", nil)
	require.NoError(t, err)
	response, err := hc.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	select {
	case values := <-authorization:
		require.Empty(t, values, "workspace URL selection is anonymous even if the active catalog URL matches")
	default:
		t.Fatal("selected HTTP spoke did not receive the request")
	}
}

func TestFederationWorkspaceLocalSpokeUsesSelectedCredential(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	cli.Flags.Workspace = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cli.Flags.Workspace, ".kata.toml"), []byte("version=1\n[project]\nname=\"spoke-project\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(cli.Flags.Workspace, ".kata.local.toml"), []byte("version=1\n[server]\ndaemon=\"chosen\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("active_daemon=\"other\"\n[[daemon]]\nname=\"other\"\nlocal=true\ntoken=\"other-token\"\n[[daemon]]\nname=\"chosen\"\nlocal=true\ntoken=\"chosen-token\"\n"), 0600))
	var authorization string
	spoke := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(spoke.Close)
	selection, err := clientpkg.InspectSelection(t.Context(), cli.Flags.Workspace, "")
	require.NoError(t, err)
	resolved := selection.Resolved
	resolved.BaseURL = spoke.URL
	auth, err := federationSpokeTargetAuth(t.Context(), resolved)
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), cli.ResolvedDaemonContextKey{}, resolved.WithTargetAuth(auth))
	hc, err := federationSpokeHTTPClient(ctx, spoke.URL)
	require.NoError(t, err)
	t.Cleanup(hc.CloseIdleConnections)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spoke.URL+"/api/v1/projects", nil)
	require.NoError(t, err)
	resp, err := hc.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "Bearer chosen-token", authorization)
}

func TestFederationNamedSpokeTokenStaysWithResolvedEndpoint(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	authorizations := make(chan []string, 1)
	selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			authorizations <- r.Header.Values("Authorization")
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
	}))
	t.Cleanup(selected.Close)
	t.Setenv("KATA_AUTH_TOKEN", "hub-token")
	writeCatalog := func(url, token string) {
		body := fmt.Sprintf("[[daemon]]\nname = \"spoke\"\nurl = %q\ntoken = %q\n", url, token)
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600))
	}
	writeCatalog(selected.URL, "spoke-token")
	cli.Flags.Daemon = "spoke"
	resolved, err := cli.EnsureDaemonResolved(t.Context())
	require.NoError(t, err)
	// The entry moves to another daemon between resolution and the
	// credential read. Its new token belongs to that daemon only.
	writeCatalog("http://127.0.0.1:1", "moved-token")

	auth, err := federationSpokeTargetAuth(t.Context(), resolved)
	require.NoError(t, err)
	resolved = resolved.WithTargetAuth(auth)
	ctx := context.WithValue(t.Context(), cli.ResolvedDaemonContextKey{}, resolved)
	hc, err := federationSpokeHTTPClient(ctx, resolved.BaseURL)
	require.NoError(t, err)
	t.Cleanup(hc.CloseIdleConnections)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resolved.BaseURL+"/api/v1/projects", nil)
	require.NoError(t, err)
	response, err := hc.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	select {
	case values := <-authorizations:
		require.NotContains(t, values, "Bearer moved-token")
	default:
		t.Fatal("resolved spoke did not receive the request")
	}
}

func TestFederationNamedLocalSpokeTokenRequiresUnchangedHome(t *testing.T) {
	for _, tc := range []struct {
		name, entry, token string
	}{
		{"current home", "", "spoke-token"},
		{"moved to another home", fmt.Sprintf("home = %q\ninstance_uid = \"01HZZZZZZZZZZZZZZZZZZZZZ09\"\n", filepath.Join(t.TempDir(), "other-home")), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			home := clitest.SetupKataEnv(t)
			t.Setenv("KATA_AUTH_TOKEN", "hub-token")
			// Resolution chose the current home's daemon for this local entry.
			resolved := clientpkg.ResolvedDaemon{Source: clientpkg.DaemonSourceNamedCatalog, Name: "spoke"}
			body := "[[daemon]]\nname = \"spoke\"\nlocal = true\ntoken = \"spoke-token\"\n" + tc.entry
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0600))

			auth, err := federationSpokeTargetAuth(t.Context(), resolved)
			require.NoError(t, err)
			assert.Equal(t, tc.token, auth.Token)
		})
	}
}
