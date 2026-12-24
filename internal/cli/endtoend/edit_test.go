package endtoend

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

// TestEdit_AddsAllFourLinkDirections covers the new add flags on `kata edit`.
// One edit call attaches a parent, a blocks-out, a blocked-by, and a related
// link in a single PATCH; all four must be persisted.
func TestEdit_AddsAllFourLinkDirections(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	pid := clitest.ResolvePIDViaHTTP(t, env.URL, dir)
	subject := realdaemon.CreateIssue(t, env, pid, "subject")
	parent := realdaemon.CreateIssue(t, env, pid, "the-parent")
	blocked := realdaemon.CreateIssue(t, env, pid, "the-blocked")
	blocker := realdaemon.CreateIssue(t, env, pid, "the-blocker")
	peer := realdaemon.CreateIssue(t, env, pid, "the-peer")

	realdaemon.RunCLI(t, env, dir, "edit", subject,
		"--parent", parent,
		"--blocks", blocked,
		"--blocked-by", blocker,
		"--related", peer,
	)

	b := realdaemon.FetchIssueViaHTTP(t, env, pid, subject)
	var sawParent, sawBlocks, sawBlockedBy, sawRelated bool
	for _, l := range b.Links {
		switch l.Type {
		case "parent":
			if l.From.ShortID == subject && l.To.ShortID == parent {
				sawParent = true
			}
		case "blocks":
			switch {
			case l.From.ShortID == subject && l.To.ShortID == blocked:
				sawBlocks = true
			case l.From.ShortID == blocker && l.To.ShortID == subject:
				sawBlockedBy = true
			}
		case "related":
			if (l.From.ShortID == subject && l.To.ShortID == peer) ||
				(l.From.ShortID == peer && l.To.ShortID == subject) {
				sawRelated = true
			}
		}
	}
	assert.True(t, sawParent, "parent link missing")
	assert.True(t, sawBlocks, "blocks link missing")
	assert.True(t, sawBlockedBy, "blocked-by link missing")
	assert.True(t, sawRelated, "related link missing")
}

func TestEditAgentActualChanges(t *testing.T) {
	env, dir := realdaemon.SetupCLIEnv(t)
	ref := realdaemon.CreateIssue(t, env, clitest.ResolvePIDViaHTTP(t, env.URL, dir), "Fixture topic")
	path := filepath.Join(t.TempDir(), "report.txt")
	clitest.WriteStringFile(t, path, "New from file")
	for _, args := range [][]string{
		{"--body-file", path},
		{"--body", "From literal", "--title", "Fixture topic"},
		{"--body-file", path, "--title", "Fixture topic"},
		{"--body-stdin"},
	} {
		out, _, err := clitest.ExecuteRootCaptureWithInput(clitest.ContextWithBaseURL(t.Context(), env.URL), t, "stdin", append([]string{"--workspace", dir, "edit", ref, "--agent"}, args...)...)
		require.NoError(t, err)
		assert.Regexp(t, "(?m)^Changes: body$", out)
	}
	claim := func() { realdaemon.RunCLI(t, env, dir, "claim", ref, "--as", "builder-test", "--ttl", "2h") }
	claim()
	out := realdaemon.RunCLI(t, env, dir, "edit", ref, "--owner", "builder-test", "--agent")
	assert.Contains(t, out, "Changes: expiry\nOwner: builder-test\nAssignment-Expires-On: never")
	claim()
	out = realdaemon.RunCLI(t, env, dir, "edit", ref, "--owner", "builder-test")
	assert.Contains(t, out, "[open] assigned to builder-test (no expiry)")
	claim()
	realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "--message", "Completed the sample review with the fixture and recorded the observed output.", "--test", "test -d .")
	out = realdaemon.RunCLI(t, env, dir, "reopen", ref, "--agent")
	assert.Contains(t, out, "Owner: builder-test\nAssignment-Expires-On: never")
	realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "--message", "Completed the sample review with the fixture and recorded the observed output.", "--test", "test -d .")
	out = realdaemon.RunCLI(t, env, dir, "reopen", ref)
	assert.Contains(t, out, "[open] assigned to builder-test (no expiry)")
}

func TestEditAgentScopedOwner(t *testing.T) {
	env, issue := scopedWorkerEnv(t)
	out, err := runCloseVerification(t, env.URL, "claim", issue.ShortID, "--ttl", "30m")
	require.NoError(t, err, out)
	out, err = runCloseVerification(t, env.URL, "edit", issue.ShortID, "--owner", "worker", "--agent")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Changes: expiry\n")
	out, err = runCloseVerification(t, env.URL, "edit", issue.ShortID, "--owner", "other", "--agent")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Changes: owner\n")
}
