package commands

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/issuecmd"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/version"
)

func TestLocalProfileSearchIdentityTimeout(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_HTTP_TIMEOUT", "200ms")
	profileHome := t.TempDir()
	store, err := sqlitestore.Open(t.Context(), filepath.Join(profileHome, "kata.db"))
	require.NoError(t, err)
	uid := store.InstanceUID()
	require.NoError(t, store.Close())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"),
		fmt.Appendf(nil, "[[daemon]]\nname = \"example-local\"\nlocal = true\nhome = %q\ninstance_uid = %q\n", profileHome, uid), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q}`, version.Version)
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "example-local", Local: true, Home: profileHome, InstanceUID: uid})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(profileHome, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Address: strings.TrimPrefix(server.URL, "http://"), Network: "tcp"})
	require.NoError(t, err)
	t.Chdir(t.TempDir())

	for _, mode := range []string{"--agent", "--json"} {
		t.Run(mode, func(t *testing.T) {
			_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--daemon", "example-local",
				"--project", "example-project", "search", "fixture", mode)
			require.Error(t, err)
			assert.Equal(t, cli.ExitDaemonUnavail, cli.ExitCodeForErr(err, cli.RunEEntered))

			var message, hint string
			if mode == "--agent" {
				assert.Contains(t, stderr, "ERR search daemon_unavailable:")
				message, hint, _ = strings.Cut(stderr, "\nHint: ")
			} else {
				got := clitest.ParseErrorEnvelope(t, []byte(stderr))
				assert.Equal(t, "daemon_unavailable", got.Error.Kind)
				assert.Equal(t, "local_unreachable", got.Error.Code)
				assert.Equal(t, cli.ExitDaemonUnavail, got.Error.ExitCode)
				message, hint = got.Error.Message, got.Error.Hint
			}
			assert.Contains(t, message, "profile identity check timed out")
			command := "kata --daemon example-local daemon diagnose"
			if runtime.GOOS == "windows" {
				command = "kata --daemon 'example-local' daemon diagnose"
			}
			assert.Contains(t, hint, command)
		})
	}
}

func TestLocalProfileSearchKeepsSelectedCredential(t *testing.T) {
	clitest.ResetFlags(t)
	personalHome, workHome, root := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("KATA_HOME", personalHome)
	t.Setenv("KATA_AUTH_TOKEN", "personal-token")
	t.Setenv("KATA_SERVER", "")
	store, err := sqlitestore.Open(t.Context(), filepath.Join(workHome, "kata.db"))
	require.NoError(t, err)
	uid := store.InstanceUID()
	require.NoError(t, store.Close())
	require.NoError(t, os.WriteFile(filepath.Join(workHome, "config.toml"), []byte("[auth]\ntoken = \"work-token\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(personalHome, "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, workHome, uid)), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.local.toml"), []byte("version = 1\n[server]\ndaemon = \"work\"\n"), 0600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			_, _ = fmt.Fprint(w, `{"ok":true,"service":"kata","version":"test"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer work-token" {
			http.Error(w, "wrong profile credential", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/instance":
			_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
		case "/api/v1/projects/resolve":
			_, _ = fmt.Fprint(w, `{"project":{"id":1,"name":"spoke-project"}}`)
		case "/api/v1/projects/1/search":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Kata-Embeddings-Configured", "false")
			_, _ = fmt.Fprint(w, `{"query":"example","mode":"lexical","results":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: workHome, InstanceUID: uid})
	require.NoError(t, err)
	ns, err := daemonruntime.NewNamespaceForHome(workHome, profile.StorageID)
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Address: strings.TrimPrefix(server.URL, "http://"), Network: "tcp"})
	require.NoError(t, err)
	t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "1")
	cli.Flags.Workspace = root
	var out, stderr bytes.Buffer
	cmd := issuecmd.NewSearchCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"example"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	require.Contains(t, stderr.String(), "Search by meaning is off. Set KATA_HOME to "+workHome+", then turn it on in Settings (kata ui) or run kata daemon local-embeddings.", "both setup paths must target the searched profile with instructions that work on every platform")
	require.NotContains(t, stderr.String(), personalHome)
}

func TestLocalProfileDestructiveCommandsUseSelectedCredential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verb     string
		confirm  string
		response string
	}{
		{name: "delete", verb: "delete", confirm: "DELETE spoke-project#abc4", response: `{"issue":{"short_id":"abc4","title":"fixture"},"changed":true}`},
		{name: "purge", verb: "purge", confirm: "PURGE spoke-project#abc4", response: `{"purge_log":{"short_id":"abc4","issue_title":"fixture"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			personalHome, workHome, root := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("KATA_HOME", personalHome)
			t.Setenv("KATA_DB", filepath.Join(personalHome, "kata.db"))
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_SERVER", "")
			t.Setenv("KATA_AUTH_TOKEN", "personal-token")
			t.Setenv("KATA_SKIP_DAEMON_VERSION_CHECK", "1")

			store, err := sqlitestore.Open(t.Context(), filepath.Join(workHome, "kata.db"))
			require.NoError(t, err)
			uid := store.InstanceUID()
			require.NoError(t, store.Close())
			require.NoError(t, os.WriteFile(filepath.Join(workHome, "config.toml"), []byte("[auth]\ntoken = \"work-token\"\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(personalHome, "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, workHome, uid)), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.toml"), []byte("version = 1\n[project]\nname = \"spoke-project\"\n"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".kata.local.toml"), []byte("version = 1\n[server]\ndaemon = \"work\"\n"), 0600))

			var mutationAuthorization string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/ping" {
					_, _ = fmt.Fprintf(w, `{"ok":true,"service":"kata","version":%q,"pid":%d}`, version.Version, os.Getpid())
					return
				}
				if strings.HasSuffix(r.URL.Path, "/actions/"+tc.verb) {
					mutationAuthorization = r.Header.Get("Authorization")
				}
				if r.Header.Get("Authorization") != "Bearer work-token" {
					http.Error(w, "wrong profile credential", http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/v1/instance":
					_, _ = fmt.Fprintf(w, `{"instance_uid":%q}`, uid)
				case "/api/v1/projects/resolve":
					_, _ = fmt.Fprint(w, `{"project":{"id":1,"name":"spoke-project"}}`)
				case "/api/v1/projects/1/issues/abc4":
					_, _ = fmt.Fprint(w, `{"issue":{"short_id":"abc4"}}`)
				case "/api/v1/projects/1/issues/abc4/actions/" + tc.verb:
					_, _ = fmt.Fprint(w, tc.response)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			profile, err := config.ResolveLocalProfile(config.CatalogDaemonConfig{Name: "work", Local: true, Home: workHome, InstanceUID: uid})
			require.NoError(t, err)
			ns, err := daemonruntime.NewNamespaceForHome(workHome, profile.StorageID)
			require.NoError(t, err)
			require.NoError(t, ns.EnsureDirs())
			_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{PID: os.Getpid(), Address: strings.TrimPrefix(server.URL, "http://"), Network: "tcp"})
			require.NoError(t, err)

			cmd := clitest.NewRootCmd()
			cmd.SetArgs([]string{"--workspace", root, "--project", "spoke-project", tc.verb, "abc4", "--force", "--confirm", tc.confirm})
			err = cmd.Execute()

			require.NoError(t, err)
			assert.Equal(t, "Bearer work-token", mutationAuthorization, "destructive request must keep the selected profile credential")
			assert.NotEqual(t, "Bearer personal-token", mutationAuthorization)
		})
	}
}

func TestLocalProfileTargetErrorsAreStructured(t *testing.T) {
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{client.ErrProfileStorageUnavailable, "missing_profile_storage"},
		{client.ErrProfileIdentityMismatch, "wrong_database"},
		{client.ErrProfileSchemaMismatch, "version_mismatch"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := cli.DaemonTargetError(tc.cause)
			var target *cli.Error
			require.ErrorAs(t, err, &target)
			assert.Equal(t, tc.code, target.Code)
			assert.Equal(t, cli.ExitDaemonUnavail, target.ExitCode)
			assert.Contains(t, target.Message, "daemon diagnose")
		})
	}
}

func TestManagedExternallyTargetErrorIsStructured(t *testing.T) {
	cause := fmt.Errorf("%w; did not become ready: %w", client.ErrDaemonManagedExternally, context.DeadlineExceeded)
	err := cli.DaemonTargetError(cause)
	var target *cli.Error
	require.ErrorAs(t, err, &target)
	assert.Equal(t, cli.ExitDaemonUnavail, target.ExitCode)
	assert.Equal(t, cause.Error(), target.Message)
}
