package commands

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestPurge_NoForceIsValidationError(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "vaporize")

	err := f.Execute("purge", short)
	_ = clitest.RequireCLIError(t, err, cli.ExitValidation)
}

func TestPurge_ForceWithConfirmRemovesEverything(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "vaporize")

	require.NoError(t, f.Execute("purge", short, "--force", "--confirm", "PURGE kata#"+short))
	assert.Contains(t, f.Buf.String(), "purged")
}

func TestPurge_AgentOutput(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	short := clitest.CreateIssueViaHTTP(t, env, dir, "vaporize")

	out := clitest.RunCLI(t, env, dir, "--agent", "purge", short, "--force", "--confirm", "PURGE kata#"+short)

	assert.Regexp(t, `(?m)^OK purge `+short, out)
	assert.Contains(t, out, `Issue: `+short+` vaporize`)
	assert.Contains(t, out, "Status: purged")
}

// TestPurge_NoTTYNoConfirmIsConfirmRequired mirrors the delete coverage:
// non-terminal stdin + missing --confirm must surface as exit 6
// confirm_required, not as a confirm_mismatch from an empty TTY read.
func TestPurge_NoTTYNoConfirmIsConfirmRequired(t *testing.T) {
	clitest.StubIsTTY(t, false)
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "vaporize")

	err := f.Execute("purge", short, "--force")
	ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
	assert.Equal(t, "confirm_required", ce.Code)
}

// TestPurge_ReasonFlagPersistsToPurgeLog verifies that `--reason "..."`
// flows through the CLI → HTTP body → daemon → DB so the purge_log.reason
// column captures the operator's free-text justification.
func TestPurge_ReasonFlagPersistsToPurgeLog(t *testing.T) {
	f := clitest.NewFixture(t)
	short := clitest.CreateIssueViaHTTP(t, f.Env, f.Dir, "vaporize")

	const wantReason = "spam test data"
	require.NoError(t, f.Execute("purge", short,
		"--force", "--confirm", "PURGE kata#"+short, "--reason", wantReason))

	var got *string
	err := f.Env.DB.QueryRowContext(t.Context(),
		`SELECT reason FROM purge_log ORDER BY id DESC LIMIT 1`).Scan(&got)
	require.NoError(t, err)
	require.NotNil(t, got, "purge_log.reason should not be NULL when --reason was provided")
	assert.Equal(t, wantReason, *got)
}
