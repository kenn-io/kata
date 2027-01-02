package transfercmd

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
)

func TestExportRejectsConfiguredRemoteBeforeReadingLocalStorage(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	project, err := d.CreateProject(t.Context(), "local-project")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "must not be exported", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ping" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(remote.Close)
	t.Setenv("KATA_SERVER", remote.URL)
	output := filepath.Join(home, "remote-export.jsonl")

	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "host-local")
	assert.Contains(t, ce.Message, "remote daemon")
	_, statErr := os.Stat(output)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestExportRejectsExplicitDaemonSelection(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	project, err := d.CreateProject(t.Context(), "local-project")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "current-home issue", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	profileHome := t.TempDir()
	profileDB := realdaemon.OpenKataTestDB(t, filepath.Join(profileHome, "kata.db"))
	profileUID := profileDB.InstanceUID()
	require.NoError(t, profileDB.Close())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`[[daemon]]
name = "work"
local = true
home = %q
instance_uid = %q
`, profileHome, profileUID)), 0600))
	t.Setenv("KATA_SERVER", "")
	t.Chdir(t.TempDir())

	output := filepath.Join(home, "selected-export.jsonl")

	_, err = realdaemon.RunCmdOutput(t, nil, "--daemon", "work", "export", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "host-local")
	assert.Contains(t, ce.Message, "--daemon")
	_, statErr := os.Stat(output)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestExportRejectsSourceDatabase(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Chdir(home)
	path := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, path)
	_, err := d.CreateProject(t.Context(), "example")
	require.NoError(t, err)
	require.NoError(t, d.Close())
	before, err := os.ReadFile(path) //nolint:gosec // G304: database fixture in the isolated test home.
	require.NoError(t, err)

	for _, output := range []string{"kata.db", "kata.db-wal", "kata.db-shm", "missing/../kata.db"} {
		t.Run(output, func(t *testing.T) {
			_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Contains(t, ce.Message, "source database")
		})
	}
	t.Run("symlinked database", func(t *testing.T) {
		alias := filepath.Join(home, "alias.db")
		if err := os.Symlink(path, alias); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Setenv("KATA_DSN", alias)
		_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", path+"-wal")
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, ce.Message, "source database")
	})
	after, err := os.ReadFile(path) //nolint:gosec // G304: database fixture in the isolated test home.
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestExportDoesNotCreateDirectoryAtOutput(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	require.NoError(t, realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db")).Close())
	t.Chdir(home)

	for _, output := range []string{"backups/", "nested/backups/"} {
		_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
		require.ErrorContains(t, err, "create export output:")
	}
	assert.NoDirExists(t, "backups")
	assert.NoDirExists(t, "nested")
}

func TestExportCreatesParentForBackslashFilename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows treats backslash as a path separator")
	}
	home := clitest.SetupKataEnv(t)
	require.NoError(t, realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db")).Close())

	output := filepath.Join(home, "backups", "\\")
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	require.NoError(t, err)
	assert.FileExists(t, output)
}

func TestExportWritesJSONLToOutput(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	p, err := d.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "exported issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	outPath := filepath.Join(home, "backups", "daily", "export.jsonl")
	out, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", outPath)
	require.NoError(t, err)

	bs, err := os.ReadFile(outPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(bs), `"kind":"meta"`)
	assert.Contains(t, string(bs), "exported issue")
	assert.Contains(t, out, outPath)
}

func TestExportReadsDatabaseWithoutWritePermission(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	p, err := d.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "read-only export",
		Author:    "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	require.NoError(t, os.Chmod(dbPath, 0o400))
	t.Cleanup(func() { _ = os.Chmod(dbPath, 0o600) })

	outPath := filepath.Join(home, "readonly.jsonl")
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", outPath)
	require.NoError(t, err)

	bs, err := os.ReadFile(outPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(bs), "read-only export")
}

func TestExportDoesNotReplaceExistingOutputOnFailure(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	ctx := t.Context()
	d := realdaemon.OpenKataTestDB(t, dbPath)
	p, err := d.CreateProject(ctx, "kata")
	require.NoError(t, err)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "invalid metadata",
		Author:    "tester",
	})
	require.NoError(t, err)
	conn, err := d.Conn(ctx)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `PRAGMA ignore_check_constraints = ON`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `UPDATE issues SET metadata = '{' WHERE id = ?`, issue.ID)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `PRAGMA ignore_check_constraints = OFF`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	require.NoError(t, d.Close())

	outPath := filepath.Join(home, "export.jsonl")
	require.NoError(t, os.WriteFile(outPath, []byte("previous backup\n"), 0o600))
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--project-id", fmt.Sprint(p.ID), "--output", outPath)
	require.Error(t, err)
	assert.Equal(t, cli.KindInternal, cli.ErrorFor(err, true).Kind)

	bs, readErr := os.ReadFile(outPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, readErr)
	assert.Equal(t, "previous backup\n", string(bs))
}

func TestExportReplacesExistingOutput(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	d := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	p, err := d.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: p.ID, Title: "replacement export", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	outPath := filepath.Join(home, "export.jsonl")
	require.NoError(t, os.WriteFile(outPath, []byte("previous backup\n"), 0o600))
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", outPath)
	require.NoError(t, err)

	bs, err := os.ReadFile(outPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(bs), "replacement export")
	assert.NotContains(t, string(bs), "previous backup")
}

func TestExportImportFollowSymlinkBeforeDotDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. before following symlinks")
	}
	home := clitest.SetupKataEnv(t)
	require.NoError(t, realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db")).Close())

	child := filepath.Join(home, "real", "child")
	require.NoError(t, os.MkdirAll(child, 0o700))
	link := filepath.Join(home, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	output := link + "/../exports/k.jsonl"
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(home, "real", "exports", "k.jsonl"))
	assert.NoDirExists(t, filepath.Join(home, "exports"))

	target := link + "/../restores/k.db"
	_, err = realdaemon.RunCmdOutput(t, nil, "import", "--input", output, "--target", target)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(home, "real", "restores", "k.db"))
	assert.NoDirExists(t, filepath.Join(home, "restores"))
}

func TestExportRefusesSymlinkedOutput(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	d := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	_, err := d.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	require.NoError(t, d.Close())

	linkTarget := filepath.Join(home, "elsewhere.jsonl")
	require.NoError(t, os.WriteFile(linkTarget, []byte("untouched\n"), 0o600))
	outPath := filepath.Join(home, "export.jsonl")
	if err := os.Symlink(linkTarget, outPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", outPath)
	require.Error(t, err)

	info, err := os.Lstat(outPath)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "export must leave the symlink in place")
	bs, err := os.ReadFile(linkTarget) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Equal(t, "untouched\n", string(bs))
}

func TestExportAgentOutput(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	p, err := d.CreateProject(t.Context(), "kata")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "agent export",
		Author:    "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	outPath := filepath.Join(home, "agent.jsonl")
	out, err := realdaemon.RunCmdOutput(t, nil, "export", "--agent", "--output", outPath)
	require.NoError(t, err)

	// AgentValue is identity for separator-free Unix paths but quotes Windows
	// paths (backslashes), so assert against the formatted value, not raw.
	assert.Equal(t, "OK export output="+cli.AgentValue(outPath)+"\n", out)
}

func TestExportAttachmentWarning(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	ctx := t.Context()
	d := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	for _, name := range []string{"files", "empty"} {
		project, err := d.CreateProject(ctx, name)
		require.NoError(t, err)
		params := db.CreateIssueParams{ProjectID: project.ID, Title: "report", Author: "tester"}
		if name == "files" {
			params.Metadata = map[string]jsontext.Value{
				"attachment.a":       jsontext.Value(`{"name":"a.txt","size":1,"media_type":"text/plain","docbank_version":"00000000-0000-4000-8000-000000000001"}`),
				"attachment.b":       jsontext.Value(`{"name":"b.txt","size":2,"media_type":"text/plain","docbank_version":"00000000-0000-4000-8000-000000000002"}`),
				"attachment.invalid": jsontext.Value(`{}`),
			}
		}
		_, _, err = d.CreateIssue(ctx, params)
		require.NoError(t, err)
	}
	require.NoError(t, d.Close())

	path := filepath.Join(home, "backup.jsonl")
	const warning = "warning: 2 attached files are in Docbank and aren't in this export\n"
	for _, tc := range []struct {
		args           []string
		stdout, stderr string
	}{
		{[]string{"--project", "files"}, "exported " + path + "\n", warning},
		{[]string{"--project", "empty"}, "exported " + path + "\n", ""},
		{[]string{"--quiet"}, "", ""},
		{[]string{"--json"}, "", warning},
		{[]string{"--agent"}, "OK export output=" + cli.AgentValue(path) + "\n", warning},
	} {
		out, stderr, err := realdaemon.RunCmdCapture(t, nil, append([]string{"export", "--output", path}, tc.args...)...)
		require.NoError(t, err)
		assert.Equal(t, tc.stdout, out, tc.args)
		assert.Equal(t, tc.stderr, stderr, tc.args)
	}
}

func TestExportScopesByProjectName(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	ctx := t.Context()
	d := realdaemon.OpenKataTestDB(t, dbPath)
	alpha, err := d.CreateProject(ctx, "alpha")
	require.NoError(t, err)
	beta, err := d.CreateProject(ctx, "beta")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: alpha.ID, Title: "alpha-only", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: beta.ID, Title: "beta-only", Author: "tester"})
	require.NoError(t, err)
	require.NoError(t, d.Close())

	outPath := filepath.Join(home, "alpha.jsonl")
	_, err = realdaemon.RunCmdOutput(t, nil, "--project", "alpha", "export", "--output", outPath)
	require.NoError(t, err)
	bs, err := os.ReadFile(outPath) //nolint:gosec // test fixture under TempDir
	require.NoError(t, err)
	assert.Contains(t, string(bs), "alpha-only")
	assert.NotContains(t, string(bs), "beta-only")
}

func TestExportProjectNotFound(t *testing.T) {
	for _, tc := range []struct{ name, flag, value, version string }{
		{"name", "--project", "nope", ""},
		{"id", "--project-id", "9999", ""},
		{"zero id", "--project-id", "0", ""},
		{"negative id", "--project-id", "-1", ""},
		{"legacy before UID lookup", "--project-id", "9999", "28"},
		{"legacy with UID lookup", "--project-id", "9999", "33"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := clitest.SetupKataEnv(t)
			d := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
			_, err := d.CreateProject(t.Context(), "alpha")
			require.NoError(t, err)
			if tc.version != "" {
				_, err = d.ExecContext(t.Context(), `UPDATE meta SET value = ? WHERE key = 'schema_version'`, tc.version)
				require.NoError(t, err)
			}
			require.NoError(t, d.Close())

			output := filepath.Join(home, "x.jsonl")
			_, err = realdaemon.RunCmdOutput(t, nil, "export", tc.flag, tc.value, "--output", output, "--json")
			ce := clitest.RequireCLIError(t, err, cli.ExitNotFound)
			assert.Equal(t, cli.KindNotFound, ce.Kind)
			assert.Contains(t, ce.Message, tc.value)
			assert.NoFileExists(t, output)

			require.NoError(t, os.WriteFile(output, []byte("previous backup"), 0o600))
			_, err = realdaemon.RunCmdOutput(t, nil, "export", tc.flag, tc.value, "--output", output)
			ce = clitest.RequireCLIError(t, err, cli.ExitNotFound)
			assert.Equal(t, cli.KindNotFound, ce.Kind)
			data, err := os.ReadFile(output) //nolint:gosec // test fixture under TempDir
			require.NoError(t, err)
			assert.Equal(t, "previous backup", string(data))
		})
	}
}

func TestExportRefusesEmptyProject(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	d := realdaemon.OpenKataTestDB(t, filepath.Join(home, "kata.db"))
	require.NoError(t, d.Close())

	output := filepath.Join(home, "x.jsonl")
	for _, project := range []string{"", " "} {
		_, err := realdaemon.RunCmdOutput(t, nil, "export", "--project", project, "--output", output)
		ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
		assert.Contains(t, ce.Message, "--project must not be empty")
		assert.NoFileExists(t, output)
	}
}

func TestExportProjectFlagConflict(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	alpha, err := d.CreateProject(t.Context(), "alpha")
	require.NoError(t, err)
	beta, err := d.CreateProject(t.Context(), "beta")
	require.NoError(t, err)
	require.NoError(t, d.Close())

	_, err = realdaemon.RunCmdOutput(t, nil,
		"--project", "alpha", "export",
		"--project-id", fmt.Sprintf("%d", beta.ID),
		"--output", filepath.Join(home, "x.jsonl"))
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "conflicts with --project-id")
	_ = alpha
}

func TestExportRefusesRunningDaemonUnlessAllowed(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	dbPath := filepath.Join(home, "kata.db")
	d := realdaemon.OpenKataTestDB(t, dbPath)
	require.NoError(t, d.Close())
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	require.NoError(t, clitest.WriteRuntimeFor(home, addr))

	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", filepath.Join(home, "export.jsonl"))
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "daemon is running")
}

func TestExportRejectsWorkspaceProfileWithExplicitDSN(t *testing.T) {
	home, _, _, _ := realdaemon.StoppedProfileCLI(t)
	t.Setenv("KATA_DSN", filepath.Join(home, "kata.db"))
	output := filepath.Join(home, "workspace.jsonl")
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "workspace")
	assert.NoFileExists(t, output)
}

func TestExportRejectsActiveRemoteWithExplicitDSN(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DSN", filepath.Join(home, "kata.db"))
	remote := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(remote.Close)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`active_daemon = "work"
[[daemon]]
name = "work"
url = %q
`, remote.URL)), 0600))
	output := filepath.Join(home, "remote.jsonl")
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--allow-running-daemon", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "remote daemon")
	assert.NoFileExists(t, output)
}

func TestExportActiveProfileInAnotherHome(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DB", "")
	t.Setenv("KATA_DSN", "")
	t.Chdir(t.TempDir())
	profileHome := t.TempDir()
	path := filepath.Join(profileHome, "kata.db")
	d := realdaemon.OpenKataTestDB(t, path)
	uid := d.InstanceUID()
	require.NoError(t, d.Close())
	clitest.WriteActiveExportProfile(t, home, profileHome, uid)

	output := filepath.Join(home, "export.jsonl")
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "KATA_HOME")
	assert.NoFileExists(t, filepath.Join(home, "kata.db"))
	assert.NoFileExists(t, output)

	t.Setenv("KATA_DSN", path)
	runtimeDir := filepath.Join(profileHome, "runtime")
	require.NoDirExists(t, runtimeDir)
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", filepath.Join(home, "offline.jsonl"))
	require.NoError(t, err)
	assert.NoDirExists(t, runtimeDir)

	t.Setenv("KATA_HOME", profileHome)
	addr, cleanup := realdaemon.PipeServer(t)
	t.Cleanup(cleanup)
	require.NoError(t, clitest.WriteRuntimeFor(profileHome, addr))
	t.Setenv("KATA_HOME", home)
	// The running daemon still serves the original database until it restarts.
	require.NoError(t, os.WriteFile(filepath.Join(profileHome, "config.toml"),
		[]byte(fmt.Sprintf("[storage]\ndsn = %q\n", filepath.Join(profileHome, "next.db"))), 0o600))
	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--output", output)
	ce = clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "--allow-running-daemon")
	assert.NoFileExists(t, output)

	_, err = realdaemon.RunCmdOutput(t, nil, "export", "--allow-running-daemon", "--output", output)
	require.NoError(t, err)
	assert.FileExists(t, output)
}

func TestExportActiveProfileIgnoresMissingDaemonCredential(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_SERVER", "")
	t.Setenv("EXAMPLE_DAEMON_TOKEN", "")
	path := filepath.Join(home, "requested.db")
	t.Setenv("KATA_DSN", path)
	d := realdaemon.OpenKataTestDB(t, path)
	require.NoError(t, d.Close())
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf(`active_daemon = "work"
[[daemon]]
name = "work"
local = true
home = %q
instance_uid = "01HZZZZZZZZZZZZZZZZZZZZZ01"
token_env = "EXAMPLE_DAEMON_TOKEN"
`, t.TempDir())), 0o600))
	output := filepath.Join(home, "export.jsonl")
	_, err := realdaemon.RunCmdOutput(t, nil, "export", "--allow-running-daemon", "--output", output)
	require.NoError(t, err)
	assert.FileExists(t, output)
}

func TestExportActiveProfileRequiresExplicitPostgresSchema(t *testing.T) {
	home := clitest.SetupKataEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("KATA_SERVER", "")
	t.Setenv("KATA_DSN", "postgresql://example@127.0.0.1:1/example")
	t.Setenv("KATA_POSTGRES_SCHEMA", "  ")
	clitest.WriteActiveExportProfile(t, home, t.TempDir(), "01HZZZZZZZZZZZZZZZZZZZZZ01")
	_, err := InspectHostLocalStorage(t.Context(), true)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "KATA_POSTGRES_SCHEMA")
	t.Setenv("KATA_POSTGRES_SCHEMA", "kata")
	_, err = InspectHostLocalStorage(t.Context(), true)
	require.NoError(t, err)
}
