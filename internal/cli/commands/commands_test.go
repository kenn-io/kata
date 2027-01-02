package commands

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/testenv"
)

func TestRoot_HelpListsUniversalFlags(t *testing.T) {
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--help"))
	assert.Contains(t, out, "--format")
	assert.Contains(t, out, "--json")
	assert.Contains(t, out, "--agent")
	assert.Contains(t, out, "--quiet")
	assert.Contains(t, out, "--as")
	assert.Contains(t, out, "--workspace")
	assert.Contains(t, out, "--daemon")
	assertNoFederationStorageInternals(t, out)
}

func TestRootHelpMentionsFederationWithoutStorageInternals(t *testing.T) {
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--help"))
	assert.Contains(t, strings.ToLower(out), "federation")
	assertNoFederationStorageInternals(t, out)
}

func TestDaemonHelpDoesNotMentionFederation(t *testing.T) {
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "daemon", "--help"))
	clitest.AssertNoFederationInternals(t, out)
}

func TestImportHelpDoesNotMentionFederationInternals(t *testing.T) {
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "import", "--help"))
	assert.Contains(t, out, "write leases")
	assert.Contains(t, out, "issue owners")
	assert.Contains(t, out, "--ttl deadlines")
	clitest.AssertNoFederationInternals(t, out)
}

func TestNormalCommandsDoNotMentionFederation(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	short := realdaemon.CreateIssue(t, env, pid, "ordinary work")

	for name, out := range map[string]string{
		"create":        realdaemon.RunCLI(t, env, dir, "create", "plain issue"),
		"list":          realdaemon.RunCLI(t, env, dir, "list"),
		"show":          realdaemon.RunCLI(t, env, dir, "show", short),
		"projects list": realdaemon.RequireCmdOutput(t, env, "projects", "list"),
		"projects show": realdaemon.RequireCmdOutput(t, env, "projects", "show", clitest.Itoa(pid)),
	} {
		clitest.AssertNoFederationInternals(t, out, name)
	}
}

func assertNoFederationStorageInternals(t *testing.T, out string, msgAndArgs ...any) {
	t.Helper()
	lower := strings.ToLower(out)
	for _, forbidden := range []string{
		"enrollment",
		"enrollments",
		"hlc",
		"origin_instance_uid",
		"hidden setup",
	} {
		assert.NotContains(t, lower, forbidden, msgAndArgs...)
	}
}

func TestNewRootCmdResetsGlobalFlagState(t *testing.T) {
	clitest.ResetFlags(t)
	cli.Flags.Sel = cli.OutputSelection{Formats: []string{"json"}, JSON: true, Agent: true}
	cli.Flags.Mode = cli.OutputJSON
	cli.Flags.Workspace = "/tmp/leaked"
	cli.Flags.Daemon = "shared"

	var out bytes.Buffer
	cmd := clitest.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"version"})

	require.NoError(t, cmd.Execute())
	assert.Equal(t, cli.OutputSelection{}, cli.Flags.Sel)
	assert.Equal(t, cli.OutputHuman, cli.Flags.Mode,
		"a run with no output flags resolves to human, not the leaked mode")
	assert.Empty(t, cli.Flags.Workspace)
	assert.Empty(t, cli.Flags.Daemon)
}

// TestExitCodeFor_PureMapping pins the exit-code decision logic so a future
// refactor can't silently revert ExitUsage vs ExitInternal classification.
func TestExitCodeFor_PureMapping(t *testing.T) {
	assert.Equal(t, cli.ExitUsage, cli.ExitCodeFor(assert.AnError, false),
		"cobra parse error (RunE never entered) maps to ExitUsage")
	assert.Equal(t, cli.ExitInternal, cli.ExitCodeFor(assert.AnError, true),
		"plain RunE failure (runEEntered=true) maps to ExitInternal")
}

// TestRunEEntered_FalseOnUnknownCommand verifies cobra rejects an unknown
// command before PersistentPreRunE fires.
func TestRunEEntered_FalseOnUnknownCommand(t *testing.T) {
	clitest.ResetRunEEntered(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "this-command-does-not-exist")
	require.Error(t, err)
	assert.False(t, cli.RunEEntered, "PersistentPreRunE must not fire on unknown command")
	assert.Equal(t, cli.ExitUsage, cli.ExitCodeFor(err, cli.RunEEntered))
}

func TestUnknownCommandIsNamedBeforeItsFlags(t *testing.T) {
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "lst", "--limit", "3")
	require.Error(t, err)
	assert.Contains(t, stderr, `unknown command "lst" for "kata"`)
}

// TestRunEEntered_FalseOnNoArgsViolation confirms the cobra.NoArgs validator
// on whoami short-circuits before PersistentPreRunE.
func TestRunEEntered_FalseOnNoArgsViolation(t *testing.T) {
	clitest.ResetRunEEntered(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "whoami", "unexpected-positional-arg")
	require.Error(t, err)
	assert.False(t, cli.RunEEntered, "NoArgs rejection must short-circuit before PersistentPreRunE")
	assert.Equal(t, cli.ExitUsage, cli.ExitCodeFor(err, cli.RunEEntered))
}

// TestRunEEntered_TrueOnSuccessfulRunE confirms PersistentPreRunE fires when
// args/flags are valid. whoami needs no daemon, so it's a clean witness.
func TestRunEEntered_TrueOnSuccessfulRunE(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "whoami", "--as", "test-actor")
	require.NoError(t, err)
	assert.True(t, cli.RunEEntered, "PersistentPreRunE should fire before whoami's RunE")
}

func TestRoot_LeaseVerbsAreFederationScoped(t *testing.T) {
	registered := clitest.RootSubcommands()
	// `claim` lives at root for the simple ownership claim (PR #49); the
	// federation write-lease verbs stay under `federation lease`.
	_, ok := registered["release"]
	assert.False(t, ok, "root must not register federation lease command \"release\"")
	federation, ok := registered["federation"]
	require.True(t, ok, "root must register federation")
	lease, _, err := federation.Find([]string{"lease"})
	require.NoError(t, err)
	assert.Equal(t, "lease", lease.Name())
}

func TestHelp_DescribesAgentContractSurfaces(t *testing.T) {
	initHelp := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "init", "--help"))
	assert.Contains(t, initHelp, "Codex CLI contract and work.attention hooks")
}

func TestHelp_RefFlagsDoNotAdvertiseLegacyNumbers(t *testing.T) {
	for _, args := range [][]string{
		{"create", "--help"},
		{"edit", "--help"},
	} {
		stdout, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.NoError(t, err)
		assert.NotContains(t, stdout, "#N")
		assert.NotContains(t, stdout, "bare number")
		assert.NotContains(t, stdout, "8+ char prefix")
		assert.Contains(t, stdout, "short_id")
		assert.Contains(t, stdout, "kata#abc4")
	}
}

// TestEmitError_JSONMode_ProducesParseableEnvelope confirms that under
// --json the error path emits a JSON envelope shaped after the
// daemon's ErrorEnvelope plus client-side `kind` and `exit_code` fields,
// instead of "kata: <message>". This is the contract gap that hammer
// finding #3 flagged.
func TestEmitError_JSONMode_ProducesParseableEnvelope(t *testing.T) {
	cliErr := &cli.Error{
		Message:  "issue not found",
		Code:     "issue_not_found",
		Kind:     cli.KindNotFound,
		ExitCode: cli.ExitNotFound,
	}
	var buf bytes.Buffer
	cli.EmitErrorForMode(&buf, cliErr, cli.OutputJSON, true)
	got := clitest.ParseErrorEnvelope(t, buf.Bytes())
	assert.Equal(t, "not_found", got.Error.Kind)
	assert.Equal(t, "issue_not_found", got.Error.Code)
	assert.Equal(t, "issue not found", got.Error.Message)
	assert.Equal(t, cli.ExitNotFound, got.Error.ExitCode)
}

// TestEmitError_HumanMode_StillPrintsKataPrefix locks the legacy
// human path so a future refactor doesn't break scripts grepping
// stderr for "kata:".
func TestEmitError_HumanMode_StillPrintsKataPrefix(t *testing.T) {
	cliErr := &cli.Error{
		Message: "title must not be empty", Kind: cli.KindValidation,
		ExitCode: cli.ExitValidation,
	}
	var buf bytes.Buffer
	cli.EmitErrorForMode(&buf, cliErr, cli.OutputHuman, true)
	assert.Contains(t, buf.String(), "kata: title must not be empty")
}

func TestEmitError_AgentMode_CommandError(t *testing.T) {
	cliErr := &cli.Error{
		Message:  "comment body is required",
		Code:     "comment_body_required",
		Kind:     cli.KindValidation,
		ExitCode: cli.ExitValidation,
	}
	var buf bytes.Buffer
	cli.EmitAgentError(&buf, "comment", cliErr)
	assert.Equal(t, "ERR comment validation: comment body is required\n", buf.String())
}

func TestEmitError_StripsControlsFromDaemonText(t *testing.T) {
	cliErr := &cli.Error{
		Message:  "lease denied: mal\x1b]0;owned\alory already holds abc4\nsecond line",
		Hint:     "ask mal\x1b[2Jlory",
		Code:     "claim_denied",
		Kind:     cli.KindConflict,
		ExitCode: cli.ExitConflict,
	}
	var human, agent bytes.Buffer
	cli.EmitErrorForMode(&human, cliErr, cli.OutputHuman, true)
	assert.Equal(t, "kata: lease denied: mallory already holds abc4\nsecond line\nhint: ask mallory\n", human.String())
	cli.EmitAgentError(&agent, "lease", cliErr)
	assert.Equal(t, "ERR lease conflict: lease denied: mallory already holds abc4\nHint: ask mallory\n", agent.String())
}

func TestEmitError_AgentMode_ParseErrorSingleLine(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "cretae")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR kata usage:"),
		"stderr should start with agent usage error, got %q", stderr)
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "agent error must be one physical line: %q", stderr)
	assert.NotContains(t, stderr, "Did you mean")
}

func TestEmitError_OutputModeErrorPrecedesUnknownCommand(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--format", "xml", "cretae")
	require.Error(t, err)
	assert.Contains(t, stderr, "unsupported output format")
	assert.NotContains(t, stderr, "unknown command")
}

func TestEmitError_AgentAliasWithInvalidFormatStillUsesAgent(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "--format", "xml", "version")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR version usage:"),
		"stderr should use agent mode, got %q", stderr)
	assert.Contains(t, stderr, "unsupported output format")
}

func TestEmitError_OutputModeConflictPrecedesUnknownCommand(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--json", "--agent", "cretae")
	require.Error(t, err)
	assert.Contains(t, stderr, "conflicting output modes")
	assert.NotContains(t, stderr, "unknown command")
}

func TestOutputMode_RepeatedFormatConflicts(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"--format", "human", "--format", "json", "version")
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "conflicting output modes")
}

func TestOutputMode_ContractAcceptedOnlyForQuickstart(t *testing.T) {
	for _, command := range []string{"quickstart", "agent-instructions"} {
		t.Run(command, func(t *testing.T) {
			clitest.ResetRunEEntered(t)
			clitest.ResetFlags(t)
			stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
				"--format", "contract", command)
			require.NoError(t, err)
			assert.NotEmpty(t, stdout)
			assert.Empty(t, stderr)
		})
	}
}

func TestOutputMode_ContractRejectedForUnrelatedCommands(t *testing.T) {
	for _, args := range [][]string{
		{"--format", "contract", "version"},
		{"--format", "contract", "list"},
		{"--format", "contract"},
	} {
		clitest.ResetRunEEntered(t)
		clitest.ResetFlags(t)
		stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.Error(t, err)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, `unsupported output format "contract"`)
	}
}

func TestOutputMode_QuickstartUsageListsContractFormat(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"--format", "bogus", "quickstart")
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "want human, json, agent, or contract")
}

func TestOutputMode_ContractConflictsWithAgentAndJSON(t *testing.T) {
	for _, flag := range []string{"--agent", "--json"} {
		t.Run(flag, func(t *testing.T) {
			clitest.ResetRunEEntered(t)
			clitest.ResetFlags(t)
			stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
				"--format", "contract", flag, "quickstart")
			require.Error(t, err)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "conflicting output modes")
		})
	}
}

func TestEmitError_QuickstartContractConflictUsesAgentFallback(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"quickstart", "--agent", "--format", "contract")
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR quickstart usage:"),
		"contract conflict should retain agent error output, got %q", stderr)
	assert.Contains(t, stderr, "conflicting output modes")
}

func TestEmitError_QuickstartContractConflictUsesJSONFallback(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(),
		"quickstart", "--format", "contract", "--format", "json")
	require.Error(t, err)
	assert.Empty(t, stdout)
	got := clitest.ParseErrorEnvelope(t, []byte(stderr))
	assert.Equal(t, "usage", got.Error.Kind)
	assert.Equal(t, "conflicting output modes", got.Error.Message)
	assert.Equal(t, cli.ExitUsage, got.Error.ExitCode)
}

func TestEmitError_RawModeScanParsesJSONTrueValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--json=true", "cretae")
	require.Error(t, err)
	got := clitest.ParseErrorEnvelope(t, []byte(stderr))
	assert.Equal(t, "usage", got.Error.Kind)
	assert.Contains(t, got.Error.Message, "unknown command")
}

func TestEmitError_RawModeScanParsesAgentTrueValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent=true", "cretae")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR kata usage:"),
		"stderr should use agent mode, got %q", stderr)
}

func TestEmitError_RawModeScanParsesJSONFalseValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--json=false", "cretae")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
}

func TestEmitError_RawModeScanParsesAgentFalseValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent=false", "cretae")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
}

func TestEmitError_RawModeScanSkipsWorkspaceFormatValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--workspace", "--format", "show")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
	assert.NotContains(t, stderr, "unsupported output format")
}

func TestEmitError_RawModeScanSkipsWorkspaceAgentValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--workspace", "--agent", "show")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
	assert.NotContains(t, stderr, "ERR ")
}

func TestEmitError_RawModeScanSkipsCreateBodyJSONValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "create", "--body", "--json")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
	assert.Falsef(t, strings.HasPrefix(stderr, "{"), "stderr should not be JSON, got %q", stderr)
}

func TestEmitError_InvalidCommandPathDoesNotSwallowJSON(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "typo", "create", "--body", "--json")
	require.Error(t, err)
	got := clitest.ParseErrorEnvelope(t, []byte(stderr))
	assert.Equal(t, "usage", got.Error.Kind)
	assert.Contains(t, got.Error.Message, "unknown command")
}

func TestEmitError_RawModeScanSkipsCreateBodyAgentValue(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "create", "--body", "--agent")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "kata:"), "stderr should stay human, got %q", stderr)
	assert.NotContains(t, stderr, "ERR ")
}

func TestEmitError_AgentMode_CommandArgErrorUsesLeafCommand(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "show")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR show usage:"),
		"stderr should start with agent usage error for show, got %q", stderr)
}

// TestEmitError_AgentMode_FlagParseErrorUsesLeafCommand covers the only
// consumer of the error path's fallback mode: cobra rejects the flags before
// PersistentPreRunE resolves an output mode, so the ERR line's mode has to be
// recovered from argv. Without that, an --agent caller gets a human-shaped
// error it cannot parse.
func TestEmitError_AgentMode_FlagParseErrorUsesLeafCommand(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "--agent", "show", "--nonexistent-flag")
	require.Error(t, err)
	assert.Truef(t, strings.HasPrefix(stderr, "ERR show usage:"),
		"a flag-parse failure under --agent must still emit the agent ERR shape, got %q", stderr)
}

// TestEmitError_NonCliError_SynthesizesEnvelope confirms a plain
// error (e.g. a network failure that escaped the Error wrap)
// still gets a uniform JSON envelope when --json is set, with the
// kind inferred from the runEReached heuristic.
func TestEmitError_NonCliError_SynthesizesEnvelope(t *testing.T) {
	plain := errors.New("connection refused")
	var buf bytes.Buffer
	cli.EmitErrorForMode(&buf, plain, cli.OutputJSON, true) // runEReached=true → ExitInternal/internal
	got := clitest.ParseErrorEnvelope(t, buf.Bytes())
	assert.Equal(t, "internal", got.Error.Kind)
	assert.Equal(t, "connection refused", got.Error.Message)
	assert.Equal(t, cli.ExitInternal, got.Error.ExitCode)
}

// TestKindForExit pins the exit-code → kind mapping so additions to
// the exit-code table can't silently drift.
func TestKindForExit(t *testing.T) {
	cases := map[int]cli.ErrKind{
		cli.ExitOK:            cli.KindInternal, // 0 isn't an error path; defaults
		cli.ExitInternal:      cli.KindInternal,
		cli.ExitUsage:         cli.KindUsage,
		cli.ExitValidation:    cli.KindValidation,
		cli.ExitNotFound:      cli.KindNotFound,
		cli.ExitConflict:      cli.KindConflict,
		cli.ExitConfirm:       cli.KindConfirm,
		cli.ExitDaemonUnavail: cli.KindDaemonUnavail,
		cli.ExitAuth:          cli.KindAuth,
	}
	for code, want := range cases {
		assert.Equalf(t, want, cli.KindForExit(code),
			"kindForExit(%d) = %q, want %q", code, cli.KindForExit(code), want)
	}
}

// TestKindForStatus pins the HTTP-status → kind mapping (used by
// APIErrFromBody when the daemon returns an error envelope).
func TestKindForStatus(t *testing.T) {
	assert.Equal(t, cli.KindValidation, cli.KindForStatus(400))
	assert.Equal(t, cli.KindAuth, cli.KindForStatus(401))
	assert.Equal(t, cli.KindAuth, cli.KindForStatus(403))
	assert.Equal(t, cli.KindNotFound, cli.KindForStatus(404))
	assert.Equal(t, cli.KindConflict, cli.KindForStatus(409))
	assert.Equal(t, cli.KindConfirm, cli.KindForStatus(412))
	assert.Equal(t, cli.KindInternal, cli.KindForStatus(500))
}

func TestAuthStatusErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantCode  string
		wantAgent string
	}{
		{
			name:      "revoked or wrong token",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"token_invalid","message":"token invalid"}}`,
			wantCode:  "token_invalid",
			wantAgent: "ERR list auth: token invalid\n",
		},
		{
			name:      "missing auth",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"auth_required","message":"authentication required"}}`,
			wantCode:  "auth_required",
			wantAgent: "ERR list auth: authentication required\n",
		},
		{
			name:      "scoped token forbidden",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"scoped_operation_forbidden","message":"operation is outside token scope"}}`,
			wantCode:  "scoped_operation_forbidden",
			wantAgent: "ERR list auth: operation is outside token scope\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cli.APIErrFromBody(tc.status, []byte(tc.body))
			assert.Equal(t, cli.KindAuth, err.Kind)
			assert.Equal(t, cli.ExitAuth, err.ExitCode)
			assert.Equal(t, tc.wantCode, err.Code)

			var jsonBuf bytes.Buffer
			cli.EmitErrorForMode(&jsonBuf, err, cli.OutputJSON, true)
			got := clitest.ParseErrorEnvelope(t, jsonBuf.Bytes())
			assert.Equal(t, string(cli.KindAuth), got.Error.Kind)
			assert.Equal(t, tc.wantCode, got.Error.Code)
			assert.Equal(t, cli.ExitAuth, got.Error.ExitCode)

			var agentBuf bytes.Buffer
			cli.ErrorCommandName = "list"
			t.Cleanup(func() { cli.ErrorCommandName = "" })
			cli.EmitErrorForMode(&agentBuf, err, cli.OutputAgent, true)
			assert.Equal(t, tc.wantAgent, agentBuf.String())
		})
	}

	plain := cli.ExternalCLIResponseError(http.StatusUnauthorized, []byte("unauthorized"), nil)
	ce := clitest.RequireCLIError(t, plain, cli.ExitAuth)
	assert.Equal(t, cli.KindAuth, ce.Kind)
}

func TestBlankProjectFlagIsRefused(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	for _, command := range [][]string{
		{"create", "Renew the contract"},
		{"list"},
		{"cron", "pause"},
	} {
		for _, value := range []string{"", "   "} {
			args := append([]string{"--project", value}, command...)
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, cli.KindValidation, ce.Kind)
			assert.Contains(t, ce.Message, "--project must not be empty")
		}
	}
}

func TestInvalidUTF8ArgumentsAreRefused(t *testing.T) {
	clitest.ResetFlags(t)
	clitest.SetupKataEnv(t)
	bad := "caf\xe9"
	for _, tc := range []struct {
		name    string
		args    []string
		wantMsg string
	}{
		{
			name:    "create title",
			args:    []string{"create", bad},
			wantMsg: "argument is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "create body",
			args:    []string{"create", "Valid title", "--body", bad},
			wantMsg: "--body is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "comment body",
			args:    []string{"comment", "abc4", "--body", bad},
			wantMsg: "--body is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "assign owner",
			args:    []string{"assign", "abc4", bad},
			wantMsg: "argument is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "global as",
			args:    []string{"--as", bad, "list"},
			wantMsg: "--as is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "edit title",
			args:    []string{"edit", "abc4", "--title", bad},
			wantMsg: "--title is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "meta set value",
			args:    []string{"meta", "set", "abc4", "note", bad},
			wantMsg: "argument is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "close message",
			args:    []string{"close", "abc4", "--done", "--message", bad},
			wantMsg: "--message is not valid UTF-8; convert it to UTF-8 and try again",
		},
		{
			name:    "slice flag",
			args:    []string{"list", "--label", bad},
			wantMsg: "--label is not valid UTF-8; convert it to UTF-8 and try again",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := clitest.ExecuteRootCapture(t, t.Context(), tc.args...)
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, cli.KindValidation, ce.Kind)
			assert.Equal(t, tc.wantMsg, ce.Message)

			var stderr bytes.Buffer
			code := cli.ExecuteRootCmd(t.Context(), NewRootCmd(), append(append([]string{}, tc.args...), "--json"), &stderr)
			assert.Equal(t, cli.ExitValidation, code)
			got := clitest.ParseErrorEnvelope(t, stderr.Bytes())
			assert.Equal(t, string(cli.KindValidation), got.Error.Kind)
			assert.Equal(t, tc.wantMsg, got.Error.Message)
		})
	}
}

// TestHealth_DoesNotAutoStartDaemon covers hammer-test finding #1:
// `kata health` used to call EnsureDaemon, which auto-starts a
// daemon if none is running. A health probe should report the
// system's actual state, not paper over it. After the fix, health
// uses DiscoverDaemon and returns a KindDaemonUnavail Error when
// no daemon is found.
func TestHealth_DoesNotAutoStartDaemon(t *testing.T) {
	// We can't easily test "no daemon" directly because tests share a
	// daemon namespace, but we CAN verify the DiscoverDaemon helper
	// returns a KindDaemonUnavail Error when discovery fails. The
	// caller (health.RunE) propagates the error verbatim, so this
	// test pins the helper's contract.
	clitest.ResetFlags(t)
	// Empty context (no BaseURLKey) + a fresh KATA_HOME guarantees
	// no daemon discovery succeeds.
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_SERVER", "")
	_, err := cli.DiscoverDaemon(t.Context())
	require.Error(t, err)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, cli.ExitDaemonUnavail, ce.ExitCode)
	assert.Equal(t, cli.KindDaemonUnavail, ce.Kind)
	assert.Contains(t, ce.Message, "no daemon running",
		"hint must point the user at the right action")
}

func TestHealthCommandDoesNotAutoStartDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_SERVER", "")

	cmd := daemoncmd.NewHealthCmd()
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	err := cmd.ExecuteContext(t.Context())

	ce := clitest.RequireCLIError(t, err, cli.ExitDaemonUnavail)
	assert.Equal(t, cli.KindDaemonUnavail, ce.Kind)
	assert.Contains(t, ce.Message, "no daemon running")
}

func TestHealthReportsLiveUnreachableDaemon(t *testing.T) {
	clitest.ResetFlags(t)
	home := clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	address := "unix://" + filepath.Join(home, "missing.sock")
	require.NoError(t, clitest.WriteRuntimeFor(home, address))

	_, err := cli.DiscoverDaemon(t.Context())

	require.Error(t, err)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, cli.ExitDaemonUnavail, ce.ExitCode)
	assert.Equal(t, cli.KindDaemonUnavail, ce.Kind)
	assert.Contains(t, ce.Message, "daemon pid")
	assert.Contains(t, ce.Message, address)
	assert.Contains(t, ce.Message, "missing.sock")
	assert.NotContains(t, ce.Message, "no daemon running")
}

func TestHealth_NamedLocalDaemonDoesNotAutoStart(t *testing.T) {
	clitest.ResetFlags(t)
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_SERVER", "")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`
[[daemon]]
name = "local"
local = true
`), 0o600))
	cli.Flags.Daemon = "local"

	_, err := cli.DiscoverDaemon(t.Context())

	require.Error(t, err)
	var ce *cli.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, cli.ExitDaemonUnavail, ce.ExitCode)
	assert.Equal(t, cli.KindDaemonUnavail, ce.Kind)
	assert.Contains(t, ce.Message, "no daemon running",
		"named local health must inspect existing runtime files, not auto-start")
}

// TestHealth_HonorsKataServer ensures a configured remote URL is
// selected by DiscoverDaemon. Without this, `kata health` ignores
// KATA_SERVER and reports either a stale local daemon or "no daemon
// running" — both of which contradict the user's explicit selection.
func TestHealth_HonorsKataServer(t *testing.T) {
	clitest.ResetFlags(t)
	t.Setenv("KATA_HOME", t.TempDir())

	env := testenv.New(t)
	t.Setenv("KATA_SERVER", env.URL)

	url, err := cli.DiscoverDaemon(t.Context())
	require.NoError(t, err)
	assert.Equal(t, env.URL, url,
		"discoverDaemon must return the KATA_SERVER URL when it's reachable")
}

// TestList_ShowsOwnerInParens covers hammer-test #10: list and ready
// used to disagree on what the trailing "(...)" cell meant — list
// printed Author, ready printed Owner. List now matches ready by
// printing Owner; unowned issues render as "(unowned)" so the cell
// is never empty.
func TestList_ShowsOwnerInParens(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	body := []byte(`{"actor":"x","title":"T","owner":"alice"}`)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", bytes.NewReader(body))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test-only loopback
	require.NoError(t, err)
	require.Equal(t, 200, resp.StatusCode)
	_ = resp.Body.Close()

	out := realdaemon.RunCLI(t, env, dir, "list")
	assert.Contains(t, out, "(alice)", "list must show owner in parens")
	assert.NotContains(t, out, "(x)",
		"list must not show author in parens (would disagree with ready)")
}

// TestNegativePositional_ProducesUsefulError covers hammer-test #9:
// a positional that looks like a negative integer (kata show -1)
// used to produce "unknown shorthand flag: '1' in -1" — useless.
// Now translated into a KindUsage Error pointing the user at
// the `--` separator workaround.
func TestNegativePositional_ProducesUsefulError(t *testing.T) {
	for _, args := range [][]string{
		{"show", "-1"},
		{"delete", "-1"},
		{"edit", "-1", "--title", "x"},
	} {
		_, err := realdaemon.RunCmdOutput(t, nil, args...)
		require.Errorf(t, err, "args %v should error", args)
		ce := clitest.RequireCLIError(t, err, cli.ExitUsage)
		assert.Equal(t, cli.KindUsage, ce.Kind)
		assert.Contains(t, ce.Message, "--",
			"useful error must mention the `--` separator workaround")
	}
}

func TestRoot_RejectsEmptyActorOverride(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "env-actor")
	for _, mode := range []string{"human", "json", "agent"} {
		for _, empty := range [][]string{{"--as", ""}, {"--as="}} {
			for _, command := range [][]string{nil, {"whoami"}, {"version"}, {"--version"}, {"probe", "write"}} {
				for _, before := range []bool{false, true} {
					args := append([]string{"--format", mode}, command...)
					if before {
						args = append(append([]string{}, empty...), args...)
					} else {
						args = append(args, empty...)
					}
					t.Run(strings.Join(args, " "), func(t *testing.T) {
						clitest.ResetFlags(t)
						cmd := clitest.NewRootCmd()
						ran := false
						probe := &cobra.Command{Use: "probe"}
						probe.AddCommand(&cobra.Command{Use: "write", Run: func(*cobra.Command, []string) { ran = true }})
						cmd.AddCommand(probe)
						var stdout, stderr bytes.Buffer
						cmd.SetOut(&stdout)
						cmd.SetErr(&stderr)
						cmd.SetArgs(args)
						err := cmd.Execute()
						var ce *cli.Error
						require.ErrorAs(t, err, &ce)
						assert.Equal(t, cli.KindValidation, ce.Kind)
						assert.Equal(t, cli.ExitValidation, ce.ExitCode)
						assert.Equal(t, "--as must be non-empty", ce.Message)
						assert.Empty(t, stdout.String())
						assert.False(t, ran)
						cli.EmitRootError(&stderr, cmd, args, err, cli.RunEEntered)
						switch mode {
						case "json":
							got := clitest.ParseErrorEnvelope(t, stderr.Bytes())
							assert.Equal(t, "validation", got.Error.Kind)
							assert.Equal(t, cli.ExitValidation, got.Error.ExitCode)
						case "agent":
							assert.Contains(t, stderr.String(), " validation: --as must be non-empty")
						default:
							assert.Contains(t, stderr.String(), "kata: --as must be non-empty")
						}
					})
				}
			}
		}
	}
}

func TestRoot_HelpWithEmptyActorOverride(t *testing.T) {
	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "whoami", "--help", "--as=")
	assert.Contains(t, string(out), "kata whoami [flags]")
}

func FuzzRootActorOverride(f *testing.F) {
	for _, actor := range []string{"", "operator", " ", "--agent", "λ"} {
		f.Add(actor, true, true, true)
	}
	f.Add("", false, false, false)
	f.Fuzz(func(t *testing.T, actor string, present, equals, before bool) {
		if strings.ContainsRune(actor, '\x00') {
			t.Skip("command-line arguments cannot contain NUL bytes")
		}
		clitest.ResetFlags(t)
		t.Setenv("KATA_AUTHOR", "env-actor")
		cmd := clitest.NewRootCmd()
		var gotActor, gotSource string
		probe := &cobra.Command{Use: "probe"}
		probe.AddCommand(&cobra.Command{Use: "write", Run: func(cmd *cobra.Command, _ []string) {
			gotActor, gotSource = cli.ResolveActor(cmd.Context(), cli.Flags.As, nil)
		}})
		cmd.AddCommand(probe)
		args := []string{"probe", "write"}
		if present {
			override := []string{"--as", actor}
			if equals {
				override = []string{"--as=" + actor}
			}
			if before {
				args = append(override, args...)
			} else {
				args = append(args, override...)
			}
		}
		cmd.SetArgs(args)
		err := cmd.Execute()
		if present && actor == "" {
			var ce *cli.Error
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, cli.KindValidation, ce.Kind)
			assert.Equal(t, cli.ExitValidation, ce.ExitCode)
			assert.Empty(t, gotSource, "command must not run")
			return
		}
		require.NoError(t, err)
		if present {
			assert.Equal(t, actor, gotActor)
			assert.Equal(t, "flag", gotSource)
		} else {
			assert.Equal(t, "env-actor", gotActor)
			assert.Equal(t, "env", gotSource)
		}
	})
}

func TestRoot_CommandGroupArguments(t *testing.T) {
	for _, group := range []string{"checklist", "label", "projects", "tokens", "teams members", "completion"} {
		t.Run(group, func(t *testing.T) {
			args := strings.Fields(group)
			out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), append(args, "delete", "demo")...)
			require.Error(t, err)
			assert.Equal(t, cli.ExitUsage, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Empty(t, out)
			assert.Contains(t, stderr, `kata: unknown command "delete" for "kata `+group+`"`)

			out, stderr, err = clitest.ExecuteRootCapture(t, t.Context(), args...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			assert.Contains(t, out, "Usage:\n  kata "+group+" [command]")
		})
	}
}

// The commands are only validated, not run, so a regression cannot stop a real
// daemon or write an export.
func TestRoot_CommandsWithoutArgsRefuseExtraWords(t *testing.T) {
	for _, path := range []string{"daemon stop", "export", "list"} {
		cmd, rest, err := clitest.NewRootCmd().Find(strings.Fields(path))
		require.NoError(t, err)
		require.Empty(t, rest)
		assert.Error(t, cmd.ValidateArgs([]string{"extra"}), path)
	}
}

func TestRoot_CommandGroupSuggestions(t *testing.T) {
	for _, tc := range []struct{ group, typo, suggestion string }{
		{"checklist", "remvoe", "remove"},
		{"projects", "remvoe", "remove"},
		{"agent-hook attention", "strt", "start"},
	} {
		t.Run(tc.group, func(t *testing.T) {
			_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), append(strings.Fields(tc.group), tc.typo)...)
			require.Error(t, err)
			assert.Equal(t, cli.ExitUsage, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Contains(t, stderr, "kata: unknown command \""+tc.typo+"\" for \"kata "+tc.group+"\"\n\nDid you mean this?\n\t"+tc.suggestion+"\n")
		})
	}
}
