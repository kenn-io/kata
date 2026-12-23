package issuecmd

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/teammate/selection"
)

func TestTeammateCLICreateMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want api.JSONRawMap
	}{
		{"inherited", nil, api.JSONRawMap{"teammate": []byte(`"reviewer-7"`)}},
		{"override", []string{"--teammate", "implementer-3"}, api.JSONRawMap{"teammate": []byte(`"implementer-3"`)}},
		{"empty", []string{"--teammate="}, nil},
		{"matching", []string{"--meta", "teammate=reviewer-7"}, api.JSONRawMap{"teammate": []byte(`"reviewer-7"`)}},
		{"explicit metadata", []string{"--teammate=", "--meta", "teammate=implementer-3"}, api.JSONRawMap{"teammate": []byte(`"implementer-3"`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_TEAMMATE", "reviewer-7")
			d := newBoundFakeDaemon(t)
			var created api.MutationResponse
			created.Body.Issue, created.Body.Changed = fakeStoredIssue("abc4", "Issue"), true
			d.Respond("POST "+fakeCreatePath, created)
			d.Output(append([]string{"--as", "coordinator", "create", "Issue"}, tc.args...)...)
			var sent api.CreateIssueRequest
			d.Request("POST", fakeCreatePath).Decode(t, &sent.Body)
			assert.Equal(t, "coordinator", sent.Body.Actor)
			assert.Nil(t, sent.Body.Owner)
			assert.Equal(t, tc.want, sent.Body.Metadata)
		})
	}
}

func TestTeammateCLICreateRejectsConflictingMetadata(t *testing.T) {
	t.Setenv("KATA_TEAMMATE", "reviewer-7")
	_, _, err := clitest.NewFakeDaemon(t).Run("--project", fakeProjectName, "create", "Issue", "--meta", "teammate=implementer-3")
	require.Contains(t, clitest.RequireCLIError(t, err, cli.ExitValidation).Message, "teammate")
}

func TestTeammateFollowupRejectsBeforePrimaryMutation(t *testing.T) {
	for _, handle := range []string{"reviewer-7", "bad/handle"} {
		t.Run(handle, func(t *testing.T) {
			t.Setenv("KATA_TEAMMATE", handle)
			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.17.0"}`))
					return
				}
				if r.URL.Path == "/api/v1/projects/resolve" {
					_, _ = w.Write([]byte(`{"project":{"id":1,"name":"example-project"}}`))
					return
				}
				if r.Method != "GET" {
					writes.Add(1)
				}
				_, _ = w.Write([]byte(`{"issue":{"id":1,"project_id":1,"short_id":"abc1"},"changed":true}`))
			}))
			t.Cleanup(server.Close)
			for _, action := range [][]string{
				{"claim", "abc1"}, {"assign", "abc1", "coordinator"}, {"unassign", "abc1"},
				{"edit", "abc1", "--title", "Updated"}, {"label", "add", "abc1", "example-label"}, {"label", "rm", "abc1", "example-label"},
				{"close", "abc1", "--done", "--message", "Implemented requested behavior and verified the focused tests.", "--test", "go test ./cmd/kata"},
				{"reopen", "abc1"}, {"move", "abc1", "target-project"},
			} {
				args := append([]string{"--project", "example-project"}, action...)
				args = append(args, "--comment", "claiming")
				_, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), server.URL), args...)
				require.Error(t, err, "%v", action)
				require.Contains(t, err.Error(), "teammate", "%v", action)
				require.Zero(t, writes.Load(), "%v", action)
			}
		})
	}
}

// respondWrites answers every write to abc4.
func respondWrites(d *clitest.FakeDaemon) {
	issue := fakeStoredIssue("abc4", "Work")
	var changed api.MutationResponse
	changed.Body.Issue, changed.Body.Changed = issue, true
	var claimed api.ClaimResponse
	claimed.Body.Issue, claimed.Body.Changed = issue, true
	var labeled api.AddLabelResponse
	labeled.Body.Issue, labeled.Body.Changed, labeled.Body.Label.Label = issue, true, "example-label"
	var edited api.EditIssueResponse
	edited.Body.Issue, edited.Body.Changed = issue, true
	for _, projectID := range []string{"7", "name:" + fakeProjectName} {
		path := "/api/v1/projects/" + projectID + "/issues/abc4"
		d.Respond("PATCH "+path, edited)
		d.Respond("POST "+path+"/labels", labeled)
		d.Respond("DELETE "+path+"/labels/example-label", changed)
		d.Respond("POST "+path+"/actions/claim", claimed)
		for _, action := range []string{"assign", "unassign", "close", "reopen"} {
			d.Respond("POST "+path+"/actions/"+action, changed)
		}
	}
}

func TestTeammateOnEveryComment(t *testing.T) {
	const (
		byRef  = "/api/v1/projects/7/issues/abc4/comments"
		byUID  = "/api/v1/projects/7/issues/01HZNQ7VFPK1XGD8R5MABCABC4/comments"
		byName = "/api/v1/projects/name:" + fakeProjectName + "/issues/abc4/comments"
	)
	const message = "Implemented requested behavior and verified the focused test suite."
	for _, tc := range []struct {
		name, teammate, path string
		args                 []string
	}{
		{"comment", "reviewer-7", byName, []string{"comment", "abc4", "--body", "check retries"}},
		{"comment without a teammate", "", byName, []string{"--teammate=", "comment", "abc4", "--body", "check retries"}},
		{"override", "implementer-3", byUID, []string{"--teammate", "implementer-3", "edit", "abc4", "--title", "Revised", "--comment", "check retries"}},
		{"claim", "reviewer-7", byRef, []string{"claim", "abc4", "--comment", "check retries"}},
		{"assign", "reviewer-7", byRef, []string{"assign", "abc4", "coordinator", "--comment", "check retries"}},
		{"unassign", "reviewer-7", byRef, []string{"unassign", "abc4", "--comment", "check retries"}},
		{"edit", "reviewer-7", byUID, []string{"edit", "abc4", "--title", "Revised", "--comment", "check retries"}},
		{"label add", "reviewer-7", byUID, []string{"label", "add", "abc4", "example-label", "--comment", "check retries"}},
		{"label rm", "reviewer-7", byRef, []string{"label", "rm", "abc4", "example-label", "--comment", "check retries"}},
		{"close", "reviewer-7", byRef, []string{"close", "abc4", "--done", "--message", message, "--test", "go test ./cmd/kata", "--comment", "check retries"}},
		{"reopen", "reviewer-7", byRef, []string{"reopen", "abc4", "--comment", "check retries"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_TEAMMATE", "reviewer-7")
			d := newBoundFakeDaemon(t)
			respondWrites(d)
			var commented api.CommentResponse
			commented.Body.Issue, commented.Body.Changed = fakeStoredIssue("abc4", "Work"), true
			d.Respond("POST "+tc.path, commented)
			d.Output(append([]string{"--as", "coordinator"}, tc.args...)...)
			sent := d.Request("POST", tc.path)
			var got api.CommentRequest
			sent.Decode(t, &got.Body)
			assert.Equal(t, "coordinator", got.Body.Actor)
			assert.Equal(t, "check retries", got.Body.Body)
			assert.Equal(t, tc.teammate, sent.Header.Get(selection.Header))
			if tc.teammate == "" {
				assert.Empty(t, got.Body.Teammate)
			} else {
				assert.Equal(t, &tc.teammate, got.Body.Teammate)
			}
		})
	}
}
