package endtoend

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

func TestShowPeerRefsRoundTrip(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	parent := realdaemon.CreateIssue(t, env, other.ID, "Parent task")
	child := realdaemon.CreateIssue(t, env, other.ID, "Original task")
	successor := realdaemon.CreateIssue(t, env, other.ID, "Replacement task")
	realdaemon.CreateLinkViaHTTP(t, env, other.ID, child, "parent", parent)
	ref := other.Name + "#" + child
	realdaemon.RunCLI(t, env, dir, "close", ref, "--duplicate-of", other.Name+"#"+successor, "--message", "Same report as the replacement task.")

	for _, args := range [][]string{{"show", ref}, {"show", ref, "--agent"}} {
		out := realdaemon.RunCLI(t, env, dir, args...)
		for _, peer := range []struct{ prefix, id, title string }{
			{"parent: |type=parent issue=", parent, "Parent task"},
			{"duplicate of |Successor: ", successor, "Replacement task"},
		} {
			match := regexp.MustCompile("(?:" + peer.prefix + ")" + `([^[:space:]\]]+)`).FindStringSubmatch(out)
			require.Len(t, match, 2, out)
			require.Equal(t, other.Name+"#"+peer.id, match[1])
			assert.Contains(t, realdaemon.RunCLI(t, env, dir, "show", match[1]), peer.title)
		}
	}
}
