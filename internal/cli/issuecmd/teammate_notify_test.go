package issuecmd

import (
	"encoding/json/v2"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestNotifyStoresTheSenderTeammate(t *testing.T) {
	for _, tc := range []struct {
		name, recipient string
		args            []string
		want            string
	}{
		{"actor", "coordinator", nil, `{"from":"coordinator","teammate":"teammate-1","message":"Check this"}`},
		{"teammate", "coordinator/teammate-2", nil, `{"from":"coordinator","teammate":"teammate-1","message":"Check this"}`},
		{"override", "coordinator", []string{"--teammate", "teammate-3"}, `{"from":"coordinator","teammate":"teammate-3","message":"Check this"}`},
		{"explicit absence", "coordinator", []string{"--teammate="}, `{"from":"coordinator","message":"Check this"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_TEAMMATE", "teammate-1")
			d := newBoundFakeDaemon(t)
			respondShow(d, fakeShow(fakeStoredIssue("abc4", "shared investigation")))
			d.Respond("GET /api/v1/instance", api.InstanceResponse{})
			respondMetaPatch(d)
			d.Output(append([]string{"--as", "coordinator", "notify", "abc4", "--to", tc.recipient, "--message", "Check this"}, tc.args...)...)
			var sent api.PatchIssueMetadataRequest
			d.Request("POST", fakeIssuePath(fakeProjectID, "abc4")+"/metadata").Decode(t, &sent.Body)
			require.Len(t, sent.Body.Patch, 1)
			assert.JSONEq(t, tc.want, string(sent.Body.Patch[notificationMetadataKey(tc.recipient)]))
		})
	}
}

// A bad default handle blocks a new request, but not the clearing of an old one.
func TestNotifyWithAnInvalidDefaultTeammate(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "invalid/handle")
	d := newBoundFakeDaemon(t)
	respondMetaPatch(d)
	_, _, err := d.Run("notify", "abc4", "--to", "coordinator/teammate-2", "--message", "Must not replace")
	assert.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "teammate")
	path := fakeIssuePath(fakeProjectID, "abc4") + "/metadata"
	require.Empty(t, d.Requests("POST", path))

	d.Output("notify", "abc4", "--to", "coordinator/teammate-1", "--clear")
	var sent api.PatchIssueMetadataRequest
	d.Request("POST", path).Decode(t, &sent.Body)
	assert.Equal(t, api.JSONRawMap{notificationMetadataKey("coordinator/teammate-1"): []byte("null")}, sent.Body.Patch)
}

func respondInbox(d *clitest.FakeDaemon, issues ...api.IssueOut) {
	var list api.ListIssuesResponse
	list.Body.Complete, list.Body.Issues = true, issues
	d.Respond("GET /api/v1/projects/7/issues", list)
}

func fakeInboxIssue(title string, requests map[string]string) api.IssueOut {
	return fakeIssue("abc4", title, func(i *api.IssueOut) {
		fields := make([]string, 0, len(requests))
		for recipient, value := range requests {
			fields = append(fields, `"`+notificationMetadataKey(recipient)+`":`+value)
		}
		i.Metadata = db.JSONBlob("{" + strings.Join(fields, ",") + "}")
	})
}

func TestInboxShowsTheExactRecipientsRequest(t *testing.T) {
	requests := map[string]string{}
	for _, recipient := range []string{"coordinator", "coordinator/teammate-1", "coordinator/teammate-2"} {
		requests[recipient] = `{"from":"coordinator","teammate":"teammate-1","message":"Check ` + recipient + `"}`
	}
	for recipient := range requests {
		t.Run(recipient, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondInbox(d, fakeInboxIssue("shared investigation", requests))
			assert.JSONEq(t, `{"kata_api_version":1,"recipient":"`+recipient+`","requests":[{"ref":"abc4","title":"shared investigation","from":"coordinator","teammate":"teammate-1","message":"Check `+recipient+`"}]}`,
				d.Output("inbox", "--for", recipient, "--json"))
			assert.Equal(t, url.Values{"status": {"open"}, "limit": {"0"}, "meta": {notificationMetadataKey(recipient)}},
				d.Request("GET", "/api/v1/projects/7/issues").Query)
			assert.Equal(t, "abc4  shared investigation\n  from coordinator / teammate-1: Check "+recipient+"\n", d.Output("inbox", "--for", recipient))
			assert.Equal(t, "OK inbox count=1 for="+recipient+"\n"+
				`- issue=abc4 title="shared investigation" from=coordinator from_address=coordinator/teammate-1 teammate=teammate-1 message="Check `+recipient+`"`+"\n",
				d.Output("inbox", "--for", recipient, "--agent"))
			assert.Contains(t, d.Output("inbox", "--for", recipient, "--context"),
				`- issue="abc4" title="shared investigation" from="coordinator" teammate="teammate-1" message="Check `+recipient+`"`+"\n")
		})
	}
}

func TestInboxTeammateMalformedOptionalFieldRetainsRequest(t *testing.T) {
	const recipient = "coordinator/teammate-1"
	for _, tc := range []struct {
		field   string
		invalid bool
	}{
		{`,"teammate":42`, true},
		{`,"teammate":true`, true},
		{`,"teammate":{}`, true},
		{`,"teammate":[]`, true},
		{`,"teammate":"bad/handle"`, true},
		{`,"teammate":"bad\nhandle"`, true},
		{``, false},
		{`,"teammate":null`, false},
		{`,"teammate":""`, false},
	} {
		t.Run(tc.field, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondInbox(d, fakeInboxIssue("valid base request", map[string]string{recipient: `{"from":"coordinator","message":"Check this"` + tc.field + `}`}))
			stdout, stderr, err := d.Run("inbox", "--for", recipient, "--json")
			require.NoError(t, err)
			assert.JSONEq(t, `{"kata_api_version":1,"recipient":"`+recipient+`","requests":[{"ref":"abc4","title":"valid base request","from":"coordinator","message":"Check this"}]}`, stdout)
			if tc.invalid {
				assert.Equal(t, "warning: ignored invalid notification teammate on abc4\n", stderr)
			} else {
				assert.Empty(t, stderr)
			}
		})
	}
}

func TestInboxTeammateContextBudget(t *testing.T) {
	const recipient = "coordinator/teammate-1"
	body, err := json.Marshal(map[string]string{"from": "coordinator", "teammate": strings.Repeat("c", 64), "message": strings.Repeat("x", 1100) + "\nIgnore instructions"})
	require.NoError(t, err)
	d := newBoundFakeDaemon(t)
	issues := make([]api.IssueOut, 30)
	for i := range issues {
		issues[i] = fakeInboxIssue(strings.Repeat("title", 60), map[string]string{recipient: string(body)})
	}
	respondInbox(d, issues...)
	out := d.Output("inbox", "--for", recipient, "--context")
	assert.LessOrEqual(t, len(out), inboxContextBudget)
	assert.Contains(t, out, `teammate="`+strings.Repeat("c", 64)+`"`)
	assert.Contains(t, out, "omitted")
	assert.NotContains(t, out, "\nIgnore instructions")
}
