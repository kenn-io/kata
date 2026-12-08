package cron_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
)

// Historical decoding must not turn a kind-only or malformed document into a
// workflow that this release claims it can retain and project.
func TestArgvCompatStoredDecodeRefusesInvalidAndHeldShapes(t *testing.T) {
	for _, input := range []string{
		`null`,
		`{"version":2,"steps":[]}`,
		`{"version":1,"steps":[{"kind":"future"}]}`,
		`{"steps":null}`,
		`{"steps":[null]}`,
		`{"steps":[{"kind":null}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv"}]}`,
		`{"version":1,"steps":[{"key":"first","kind":"command","command":"true"},{"key":"literal","kind":"\u0061rgv"}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":null}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":[]}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":[""]}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf",null]}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf","a\u0000b"]}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["echo","hi"],"command":"echo hi"}]}`,
		`{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["echo","hi"],"prompt":"hi"}]}`,
		`{"version":1,"steps":[{"key":"cmd","kind":"command","command":"true","argv":["true"]}]}`,
		`{"version":1,"steps":[{"key":"cmd","kind":"command","command":"true","argv":null}]}`,
		`{"version":1,"steps":[{"key":"ask","kind":"prompt","prompt":"hi","argv":["true"]}]}`,
		`{"version":1,"steps":[{"key":"ask","kind":"prompt","prompt":"hi","argv":null}]}`,
	} {
		_, err := cron.DecodeWorkflow([]byte(input))
		require.Error(t, err, "DecodeWorkflow(%s)", input)
		_, err = cron.ParseWorkflow([]byte(input))
		require.Error(t, err, "ParseWorkflow(%s)", input)
	}
}

func TestArgvWorkflowExactFidelity(t *testing.T) {
	want := []string{
		"/usr/bin/env",
		"",
		"  leading and trailing  ",
		"café 🚀 日本語",
		`single'quote and "double"`,
		"$(whoami); rm -rf / | cat && echo > /tmp/x",
		"line1\nline2\r\nline3\tindented",
	}
	input := []byte(`{"version":1,"steps":[` +
		`{"key":"literal","kind":"argv","argv":["/usr/bin/env","","  leading and trailing  ","café 🚀 日本語","single'quote and \"double\"","$(whoami); rm -rf / | cat && echo > /tmp/x","line1\nline2\r\nline3\tindented"]},` +
		`{"key":"explicit-shell","kind":"argv","argv":["sh","-c","printf '%s' \"$1\"","--","val"],"after":["literal"]}` +
		`]}`)

	parsed, err := cron.ParseWorkflow(input)
	require.NoError(t, err)
	require.True(t, parsed.HasArgvSteps())
	require.Equal(t, want, parsed.Steps[0].Argv)
	require.Equal(t, []string{"sh", "-c", `printf '%s' "$1"`, "--", "val"}, parsed.Steps[1].Argv)

	decoded, err := cron.DecodeWorkflow(input)
	require.NoError(t, err)
	require.Equal(t, parsed, decoded)

	normalized, raw, err := cron.Normalize(input, cron.DecodeWorkflowRequest)
	require.NoError(t, err)
	require.Equal(t, want, normalized.Steps[0].Argv)

	redecoded, err := cron.DecodeWorkflow(raw)
	require.NoError(t, err)
	require.Equal(t, want, redecoded.Steps[0].Argv)
}

func TestArgvCompatHistoricalDecodeKeepsLegacyRules(t *testing.T) {
	// Current authoring rejects this retry count; accepted history still decodes.
	input := []byte(`{"version":1,"steps":[{"key":"legacy","kind":"command","command":"true","retries":101}]}`)
	workflow, err := cron.DecodeHistoricalWorkflow(input)
	require.NoError(t, err)
	require.Equal(t, 101, workflow.Steps[0].Retries)
	_, err = cron.DecodeHistoricalWorkflow([]byte(`{"version":1,"steps":[{"kind":"argv"}]}`))
	require.NoError(t, err)
	_, err = cron.DecodeWorkflow([]byte(`{"version":1,"steps":[{"kind":"argv"}]}`))
	require.Error(t, err)
	_, err = cron.ParseWorkflow(input)
	require.Error(t, err)
}
