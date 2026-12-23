package issuecmd

import (
	"encoding/json/v2"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

// wontfixMessage is the canned ≥60-char wontfix message used by the
// audit tests. Centralizing it keeps the per-test lines under 100
// chars (which the close prose alone otherwise blows past).
const wontfixMessage = "Decided not to fix; out of scope for this milestone and product direction."

// TestAuditCloses_ListsAllClosesInWindow verifies the happy path: every
// close event in the default (open) window surfaces in the JSON output
// with its reason intact.
func TestAuditCloses_ListsAllClosesInWindow(t *testing.T) {
	env, dir, pid, refOne := realdaemon.SetupWorkspaceWithIssue(t, "issue one")
	refTwo := realdaemon.CreateIssue(t, env, pid, "issue two")
	realdaemon.RunCLI(t, env, dir, "close", refOne, "--done",
		"--message", "Fixed first issue and ran the auth tests.",
		"--commit", "abc1234")
	realdaemon.RunCLI(t, env, dir, "close", refTwo, "--wontfix",
		"--message", wontfixMessage)

	out := realdaemon.RunCLI(t, env, dir, "audit", "closes", "--json")
	assert.Contains(t, out, `"issue":"`+refOne+`"`)
	assert.Contains(t, out, `"issue":"`+refTwo+`"`)
	assert.Contains(t, out, `"reason":"done"`)
	assert.Contains(t, out, `"reason":"wontfix"`)
}

const auditFederatedActor = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"

func respondAudit(d *clitest.FakeDaemon, rows ...api.AuditCloseRow) {
	var response api.AuditClosesResponse
	response.Body.Rows = append([]api.AuditCloseRow{}, rows...)
	d.Respond("GET /api/v1/audit/closes", response)
}

// People see the name of a federated actor. The agent row also carries the
// stored actor, because --actor matches only that.
func TestAuditClosesOutput(t *testing.T) {
	rows := []api.AuditCloseRow{
		{Time: "2026-01-02T03:04:05Z", Actor: auditFederatedActor, Issue: "aaa1", Reason: "done", EvidenceTypes: []string{"commit", "test"}, Message: "Fixed it.", EventID: 4},
		{Time: "2026-01-02T03:05:05Z", Actor: "worker", Issue: "bbb2", Parent: "ccc3", Reason: "done", Flags: []string{"no-evidence", "throttled"}, EventID: 5},
		{Time: "2026-01-02T03:06:05Z", Actor: "worker", Issue: "ddd4", Reason: "audit-no-change", Flags: []string{"no-evidence"}, EventID: 6},
	}
	d := newBoundFakeDaemon(t)
	respondAudit(d, rows...)

	assert.Equal(t, ""+
		"TIME                  ACTOR         ISSUE   PARENT   REASON           EVIDENCE         FLAGS\n"+
		"2026-01-02T03:04:05Z  Ana           aaa1    -        done             commit,test      \n"+
		"2026-01-02T03:05:05Z  worker        bbb2    ccc3     done                              !! no-evidence,throttled\n"+
		"2026-01-02T03:06:05Z  worker        ddd4    -        audit-no-change                   no-evidence\n",
		d.Output("audit", "closes"))
	assert.Equal(t, "OK audit count=3\n"+
		`- time=2026-01-02T03:04:05Z actor=Ana issue=aaa1 reason=done evidence=commit,test actor_filter="`+auditFederatedActor+`"`+"\n"+
		"- time=2026-01-02T03:05:05Z actor=worker issue=bbb2 parent=ccc3 reason=done flags=no-evidence,throttled actor_filter=worker\n"+
		"- time=2026-01-02T03:06:05Z actor=worker issue=ddd4 reason=audit-no-change flags=no-evidence actor_filter=worker\n",
		d.Output("--agent", "audit", "closes"))

	var got struct {
		Rows []api.AuditCloseRow `json:"rows"`
	}
	require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "audit", "closes")), &got))
	assert.Equal(t, rows, got.Rows)
}

func TestAuditClosesSendsEveryFilter(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want url.Values
	}{
		{"defaults", nil, url.Values{"project_id": {"7"}, "no_evidence": {"false"}}},
		{"all", []string{
			"--since", "2026-01-01T00:00:00Z", "--until", "2026-02-01T00:00:00Z", "--actor", auditFederatedActor,
			"--parent", "hub-project#ccc3", "--reason", "wontfix", "--no-evidence",
		}, url.Values{
			"project_id": {"7"}, "since": {"2026-01-01T00:00:00Z"}, "until": {"2026-02-01T00:00:00Z"}, "actor": {auditFederatedActor},
			"parent": {"hub-project#ccc3"}, "reason": {"wontfix"}, "no_evidence": {"true"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondAudit(d)
			assert.JSONEq(t, `{"kata_api_version":1,"rows":[]}`, d.Output(append([]string{"--json", "audit", "closes"}, tc.args...)...))
			query := d.Request("GET", "/api/v1/audit/closes").Query
			for name, values := range query {
				if values[0] == "" {
					delete(query, name) // The daemon reads an empty filter as none.
				}
			}
			assert.Equal(t, tc.want, query)
		})
	}
}
