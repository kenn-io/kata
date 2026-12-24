package issuecmd

import (
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/commentref"
)

func checkCommentIdempotencyHeader(t *testing.T, data []byte) {
	t.Helper()
	t.Setenv("KATA_TEAMMATE", "")
	d := newBoundFakeDaemon(t)
	respondComment(t, d, commentPath, "")
	args := []string{"comment", "abc4", "--body", "Evidence"}
	key := hex.EncodeToString(data[:min(len(data), 8)])
	if key != "" {
		args = append(args, "--idempotency-key", key)
	}
	d.Output(args...)
	values := d.Request(http.MethodPost, commentPath).Header.Values("Idempotency-Key")
	if key == "" {
		require.Empty(t, values, "plain comments must omit the optional idempotency header")
	} else {
		require.Equal(t, []string{key}, values)
	}
}

func FuzzCommentIdempotencyHeader(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 2})
	f.Fuzz(checkCommentIdempotencyHeader)
}

func TestPartialBacklinkEvidenceIsVisibleInHumanAndAgentOutput(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{"issue":{"uid":"finding"},"comments":[{"uid":"comment","body":"Finding","backlinks_truncated":true}]}`), &response))
	var human strings.Builder
	require.NoError(t, printCommentAnnotations(&human, response.Comments[0]))
	require.Contains(t, human.String(), "More replies may be available")
	var agent strings.Builder
	require.NoError(t, printShowAgent(&agent, response, "example-project", "show", showView{}))
	require.Contains(t, agent.String(), "backlinks_truncated=true")
}

func TestCommentTypedFlagsMutuallyExclusive(t *testing.T) {
	clitest.ResetRunEEntered(t)
	clitest.ResetFlags(t)
	_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "comment", "abc4", "--reply", "c:abc123", "--refute", "c:abc123", "-m", "body")
	require.Error(t, err)
	require.Contains(t, stderr, "reply")
	require.Contains(t, stderr, "refute")
}

func TestAgentCrossIssueThreadHandle(t *testing.T) {
	b := showResponseForCLI{}
	b.Issue.UID = "root-issue"
	b.Comments = []cliShowComment{{UID: "01BBBBBBBBBBBBBBBBBBBBBBBB", IssueUID: "other-issue", IssueShortID: "abcd", Handle: "c:bbbbbb", Author: "worker", Body: "Answer"}}
	var out strings.Builder
	require.NoError(t, printShowAgent(&out, b, "example-project", "show", showView{}))
	require.Contains(t, out.String(), "abcd:bbbbbb", "thread comment's advertised handle must resolve from shown issue")
}

// The agent output shortens an author, so it must also print the full value that
// --inbound needs.
func TestShowAgentAuthorFilterInbound(t *testing.T) {
	const actor = "Ana [member:11111111-1111-4111-8111-111111111111; enrollment:11111111-1111-4111-8111-111111111111]"
	d := newBoundFakeDaemon(t)
	path := fakeIssuePath("abc4", "")
	d.Respond("GET "+path, fakeShow(fakeIssue("abc4", "Discussion"), func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{{UID: fakeCommentUID, Author: actor, Body: "Question"}}
	}))
	d.Respond("GET /api/v1/instance", api.InstanceResponse{})
	shown := d.Output("--agent", "show", "abc4")
	require.Contains(t, shown, "author=Ana ")
	_, value, found := strings.Cut(shown, "author_filter=")
	require.True(t, found)
	value, _, _ = strings.Cut(value, "\n")
	filter, err := strconv.Unquote(value)
	require.NoError(t, err)
	d.Output("--agent", "show", "abc4", "--inbound="+filter)
	requests := d.Requests(http.MethodGet, path)
	require.Equal(t, actor, requests[len(requests)-1].Query.Get("inbound"))
}

func TestCommentTypedReplySendsItsTarget(t *testing.T) {
	for _, kind := range []string{"reply", "confirm", "refute", "supersede"} {
		t.Run(kind, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondComment(t, d, commentPath, "")
			d.Output("--as", "worker", "comment", "abc4", "--"+kind, "c:abc123", "--idempotency-key", "reply-key", "-m", "Answer")
			sent := d.Request(http.MethodPost, commentPath)
			var got, want api.CommentRequest
			sent.Decode(t, &got.Body)
			want.Body.Actor, want.Body.Body, want.Body.ReplyTo, want.Body.Kind = "worker", "Answer", "c:abc123", kind
			require.Equal(t, want.Body, got.Body)
			require.Equal(t, "reply-key", sent.Header.Get("Idempotency-Key"))
		})
	}
}

func TestShowPrintsTypedReplies(t *testing.T) {
	const answerUID = "01HZNQ7VFPK1XGD8R5MABCD4AN"
	d := newBoundFakeDaemon(t)
	path := fakeIssuePath("abc4", "")
	d.Respond("GET /api/v1/instance", api.InstanceResponse{})
	d.Respond("GET "+path, fakeShow(fakeIssue("abc4", "Finding"), func(b *api.ShowIssueResponseBody) {
		b.Comments = []api.CommentOut{
			{UID: fakeCommentUID, Author: "tester", Body: "Finding", Handle: "c:abcd4cm", Backlinks: []commentref.Link{{UID: answerUID, Handle: "c:abcd4an", Kind: "reply"}}},
			{UID: answerUID, Author: "worker", Body: "Answer", Handle: "c:abcd4an", Reply: &commentref.Link{UID: fakeCommentUID, Handle: "c:abcd4cm", Kind: "reply", Author: "tester"}},
		}
	}))
	human := d.Output("show", "abc4", "--thread", "c:abcd4cm", "--kind", "reply")
	require.Contains(t, human, "↳ reply c:abcd4cm (tester)\n")
	require.Contains(t, human, "← reply c:abcd4an\n")
	agent := d.Output("--agent", "show", "abc4", "--inbound=tester", "--kind", "reply")
	require.Contains(t, agent, "\nreply - kind=reply uid="+fakeCommentUID+" handle=c:abcd4cm author=tester")
	require.Contains(t, agent, "\nbacklink - kind=reply uid="+answerUID+" handle=c:abcd4an\n")

	requests := d.Requests(http.MethodGet, path)
	require.Len(t, requests, 2)
	require.Equal(t, []string{"c:abcd4cm", "", "reply"}, []string{requests[0].Query.Get("thread"), requests[0].Query.Get("inbound"), requests[0].Query.Get("kind")})
	require.Equal(t, []string{"", "tester", "reply"}, []string{requests[1].Query.Get("thread"), requests[1].Query.Get("inbound"), requests[1].Query.Get("kind")})
}

func TestShowInboundDefaultsToAuthenticatedActor(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "workspace-agent")
	for _, tc := range []struct {
		name, authActor string
		args            []string
		want            string
	}{
		{"token actor", "daemon-operator", []string{"--inbound"}, "daemon-operator"},
		{"no token actor", "", []string{"--inbound"}, "workspace-agent"},
		{"named author", "daemon-operator", []string{"--inbound=someone-else"}, "someone-else"},
		{"--as", "daemon-operator", []string{"--inbound", "--as", "explicit-agent"}, "explicit-agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			var instance api.InstanceResponse
			instance.Body.Auth.Actor = tc.authActor
			d.Respond("GET /api/v1/instance", instance)
			path := fakeIssuePath("abc4", "")
			d.Respond("GET "+path, fakeShow(fakeIssue("abc4", "Inbound actor")))
			d.Output(append([]string{"--json", "show", "abc4"}, tc.args...)...)
			require.Equal(t, tc.want, d.Request(http.MethodGet, path).Query.Get("inbound"))
		})
	}
}
