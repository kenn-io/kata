package issuecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

const (
	inboxReviewerKey = "notify.cmV2aWV3ZXI" // "reviewer" in the key encoding
	federatedSender  = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	notificationPath = fakeIssuesPath + "/aaa1/notifications"
)

// withRequest puts a request for "reviewer" on an issue.
func withRequest(value notification.Value) func(*api.IssueOut) {
	return func(i *api.IssueOut) {
		raw, err := json.Marshal(value)
		if err != nil {
			panic(err)
		}
		withRawRequest(string(raw))(i)
	}
}

func withRawRequest(raw string) func(*api.IssueOut) {
	return func(i *api.IssueOut) { i.Metadata = db.JSONBlob(`{"` + inboxReviewerKey + `":` + raw + `}`) }
}

func inProject(id int64, name string) func(*api.IssueOut) {
	return func(i *api.IssueOut) { i.ProjectID, i.QualifiedID = id, name+"#"+i.ShortID }
}

// respondInbox gives the project list the issues of the bound project and the
// global list all of them.
func respondInbox(d *clitest.FakeDaemon, issues ...api.IssueOut) {
	var scoped api.ListIssuesResponse
	var global api.ListAllIssuesResponse
	scoped.Body.Issues, global.Body.Issues = []api.IssueOut{}, []api.ListGlobalIssueOut{}
	for _, issue := range issues {
		if issue.ProjectID == fakeProjectID {
			scoped.Body.Issues = append(scoped.Body.Issues, issue)
		}
		name := issue.QualifiedID[:len(issue.QualifiedID)-len(issue.ShortID)-1]
		global.Body.Issues = append(global.Body.Issues, api.ListGlobalIssueOut{IssueOut: issue, ProjectName: name})
	}
	d.Respond("GET "+fakeIssuesPath, scoped)
	d.Respond("GET /api/v1/issues", global)
}

// requireInboxQueries checks that every read of the list asked for all open
// issues with the key. The daemon stops at a page unless limit is zero.
func requireInboxQueries(t *testing.T, d *clitest.FakeDaemon, path, key string) {
	t.Helper()
	requests := d.Requests(http.MethodGet, path)
	require.NotEmpty(t, requests)
	for _, request := range requests {
		assert.Equal(t, url.Values{"meta": {key}, "status": {"open"}, "limit": {"0"}}, request.Query)
	}
}

func inboxJSON(t *testing.T, out string) inboxOutput {
	t.Helper()
	var got inboxOutput
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	return got
}

// notifiedIssue is the issue that a notify command changes.
func notifiedIssue(metadata string) db.Issue {
	issue := fakeIssue("aaa1", "review the callback").Issue
	issue.Metadata = db.JSONBlob(metadata)
	return issue
}

// newNotifyDaemon answers what notify asks on its plain path.
func newNotifyDaemon(t *testing.T, issue db.Issue) *clitest.FakeDaemon {
	t.Helper()
	d := newBoundFakeDaemon(t)
	respondShow(d, fakeShow(issue))
	d.Respond("GET /api/v1/instance", api.InstanceResponse{})
	respondMetadataPatch(d, issue)
	return d
}

func respondNotify(d *clitest.FakeDaemon, issue db.Issue, changed bool, recipients ...string) {
	var response api.NotifyIssueResponse
	response.Body.Issue, response.Body.Event, response.Body.Changed, response.Body.Recipients = issue, fakeEvent(issue), changed, recipients
	d.Respond("POST /api/v1/projects/{project}/issues/aaa1/notifications", response)
}

// notifyRequest returns the only request that a command sent to the
// notifications route.
func notifyRequest(t *testing.T, d *clitest.FakeDaemon) api.NotifyIssueRequest {
	t.Helper()
	var request api.NotifyIssueRequest
	d.Request(http.MethodPost, notificationPath).Decode(t, &request.Body)
	return request
}

// requireSlotPatch checks that a command changed only the slot of one
// recipient. The other slots and the state of the issue may change at the same
// time, so the command must not send them or ask for a revision.
func requireSlotPatch(t *testing.T, d *clitest.FakeDaemon, key, want string) api.PatchIssueMetadataRequest {
	t.Helper()
	request, patch := metadataPatch(t, d, "aaa1")
	assert.Empty(t, request.Header.Get("If-Match"))
	require.Len(t, patch.Body.Patch, 1)
	require.Contains(t, patch.Body.Patch, key)
	assert.JSONEq(t, want, string(jsontext.Value(patch.Body.Patch[key])))
	return patch
}
