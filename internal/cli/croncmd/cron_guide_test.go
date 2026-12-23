package croncmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	mcpserver "go.kenn.io/kata/internal/mcp"
)

// The CLI prints the same version-matched page MCP serves, without a daemon.
func TestCronGuideMatchesMCPWithoutDaemon(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	t.Setenv("KATA_SERVER", "http://127.0.0.1:1")
	page, err := mcpserver.CronGuide()
	require.NoError(t, err)
	mcp, ok := mcpserver.SkillMarkdown("cron")
	require.True(t, ok)
	require.True(t, strings.HasPrefix(mcp, page))

	for _, flag := range []string{"", "--agent"} {
		args := []string{"cron", "guide"}
		if flag != "" {
			args = append(args, flag)
		}
		out, diagnostics, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.NoError(t, err, diagnostics)
		require.Equal(t, page, out, flag)
	}

	out, diagnostics, err := clitest.ExecuteRootCapture(t, t.Context(), "cron", "guide", "--json")
	require.NoError(t, err, diagnostics)
	var decoded struct {
		Guide string `json:"guide"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &decoded), out)
	require.Equal(t, page, decoded.Guide)

	out, _, err = clitest.ExecuteRootCapture(t, t.Context(), "cron", "guide", "unexpected")
	require.Error(t, err)
	require.NotContains(t, out, page)
}

func TestCronGuideIsDiscoverableInHelp(t *testing.T) {
	for _, args := range [][]string{{"cron", "--help"}, {"cron", "job", "create", "--help"}, {"cron", "job", "update", "--help"}} {
		out, diagnostics, err := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.NoError(t, err, diagnostics)
		require.Contains(t, out, "kata cron guide")
	}
}
