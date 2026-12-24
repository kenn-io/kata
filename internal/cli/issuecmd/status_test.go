package issuecmd

import (
	"encoding/json/v2"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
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

// Every output mode shows who acts, according to the daemon, and who holds the
// issue.
func TestStatusOutput(t *testing.T) {
	const instance = "01HZNQ7VFPK1XGD8R5MABCDNST"
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	expires := now.Add(30 * time.Minute)
	lease := &api.IssueClaimOut{Holder: "alice", HolderInstanceUID: instance, ClaimKind: "timed", ExpiresAt: &expires}
	for _, tc := range []struct {
		name         string
		show         func(*api.ShowIssueResponseBody)
		human, agent string // what follows the instance
		hold         string
		json         map[string]any
	}{
		{"unassigned", func(*api.ShowIssueResponseBody) {}, "", " hold=unassigned", "unassigned", nil},
		{
			"timed lease", func(b *api.ShowIssueResponseBody) { b.Lease, b.LeaseHubNow = lease, &now },
			"lease: alice from instance " + instance + " (timed)\nexpires: 2026-09-02T12:30:00Z\n",
			" hold=active holder=alice holder_instance=" + instance + " lease_kind=timed expires_at=2026-09-02T12:30:00Z", "active",
			map[string]any{"holder": "alice", "holder_instance": instance, "lease_kind": "timed", "expires_at": "2026-09-02T12:30:00Z"},
		},
		{
			// The daemon's clock decides, not the clock of this machine.
			"expired lease", func(b *api.ShowIssueResponseBody) { b.Lease, b.LeaseHubNow = lease, new(expires.Add(time.Second)) },
			"lease: alice from instance " + instance + " (timed)\nexpires: 2026-09-02T12:30:00Z\n",
			" hold=expired holder=alice holder_instance=" + instance + " lease_kind=timed expires_at=2026-09-02T12:30:00Z", "expired",
			map[string]any{"holder": "alice", "holder_instance": instance, "lease_kind": "timed", "expires_at": "2026-09-02T12:30:00Z"},
		},
		{
			"timed assignment", func(b *api.ShowIssueResponseBody) {
				b.Issue.Owner, b.Issue.AssignmentExpiresOn, b.LeaseHubNow = new("worker"), &expires, &now
			},
			"owner: worker\nassignment expires: 2026-09-02T12:30:00Z\n",
			" owner=worker assignment_expires_on=2026-09-02T12:30:00Z hold=assigned", "assigned",
			map[string]any{"owner": "worker", "assignment_expires_on": "2026-09-02T12:30:00Z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			show := fakeShow(fakeIssue("abc4", "fix login"))
			tc.show(&show.Body)
			respondShow(d, show)
			var status api.InstanceResponse
			status.Body.InstanceUID, status.Body.Auth = instance, api.AuthInfoOut{Kind: "db_token", Actor: "operator"}
			d.Respond("GET /api/v1/instance", status)

			assert.Equal(t, "example-project#abc4  [open]  hold="+tc.hold+"\nactor: operator (daemon; auth=db_token)\ninstance: "+instance+"\n"+tc.human,
				d.Output("--as", "someone-else", "status", "abc4"))
			assert.Equal(t, "OK status issue=example-project#abc4 project=example-project issue_status=open revision=1 actor=operator actor_source=daemon auth=db_token instance="+instance+tc.agent+"\n",
				d.Output("--agent", "status", "abc4"))

			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "status", "abc4")), &got))
			delete(got, "kata_api_version")
			want := map[string]any{
				"issue": "abc4", "project": "example-project", "issue_status": "open", "revision": 1.0,
				"actor": "operator", "actor_source": "daemon", "auth": "db_token", "instance": instance, "hold": tc.hold,
			}
			maps.Copy(want, tc.json)
			assert.Equal(t, want, got)
		})
	}
}
