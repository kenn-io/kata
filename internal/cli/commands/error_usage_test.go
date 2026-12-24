package commands

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestErrorUsageCloseReasons(t *testing.T) {
	clitest.SetupKataEnv(t)
	t.Setenv("KATA_SERVER", "")
	for _, tc := range []struct {
		name    string
		flags   []string
		kind    cli.ErrKind
		exit    int
		message string
	}{
		{"missing", nil, cli.KindUsage, cli.ExitUsage, "close needs a reason: --done (with --commit, --pr, --test, --reviewed, --file, or --docbank), --wontfix, --duplicate-of <ref>, --superseded-by <ref>, or --audit-no-change"},
		{"multiple sugar", []string{"--done", "--wontfix"}, cli.KindUsage, cli.ExitUsage, "multiple reason sugar flags"},
		{"canonical and sugar", []string{"--reason", "done", "--done"}, cli.KindUsage, cli.ExitUsage, "corresponding sugar flag"},
		{"duplicate evidence", []string{"--done", "--commit", "abc1234", "--evidence", "commit:abc1234"}, cli.KindUsage, cli.ExitUsage, "duplicate evidence item"},
		{"duplicate repeated sugar evidence", []string{"--done", "--pr", "https://example.com/pull/1", "--pr", "https://example.com/pull/1"}, cli.KindUsage, cli.ExitUsage, "duplicate evidence item"},
		{"duplicate reviewed path", []string{"--done", "--reviewed", "a", "--reviewed", "a"}, cli.KindUsage, cli.ExitUsage, "duplicate path"},
		{"malformed evidence", []string{"--done", "--evidence", "broken"}, cli.KindValidation, cli.ExitValidation, "expected <type>:<value>"},
		{"unknown evidence type", []string{"--done", "--evidence", "other:value"}, cli.KindValidation, cli.ExitValidation, "unknown type"},
		{"empty issue reference", []string{"--done", "--evidence", "duplicate-of:"}, cli.KindValidation, cli.ExitValidation, "expected issue ref"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"close", "abc4", "--json"}, tc.flags...)
			stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
			require.Error(t, err)
			assert.Equal(t, tc.exit, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Empty(t, stdout)
			var got struct {
				Error struct {
					Kind     string `json:"kind"`
					ExitCode int    `json:"exit_code"`
					Message  string `json:"message"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &got))
			assert.Equal(t, string(tc.kind), got.Error.Kind)
			assert.Equal(t, tc.exit, got.Error.ExitCode)
			assert.Contains(t, got.Error.Message, tc.message)
		})
	}
}

func TestErrorUsageUnknownFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		path string
	}{
		{"edit long", []string{"edit", "abc4", "--label", "x", "--agent"}, "kata edit"},
		{"nested long", []string{"label", "add", "abc4", "bug", "--typo", "--agent"}, "kata label add"},
		{"nested shorthand", []string{"label", "add", "abc4", "bug", "-z", "--agent"}, "kata label add"},
		{"root long", []string{"--typo", "--agent"}, "kata"},
		{"json", []string{"edit", "abc4", "--label", "x", "--json"}, "kata edit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), tc.args...)
			require.Error(t, err)
			assert.Equal(t, cli.ExitUsage, cli.ExitCodeForErr(err, cli.RunEEntered))
			assert.Empty(t, stdout)
			hint := `run "` + tc.path + ` --help" for flags`
			assert.Contains(t, err.Error(), "unknown")
			if tc.name == "json" {
				var got struct {
					Error struct {
						Hint string `json:"hint"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal([]byte(stderr), &got))
				assert.Equal(t, hint, got.Error.Hint)
			} else {
				assert.Contains(t, stderr, "\nHint: "+hint+"\n")
			}
		})
	}
}

func TestErrorUsageNegativePositionKeepsAdvice(t *testing.T) {
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "show", "-1", "--agent")
	require.Error(t, err)
	assert.Equal(t, cli.ExitUsage, cli.ExitCodeForErr(err, cli.RunEEntered))
	assert.Contains(t, err.Error(), "negative numbers in positional args")
	assert.Contains(t, stderr, "kata show -- -1")
	assert.NotContains(t, stderr, "Hint:")
}
