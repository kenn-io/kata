package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestProjectedHoldStateDistinguishesLeaseAndAssignment(t *testing.T) {
	now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
	before := now.Add(-time.Minute)
	after := now.Add(time.Minute)
	owner := "alice"

	for _, tc := range []struct {
		name                string
		status              string
		owner               *string
		assignmentExpiresOn *time.Time
		lease               *claimForShowCLI
		pending             []pendingClaimForCLI
		want                string
	}{
		{name: "active lease", status: "open", owner: &owner, lease: &claimForShowCLI{ClaimKind: "timed", ExpiresAt: &after}, want: "active"},
		{name: "expired lease", status: "open", owner: &owner, lease: &claimForShowCLI{ClaimKind: "timed", ExpiresAt: &before}, want: "expired"},
		{name: "pending lease", status: "open", owner: &owner, pending: []pendingClaimForCLI{{Holder: "alice"}}, want: "pending"},
		{name: "assignment only", status: "open", owner: &owner, want: "assigned"},
		{name: "active timed assignment", status: "open", owner: &owner, assignmentExpiresOn: &after, want: "assigned"},
		{name: "expired timed assignment", status: "open", owner: &owner, assignmentExpiresOn: &before, want: "expired"},
		{name: "unassigned", status: "open", want: "unassigned"},
		{name: "closed", status: "closed", owner: &owner, want: "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, projectedHoldState(tc.status, tc.owner, tc.assignmentExpiresOn, tc.lease, tc.pending, now))
		})
	}
}

func TestStatusAgentReportsAuthenticatedIdentityAndAssignment(t *testing.T) {
	env, dir, pid := setupCLIWorkspaceOptions(t,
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

	out := runCLI(t, env, dir, "--agent", "status", issue.ShortID)

	assert.Contains(t, out, "OK status issue="+issue.ShortID+" project=kata issue_status=open revision=1")
	assert.Contains(t, out, "actor=operator actor_source=daemon auth=db_token")
	assert.Contains(t, out, "instance="+env.DB.InstanceUID())
	assert.Contains(t, out, "owner=operator hold=assigned")
	assert.NotContains(t, out, operatorToken)
}

func TestStatusAgentReportsActiveTimedLease(t *testing.T) {
	env, dir, _, ref := setupFederatedHubIssue(t, "report active lease")
	runCLIAs(t, env, dir, "alice", "federation", "lease", "acquire", ref, "--ttl", "30m")

	out := runCLIAs(t, env, dir, "alice", "--agent", "status", ref)

	assert.Contains(t, out, "hold=active")
	assert.Contains(t, out, "holder=alice")
	assert.Contains(t, out, "lease_kind=timed")
	assert.True(t, strings.Contains(out, "expires_at="), out)
}

func TestStatusJSONReportsDaemonActorAndHold(t *testing.T) {
	env, dir, pid := setupCLIWorkspaceOptions(t,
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
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: pid,
		Title:     "report json status",
		Author:    "operator",
	})
	require.NoError(t, err)
	t.Setenv("KATA_AUTH_TOKEN", operatorToken)

	out := runCLI(t, env, dir, "--json", "status", issue.ShortID)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "operator", got["actor"])
	assert.Equal(t, "daemon", got["actor_source"])
	assert.Equal(t, "db_token", got["auth"])
	assert.Equal(t, "unassigned", got["hold"])
	assert.NotContains(t, got, "claim")
	assert.NotContains(t, out, operatorToken)
}

func TestStatusHumanShowsLeaseExpiry(t *testing.T) {
	env, dir, _, ref := setupFederatedHubIssue(t, "report lease expiry")
	runCLIAs(t, env, dir, "alice", "federation", "lease", "acquire", ref, "--ttl", "30m")

	out := runCLIAs(t, env, dir, "alice", "status", ref)

	assert.Contains(t, out, "hold=active")
	assert.Contains(t, out, "lease: alice from instance "+env.DB.InstanceUID()+" (timed)")
	assert.Regexp(t, `(?m)^expires: \d{4}-\d{2}-\d{2}T`, out)
}

func TestStatusDisplaysTimedAssignmentExpiry(t *testing.T) {
	env, dir, pid := setupCLIWorkspace(t)
	ref := createIssue(t, env, pid, "timed assignment status")
	runCLIAs(t, env, dir, "worker", "claim", ref, "--ttl", "2m")

	human := runCLI(t, env, dir, "status", ref)
	agent := runCLI(t, env, dir, "--agent", "status", ref)

	assert.Contains(t, human, "owner: worker")
	assert.Regexp(t, `(?m)^assignment expires: \d{4}-\d{2}-\d{2}T`, human)
	assert.Regexp(t, `owner=worker assignment_expires_on=\d{4}-\d{2}-\d{2}T[^ ]* hold=assigned`, agent)
}

func TestStatusForwardedTimedClaimActor(t *testing.T) {
	// The issue's current project, not the workspace that supplied the old ref,
	// determines which enrollment will forward the claim.
	env, dir, project, _, ref := historicalOutputFixture(t)
	binding := db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: fastFailCLIHubURL(t),
		HubProjectID: 42, HubProjectUID: project.UID, Actor: "alice", Enabled: true,
	}
	_, err := env.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	assert.NotContains(t, runCLIAs(t, env, dir, "bob", "status", ref, "--agent"), "timed_claim_actor")

	binding.PushEnabled = true
	_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	human := runCLIAs(t, env, dir, "bob", "status", ref)
	assert.Contains(t, human, "actor: bob (flag; auth=none)")
	assert.Contains(t, human, "timed claim actor: alice")
	agent := runCLIAs(t, env, dir, "bob", "status", ref, "--agent")
	assert.Contains(t, agent, "actor=bob actor_source=flag auth=none")
	assert.Contains(t, agent, "timed_claim_actor=alice")
	assert.Contains(t, agent, "hold=unassigned")

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(runCLIAs(t, env, dir, "bob", "status", ref, "--json")), &got))
	assert.Equal(t, "bob", got["actor"])
	assert.Equal(t, "alice", got["timed_claim_actor"])
	assert.NotContains(t, runCLIAs(t, env, dir, "alice", "status", ref, "--agent"), "timed_claim_actor")

	env.URL = interceptingProxy(t, env, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects/"+itoa(project.ID)+"/federation/status" {
			return false
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	})
	restricted := runCLIAs(t, env, dir, "bob", "status", ref, "--agent")
	assert.Contains(t, restricted, "actor=bob actor_source=flag auth=none")
	assert.Contains(t, restricted, "hold=unassigned")
	assert.NotContains(t, restricted, "timed_claim_actor")
}

func TestStatusDirectHubTimedClaimActor(t *testing.T) {
	env, dir, _, ref := setupFederatedHubIssue(t, "direct hub claim")
	runCLIAs(t, env, dir, "bob", "claim", ref, "--ttl", "2h")
	direct := runCLIAs(t, env, dir, "bob", "status", ref, "--agent")
	assert.Contains(t, direct, "actor=bob actor_source=flag")
	assert.Contains(t, direct, "owner=bob")
	assert.NotContains(t, direct, "timed_claim_actor")
}
