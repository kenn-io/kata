package endtoend

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

// The change is saved but its --comment fails. The suggested retry must reach
// the same issue from a folder of another project, also after a move.
func TestFollowupCommentRetryReachesTheIssueFromAnotherProject(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspace(t)
	other, _ := realdaemon.InitLocalBoundWorkspace(t, env, "other")
	proxy := interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/comments") {
			return false
		}
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return true
	})
	for _, command := range [][]string{
		{"assign", "REF", "alex"},
		{"claim", "REF"},
		{"label", "rm", "REF", "later"},
		{"close", "REF", "--wontfix", "--message", "The supplier stopped selling these parts, so nobody will order them again."},
		{"move", "REF", "other"},
	} {
		t.Run(command[0], func(t *testing.T) {
			issue := realdaemon.CreateIssueViaHTTPFull(t, env, dir, "Order parts to "+command[0])
			if command[0] == "label" {
				realdaemon.RunCLI(t, env, dir, "label", "add", issue.ShortID, "later")
			}
			args := slices.Clone(command)
			args[slices.Index(args, "REF")] = issue.ShortID
			_, _, err := runCLIAgainst(t, proxy, dir, append(args, "--comment", "follow-up")...)
			require.Error(t, err)
			_, retry, ok := strings.Cut(err.Error(), "retry with: ")
			require.True(t, ok, err)
			retry, _, _ = strings.Cut(retry, ")")
			// Only the workspace path can be quoted, and a test path has no spaces.
			retried := strings.Fields(strings.NewReplacer("...", "follow-up", "'", "").Replace(retry))[1:]

			realdaemon.RunCLI(t, env, other, retried...)
			assert.Contains(t, realdaemon.RunCLI(t, env, other, "--agent", "show", issue.UID, "--project", retryProject(t, retried)), "follow-up")
		})
	}
}

func retryProject(t *testing.T, args []string) string {
	t.Helper()
	for i, arg := range args {
		if arg == "--project" {
			return args[i+1]
		}
	}
	require.Fail(t, "the retry names no project", "%q", args)
	return ""
}
