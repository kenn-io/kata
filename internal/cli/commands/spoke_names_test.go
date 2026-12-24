package commands

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
)

func TestFederationSpokeNamesCLI(t *testing.T) {
	env, dir, _ := clitest.SetupCLIWorkspace(t)
	clitest.RunCLI(t, env, dir, "federation", "enable")
	uid := env.DB.InstanceUID()
	clitest.RunCLI(t, env, dir, "federation", "enroll", "--spoke-instance", uid, "--spoke-name", "laptop", "--hub-url", env.URL, "--actor", "member")
	require.Contains(t, clitest.RunCLI(t, env, dir, "federation", "enrollments", "list"), uid+" (laptop)")
	clitest.RunCLI(t, env, dir, "federation", "enrollments", "name", uid, "build-box")
	out := clitest.RunCLI(t, env, dir, "--json", "federation", "enrollments", "list")
	var list struct {
		Enrollments []map[string]any `json:"enrollments"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &list))
	require.Equal(t, "build-box", list.Enrollments[0]["spoke_name"])
	clitest.RunCLI(t, env, dir, "federation", "enrollments", "name", uid, "--clear")
	require.NotContains(t, clitest.RunCLI(t, env, dir, "federation", "enrollments", "list"), "build-box")
}
