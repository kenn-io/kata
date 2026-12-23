package issuecmd

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
)

func fakeDigest(projectID int64, issues ...api.DigestIssueActions) api.DigestResponse {
	var digest api.DigestResponse
	digest.Body.Since, digest.Body.Until = fakeTime.Add(-time.Hour), fakeTime
	digest.Body.ProjectID, digest.Body.EventCount = projectID, 3
	digest.Body.Totals = api.DigestTotals{Created: 2, Closed: 1}
	digest.Body.Actors = []api.DigestActorEntry{{Actor: "tester", Totals: digest.Body.Totals, Issues: issues}}
	return digest
}

var (
	fakeDigestIssue = api.DigestIssueActions{ProjectID: fakeProjectID, ProjectName: fakeProjectName, IssueUID: fakeUID("abc4"), IssueShortID: "abc4", Actions: []string{"created", "closed:done"}}
	fakeDigestOther = api.DigestIssueActions{ProjectID: fakeTargetID, ProjectName: fakeTargetName, IssueUID: fakeUID("def5"), IssueShortID: "def5", Actions: []string{"created"}}
)

const fakeDigestHeader = "digest 2026-05-24T11:00:00Z → 2026-05-24T12:00:00Z  (3 events)\n" +
	"  totals: created=2 closed=1 reopened=0 commented=0 unblocked=0\n" +
	"\ntester — created=2 closed=1 reopened=0 commented=0 unblocked=0\n"

// Global reads work in a folder without a project, and name each project.
func TestDigestAll(t *testing.T) {
	d := newFakeDaemon(t)
	d.Respond("GET /api/v1/digest", fakeDigest(0, fakeDigestIssue, fakeDigestOther))
	assert.Equal(t, fakeDigestHeader+"  example-project#abc4 created, closed:done\n  target-project#def5 created\n",
		d.Output("digest", "--all", "--since", "2026-05-24T11:00:00Z", "--until", "2026-05-24T12:00:00Z", "--actor", "tester", "--actor", "worker"))
	sent := d.Request("GET", "/api/v1/digest").Query
	assert.Equal(t, "2026-05-24T11:00:00Z", sent.Get("since"))
	assert.Equal(t, "2026-05-24T12:00:00Z", sent.Get("until"))
	assert.Equal(t, []string{"tester", "worker"}, sent["actor"])
}

func TestDigest_HumanRender(t *testing.T) {
	f := realdaemon.NewFixture(t)
	first := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "first")
	second := realdaemon.CreateIssueViaHTTP(t, f.Env, f.Dir, "second")

	require.NoError(t, f.Execute("digest", "--since", "1h"))
	out := f.Buf.String()
	assert.Contains(t, out, "digest ")
	assert.Contains(t, out, "created=2")
	// Each issue should appear by its short_id (not a numeric ref).
	assert.Contains(t, out, first)
	assert.Contains(t, out, second)
	assert.Contains(t, out, "created")
}

func TestDigestProjectOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET /api/v1/projects/7/digest", fakeDigest(fakeProjectID, fakeDigestIssue))
	assert.Equal(t, fakeDigestHeader+"  abc4           created, closed:done\n", d.Output("digest", "--since", "1h"))
	assert.Equal(t, "OK digest count=1 events=3 since=2026-05-24T11:00:00Z until=2026-05-24T12:00:00Z\n"+
		`- actor=tester issue=abc4 actions=created,closed:done project=example-project actor_filters="[\"tester\"]"`+"\n",
		d.Output("--agent", "digest", "--since", "1h"))
	var got struct {
		Actors []api.DigestActorEntry `json:"actors"`
	}
	require.NoError(t, json.Unmarshal([]byte(d.Output("--json", "digest", "--since", "1h")), &got))
	assert.Equal(t, fakeDigest(fakeProjectID, fakeDigestIssue).Body.Actors, got.Actors)
}

func TestDigestRejectsBadArgumentsBeforeAnyRequest(t *testing.T) {
	for _, tc := range []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"digest", "--all", "--project-id", "1", "--since", "1h"}, cli.ExitUsage, "--all and --project-id are mutually exclusive"},
		{[]string{"--project", "example-project", "digest", "--all", "--since", "1h"}, cli.ExitUsage, "--project cannot be combined with --all or --project-id"},
		{[]string{"digest", "--since", "blarg"}, cli.ExitValidation, "invalid time spec"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			_, _, err := clitest.NewFakeDaemon(t).Run(tc.args...)
			assert.Contains(t, clitest.RequireCLIError(t, err, tc.exit).Message, tc.want)
		})
	}
}

func TestDigestFederatedAuthors(t *testing.T) {
	const actor = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	body := []byte(`{"since":"2026-08-11T00:00:00Z","until":"2026-08-12T00:00:00Z","actors":[{"actor":"` + actor + `","totals":{"created":1},"issues":[{"issue_uid":"issue-one","issue_short_id":"one","actions":["created"]}]},{"actor":"Ana","totals":{"created":2},"issues":[{"issue_uid":"issue-two","issue_short_id":"two","actions":["created"]}]}]}`)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, printDigestHuman(cmd, body))
	assert.NotContains(t, out.String(), "member:")
	out.Reset()
	require.NoError(t, printDigestAgent(cmd, body))
	assert.Contains(t, out.String(), `actor_filters="[\"`+actor+`\",\"Ana\"]"`)
}
