package commands

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// identityModeWhoamiEnv starts a daemon that requires token identity and
// exports a token whose actor is "operator".
func identityModeWhoamiEnv(t *testing.T) (*testenv.Env, string) {
	t.Helper()
	env, dir, _ := realdaemon.SetupCLIWorkspaceOptions(t,
		testenv.WithAuthToken("bootstrap-token"),
		testenv.WithRequireTokenIdentity(),
	)
	const operatorToken = "operator-bearer"
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{ //nolint:gosec // test-only bearer credential
		PlaintextToken: operatorToken,
		Actor:          "operator",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", operatorToken)
	return env, dir
}

func TestWhoamiAgentReportsDaemonActorInIdentityMode(t *testing.T) {
	env, dir := identityModeWhoamiEnv(t)
	t.Setenv("KATA_AUTHOR", "agent-a")

	out := realdaemon.RunCLI(t, env, dir, "--agent", "whoami")

	assert.Equal(t, "OK whoami actor=operator source=daemon auth=db_token client_actor=agent-a client_source=env", out)
	assert.NotContains(t, out, "operator-bearer")
}

func TestWhoamiJSONReportsDaemonActorInIdentityMode(t *testing.T) {
	env, dir := identityModeWhoamiEnv(t)

	out := realdaemon.RunCLI(t, env, dir, "--json", "whoami", "--as", "agent-a")

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "operator", got["actor"])
	assert.Equal(t, "daemon", got["source"])
	assert.Equal(t, "db_token", got["auth"])
	assert.Equal(t, "agent-a", got["client_actor"])
	assert.Equal(t, "flag", got["client_source"])
}

func TestWhoamiOmitsClientActorWhenItMatchesDaemon(t *testing.T) {
	env, dir := identityModeWhoamiEnv(t)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "whoami", "--as", "operator")

	assert.Equal(t, "OK whoami actor=operator source=daemon auth=db_token", out)
}

func TestWhoamiKeepsClientActorWithoutTokenIdentity(t *testing.T) {
	env, dir, _ := realdaemon.SetupCLIWorkspaceOptions(t)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "whoami", "--as", "agent-a")

	assert.Equal(t, "OK whoami actor=agent-a source=flag", out)
}
