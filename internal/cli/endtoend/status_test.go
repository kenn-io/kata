package endtoend

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestStatusAgentReportsAuthenticatedIdentityAndAssignment(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspaceOptions(t,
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
	owner := "operator"
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid,
		Title:     "report assignment",
		Author:    "operator",
		Owner:     &owner,
	})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", operatorToken)

	out := realdaemon.RunCLI(t, env, dir, "--agent", "status", issue.ShortID)

	assert.Contains(t, out, "OK status issue=kata#"+issue.ShortID+" project=kata issue_status=open revision=1")
	assert.Contains(t, out, "actor=operator actor_source=daemon auth=db_token")
	assert.Contains(t, out, "instance="+env.DB.InstanceUID())
	assert.Contains(t, out, "owner=operator hold=assigned")
	assert.NotContains(t, out, operatorToken)
}
