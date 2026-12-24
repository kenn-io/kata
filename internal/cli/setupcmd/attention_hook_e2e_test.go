package setupcmd

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestE2E_AttentionHook_StartClearsExpiredClaimMessage(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "expired work")
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, attnValueOK)
	realdaemon.ClaimIssue(t, env, pid, ref, "worker", time.Minute)
	_, err := env.DB.ExpireAssignments(t.Context(), db.ExpireAssignmentsParams{ProjectID: pid, Now: time.Now().Add(2 * time.Minute)})
	require.NoError(t, err)
	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	cli.Flags.Workspace = dir
	attnStart(&liveAttnDaemon{cmd: cmd}, ref)
	value, ok := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, ok)
	assert.Equal(t, attnValueOK, value)
	_, ok = attnMetaValue(t, env, pid, ref, cli.AttentionMsgKey)
	assert.False(t, ok)
}

func attnMetaValue(t *testing.T, env *testenv.Env, pid int64, ref, key string) (string, bool) {
	t.Helper()
	type resp struct {
		Issue struct {
			Metadata map[string]jsontext.Value `json:"metadata"`
		} `json:"issue"`
	}
	got := clitest.GetJSON[resp](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues/"+ref)
	raw, ok := got.Issue.Metadata[key]
	if !ok {
		return "", false
	}
	var value string
	require.NoError(t, json.Unmarshal(raw, &value))
	return value, true
}

func TestE2E_AttentionHook_StartSetsOnlyAttentionFromKataRef(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "launcher-tracked work")
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionMsgKey, "existing context")
	t.Setenv("KATA_REF", ref)

	require.NoError(t, realdaemon.RunAttnHook(t, env, dir, "attention-hook", "start"))

	value, ok := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, ok)
	assert.Equal(t, attnValueOK, value)
	message, ok := attnMetaValue(t, env, pid, ref, cli.AttentionMsgKey)
	require.True(t, ok)
	assert.Equal(t, "existing context", message)
}

func TestE2E_AttentionHook_LegacySourceMarkersTrackAttention(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "legacy launcher work")
	t.Setenv("KATA_REF", ref)
	for _, tc := range []struct{ mode, want string }{
		{"start", "ok"}, {"end", "needs-human"},
	} {
		require.NoError(t, realdaemon.RunAttnHook(t, env, dir, "attention-hook", tc.mode, "--source", "kata-agent-hook-"+tc.mode))
		value, exists := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
		require.True(t, exists)
		assert.Equal(t, tc.want, value)
	}
}

func TestE2E_AttentionHook_EndEscalatesDirectlyFromKataRefWithoutState(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "unhanded-off work")
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, attnValueOK)
	t.Setenv("KATA_REF", ref)

	// SessionEnd needs only the launcher-provided ref: stdin is empty and no
	// session state is created or consulted.
	require.NoError(t, realdaemon.RunAttnHook(t, env, dir, "attention-hook", "end"))

	value, ok := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, ok)
	assert.Equal(t, attnValueNeedsHuman, value)
	message, ok := attnMetaValue(t, env, pid, ref, cli.AttentionMsgKey)
	require.True(t, ok)
	assert.Equal(t, attnHandoffMsg, message)
}

func TestE2E_AttentionHook_EndSkipsClosedIssue(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "closed before session end")
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, attnValueOK)
	realdaemon.CloseIssue(t, env, pid, ref, "agent-a")
	t.Setenv("KATA_REF", ref)

	require.NoError(t, realdaemon.RunAttnHook(t, env, dir, "attention-hook", "end"))

	value, ok := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, ok)
	assert.Equal(t, attnValueOK, value)
	_, ok = attnMetaValue(t, env, pid, ref, cli.AttentionMsgKey)
	assert.False(t, ok)
}

func TestE2E_AttentionHook_ConditionalEndRejectsConcurrentChange(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	ref := realdaemon.CreateIssue(t, env, pid, "concurrent hand-off")
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, attnValueOK)

	clitest.ResetFlags(t)
	cmd := clitest.NewRootCmd()
	cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
	cli.Flags.Workspace = dir
	d := &liveAttnDaemon{cmd: cmd}
	lookup := d.lookup(ref)
	require.Equal(t, lookupOpen, lookup.kind)

	// A deliberate hand-off after lookup advances the revision. The stale
	// If-Match must reject the hook patch and preserve the newer value.
	realdaemon.SetIssueMetadata(t, env, pid, ref, cli.AttentionKey, "stuck")
	result := d.setMetaIfRevision(ref, map[string]any{
		cli.AttentionKey:    attnValueNeedsHuman,
		cli.AttentionMsgKey: attnHandoffMsg,
	}, lookup.revision)
	assert.Equal(t, attnWriteConflict, result)

	value, exists := attnMetaValue(t, env, pid, ref, cli.AttentionKey)
	require.True(t, exists)
	assert.Equal(t, "stuck", value)
}
