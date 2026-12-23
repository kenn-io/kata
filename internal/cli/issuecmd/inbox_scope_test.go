package issuecmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/notification"
)

func TestInboxBroadcastRetainsPointer(t *testing.T) {
	request := inboxRequest{From: "coordinator", Message: "Please inspect this comment", Re: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Broadcast: true}
	got := inboxAttentionText(request)
	if !strings.Contains(got, request.Re) {
		t.Fatalf("broadcast comment pointer absent: %s", got)
	}
}

// A later comment can make a stored handle ambiguous, so the inbox shows the
// handle that the comment has now.
func TestInboxShowsTheCurrentHandleOfAComment(t *testing.T) {
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	d := newBoundFakeDaemon(t)
	issue := fakeIssue("aaa1", "Finding", withRequest(notification.Value{From: "worker", Message: "latest: refute c:9g5fav by worker", Kind: "refute", Re: uid}))
	respondInbox(d, issue)
	respondShow(d, fakeShow(issue.Issue, func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{{UID: "01ARZ3NDEKTSV4RRFFQ60G5FAV", Handle: "c:0g5fav"}, {UID: uid, Handle: "c:69g5fav"}}
	}))
	assert.Equal(t, "aaa1  Finding\n  from worker: latest: refute c:69g5fav by worker\n", d.Output("inbox", "--for", "reviewer"))
	assert.Equal(t, uid, d.Request(http.MethodGet, fakeIssuesPath+"/aaa1").Query.Get("thread"))
}

func TestInboxRefreshFailurePreservesOtherRequests(t *testing.T) {
	for _, status := range []int{403, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/projects/resolve":
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
				case "/api/v1/projects/1/issues":
					_, _ = fmt.Fprintf(w, `{"issues":[{"project_id":1,"short_id":"abcd","title":"Finding","metadata":{"notify.cmVhZGVy":{"from":"worker","message":"latest: reply c:old by worker","kind":"reply","re":%q}}},{"project_id":1,"short_id":"efgh","title":"Other request","metadata":{"notify.cmVhZGVy":{"from":"worker","message":"Inspect another finding"}}}]}`, uid)
				default:
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"Refresh unavailable"}}`))
				}
			}))
			t.Cleanup(server.Close)
			clitest.ResetFlags(t)
			stdout, stderr, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), "--workspace", t.TempDir(), "--project", "example-project", "inbox", "--for", "reader")
			require.NoError(t, err)
			require.Contains(t, stdout, uid)
			require.Contains(t, stdout, "Inspect another finding")
			require.NotContains(t, stdout, "c:old")
			require.Contains(t, stderr, "could not refresh notification")
		})
	}
}
