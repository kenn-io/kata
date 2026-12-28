package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/tui"
)

// kata tui needs a TTY, so we exercise the registration via --help;
// cobra prints help text and returns before RunE is invoked.
//
// --all and --include-deleted are intentionally NOT
// registered: the daemon has no cross-project list endpoint and no
// include_deleted query param, so either flag would advertise a
// capability the wire cannot deliver. Both gates land at the daemon
// boundary; re-add when handlers_issues.go grows the routes.
func TestTUI_CommandRegistered(t *testing.T) {
	out, err := realdaemon.RunCmdOutput(t, nil, "tui", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "--uid-format") {
		t.Fatalf("--uid-format missing from help: %s", out)
	}
	if !strings.Contains(out, "--mouse") {
		t.Fatalf("--mouse missing from help: %s", out)
	}
	if !strings.Contains(out, "--limit") {
		t.Fatalf("--limit missing from help: %s", out)
	}
	if !strings.Contains(out, "kata tui [issue-ref]") {
		t.Fatalf("optional issue ref missing from help: %s", out)
	}
	for _, banned := range []string{"--all", "--include-deleted"} {
		if strings.Contains(out, banned) {
			t.Fatalf("%s leaked back into help (daemon support not yet wired): %s",
				banned, out)
		}
	}
}

func TestTUI_RejectsInvalidUIDFormatBeforeTTYCheck(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "tui", "--uid-format", "wide")
	if err == nil {
		t.Fatal("expected invalid uid format error")
	}
	if !strings.Contains(err.Error(), "uid format must be one of none, short, full") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTUI_RejectsAgentOutputBeforeLaunch(t *testing.T) {
	for _, args := range [][]string{
		{"--agent", "tui"},
		{"tui", "--agent"},
		{"--format", "agent", "tui"},
		{"tui", "--format", "agent"},
	} {
		stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.Error(t, err, "args %v", args)
		ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equal(t, cli.KindUsage, ce.Kind)
		assert.Contains(t, ce.Message, "kata tui does not support --agent")
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "kata tui does not support --agent")
		assert.NotContains(t, stderr, "terminal")
	}
}

func TestTUI_AcceptsOptionalIssueRef(t *testing.T) {
	var got tui.Options
	old := runTUI
	runTUI = func(_ context.Context, opts tui.Options) error {
		got = opts
		return nil
	}
	t.Cleanup(func() { runTUI = old })

	_, err := realdaemon.RunCmdOutput(t, nil, "tui", "abc4")
	require.NoError(t, err)
	assert.Equal(t, "abc4", got.InitialIssueRef)
}

func TestTUI_ThreadsProjectAndWorkspaceSelectors(t *testing.T) {
	var got tui.Options
	old := runTUI
	runTUI = func(_ context.Context, opts tui.Options) error {
		got = opts
		return nil
	}
	t.Cleanup(func() { runTUI = old })
	workspace := t.TempDir()

	_, err := realdaemon.RunCmdOutput(
		t, nil,
		"--project", "project-b",
		"--workspace", workspace,
		"tui", "abc4",
	)

	require.NoError(t, err)
	assert.Equal(t, "project-b", got.ProjectName)
	assert.Equal(t, workspace, got.Workspace)
	assert.Equal(t, "abc4", got.InitialIssueRef)
}

// TestTUI_RejectsMoreThanOneIssueRef guards the one-ref CLI contract:
// accepting two refs would make the direct-open target ambiguous.
func TestTUI_RejectsMoreThanOneIssueRef(t *testing.T) {
	_, err := realdaemon.RunCmdOutput(t, nil, "tui", "abc4", "def5")
	if err == nil {
		t.Fatal("expected error for more than one issue ref")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unknown command") &&
		!strings.Contains(msg, "accepts at most 1 arg") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestTUI_ConfirmQuitConfigAccepted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[tui]\nconfirm_quit = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := false
	old := runTUI
	runTUI = func(_ context.Context, _ tui.Options) error {
		run = true
		return nil
	}
	t.Cleanup(func() { runTUI = old })

	_, err := realdaemon.RunCmdOutput(t, nil, "tui")
	require.NoError(t, err)
	assert.True(t, run, "runTUI hook did not run")
}

func TestTUI_ConfirmQuitConfigModes(t *testing.T) {
	tests := []struct {
		name      string
		config    string
		wantSkip  bool
		wantMouse bool
	}{
		{name: "missing config"},
		{name: "missing key", config: "[tui]\nmouse = true\n", wantMouse: true},
		{name: "true", config: "[tui]\nconfirm_quit = true\n"},
		{name: "false", config: "[tui]\nconfirm_quit = false\n", wantSkip: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			if tt.config != "" {
				if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			var got tui.Options
			old := runTUI
			runTUI = func(_ context.Context, opts tui.Options) error {
				got = opts
				return nil
			}
			t.Cleanup(func() { runTUI = old })

			_, err := realdaemon.RunCmdOutput(t, nil, "tui")
			require.NoError(t, err)
			assert.Equal(t, tt.wantSkip, got.SkipQuitConfirm)
			assert.Equal(t, tt.wantMouse, got.Mouse)
		})
	}
}

func TestTUI_MouseOptionReadsConfigToml(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[tui]\nmouse = true\n"+clitest.UntrustedWebConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newTUICmd()
	got, err := resolveTUIConfig(cmd, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Mouse {
		t.Fatal("mouse option = false, want true from [tui] mouse")
	}
}

func TestTUI_MouseFlagOverridesConfigToml(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[tui]\nmouse = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newTUICmd()
	if err := cmd.Flags().Set("mouse", "true"); err != nil {
		t.Fatal(err)
	}
	got, err := resolveTUIConfig(cmd, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Mouse {
		t.Fatal("mouse option = false, want true from --mouse")
	}
}

func TestTUI_LimitConfigAndFlag(t *testing.T) {
	tests := []struct {
		name      string
		config    string
		args      []string
		wantLimit *int
	}{
		{name: "default when unset", args: []string{"tui"}},
		{name: "config positive limit", config: "[tui]\nlimit = 5000\n", args: []string{"tui"}, wantLimit: new(5000)},
		{name: "config zero unlimited", config: "[tui]\nlimit = 0\n", args: []string{"tui"}, wantLimit: new(0)},
		{name: "flag overrides config positive", config: "[tui]\nlimit = 5000\n", args: []string{"tui", "--limit", "4000"}, wantLimit: new(4000)},
		{name: "flag zero overrides config", config: "[tui]\nlimit = 5000\n", args: []string{"tui", "--limit", "0"}, wantLimit: new(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(tt.config), 0o600))
			}

			var got tui.Options
			old := runTUI
			runTUI = func(_ context.Context, opts tui.Options) error {
				got = opts
				return nil
			}
			t.Cleanup(func() { runTUI = old })

			_, err := realdaemon.RunCmdOutput(t, nil, tt.args...)
			require.NoError(t, err)
			assert.Equal(t, tt.wantLimit, got.Limit)
		})
	}
}

func TestTUI_RejectsInvalidLimitBeforeLaunch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	old := runTUI
	runTUI = func(_ context.Context, _ tui.Options) error {
		t.Fatal("runTUI should not be called on invalid limit")
		return nil
	}
	t.Cleanup(func() { runTUI = old })

	_, err := realdaemon.RunCmdOutput(t, nil, "tui", "--limit", "-1")
	require.Error(t, err)
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Equal(t, cli.KindValidation, ce.Kind)
	assert.Contains(t, ce.Message, "--limit")

	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[tui]\nlimit = -1\n"), 0o600))
	_, err = realdaemon.RunCmdOutput(t, nil, "tui")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tui.limit")
}
