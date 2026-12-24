package issuecmd

import (
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func respondLabels(d *clitest.FakeDaemon) {
	issue := fakeIssue("aaa1", "labeled issue").Issue
	var added api.AddLabelResponse
	added.Body.Issue, added.Body.Label, added.Body.Event, added.Body.Changed = issue, db.IssueLabel{Label: "needs-review"}, fakeEvent(issue), true
	d.Respond("POST /api/v1/projects/{project}/issues/aaa1/labels", added)
	var removed api.MutationResponse
	removed.Body.Issue, removed.Body.Event, removed.Body.Changed = issue, fakeEvent(issue), true
	d.Respond("DELETE "+fakeIssuesPath+"/aaa1/labels/needs-review", removed)
	d.Respond("POST "+fakeIssuesPath+"/{ref}/comments", api.CommentResponse{})
}

func TestLabelAgentOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	respondLabels(d)
	output := func(action string) string {
		return "OK label aaa1 changed=true\nIssue: aaa1 \"labeled issue\"\nStatus: open\nLabel: needs-review\nAction: " + action + "\n"
	}

	assert.Equal(t, output("added"), d.Output("--as", "worker", "--agent", "label", "add", "aaa1", "needs-review"))
	var body api.AddLabelRequest
	d.Request(http.MethodPost, "/api/v1/projects/name:example-project/issues/aaa1/labels").Decode(t, &body.Body)
	assert.Equal(t, "worker", body.Body.Actor)
	assert.Equal(t, "needs-review", body.Body.Label)

	assert.Equal(t, output("removed"), d.Output("--as", "worker", "--agent", "label", "rm", "aaa1", "needs-review"))
	assert.Equal(t, url.Values{"actor": {"worker"}}, d.Request(http.MethodDelete, fakeIssuesPath+"/aaa1/labels/needs-review").Query)
}

func TestLabelsListAgentOutput(t *testing.T) {
	d := newBoundFakeDaemon(t)
	var response api.LabelsListResponse
	response.Body.Labels = []db.LabelCount{{Label: "bug", Count: 2}, {Label: "safari", Count: 1}}
	d.Respond("GET "+fakeProjectPath+"/labels", response)
	assert.Equal(t, "OK labels count=2\n- label=bug count=2\n- label=safari count=1\n", d.Output("--agent", "labels"))
}

// An empty label would end the request path early, and the daemon would answer
// with a page that says nothing about labels.
func TestLabelRejectsEmptyLabelBeforeAnyRequest(t *testing.T) {
	for _, args := range [][]string{{"label", "add", "aaa1", ""}, {"label", "rm", "aaa1", "  "}} {
		_, _, err := clitest.NewFakeDaemon(t).Run(args...)
		assert.Equal(t, "label must not be empty", clitest.RequireCLIError(t, err, cli.ExitValidation).Message)
	}
}

func TestLabelAppendsComment(t *testing.T) {
	for _, action := range []string{"add", "rm"} {
		t.Run(action, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondLabels(d)
			d.Output("--as", "worker", "label", action, "aaa1", "needs-review", "--comment", "intermittent in CI")

			var comments []clitest.APIRequest
			for _, ref := range []string{"aaa1", fakeIssue("aaa1", "").UID} {
				comments = append(comments, d.Requests(http.MethodPost, fakeIssuesPath+"/"+ref+"/comments")...)
			}
			if assert.Len(t, comments, 1) {
				var body api.CommentRequest
				comments[0].Decode(t, &body.Body)
				assert.Equal(t, "worker", body.Body.Actor)
				assert.Equal(t, "intermittent in CI", body.Body.Body)
			}
		})
	}
}

// TestCreate_RejectsWhitespaceLabel covers the create --label case from
// hammer #8. Pflag's StringSliceVar drops a literal empty argument (""),
// but a whitespace-only label like "   " makes it through and used to be
// silently dropped by the daemon. Reject client-side instead.
func TestCreate_RejectsWhitespaceLabel(t *testing.T) {
	clitest.ResetFlags(t)
	_, _, err := clitest.ExecuteRootCapture(t, t.Context(), "create", "title", "--label", "   ")
	ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
	assert.Contains(t, ce.Message, "label must not be empty")
}

func TestEmptyIssueFilters(t *testing.T) {
	for _, command := range [][]string{{"list"}, {"ready"}, {"next"}, {"search", "candidate"}} {
		flags := []string{"--label", "--no-label"}
		if command[0] != "search" {
			flags = append(flags, "--owner")
		}
		for _, flag := range flags {
			t.Run(command[0]+"/"+flag, func(t *testing.T) {
				_, _, err := newBoundFakeDaemon(t).Run(append(slices.Clone(command), flag, "")...)
				got := clitest.RequireCLIError(t, err, cli.ExitValidation)
				assert.Contains(t, got.Message, flag)
			})
		}
	}
}

func TestLabelFilters(t *testing.T) {
	for _, command := range [][]string{{"list"}, {"ready"}, {"next"}, {"search", "candidate"}} {
		t.Run(command[0], func(t *testing.T) {
			sent := func(flags ...string) url.Values {
				t.Helper()
				d := newBoundFakeDaemon(t)
				var query url.Values
				for _, path := range []string{listPath, "/api/v1/issues", fakeProjectPath + "/ready", fakeProjectPath + "/search"} {
					d.Handle("GET "+path, func(w http.ResponseWriter, r *http.Request) {
						if query == nil { // An empty list asks for the closed issues too.
							query = r.URL.Query()
						}
						clitest.WriteJSON(w, http.StatusOK, map[string]any{"complete": true, "issues": []any{}, "results": []any{}})
					})
				}
				d.Output(append(slices.Clone(command), flags...)...)
				return query
			}
			assert.Equal(t, []string{"hold"}, sent("--label", `"hold"`)["label"])
			assert.Contains(t, sent("--label", "", "--label", " HOLD ")["label"], "hold")
			assert.ElementsMatch(t, []string{"parked", "hold"}, sent("--no-label", "parked, hold")["exclude_label"])
			for _, value := range []string{"bug, on hold", "bug, ", "\u212A", "hold,"} {
				for _, flag := range []string{"--label", "--no-label"} {
					_, _, err := newBoundFakeDaemon(t).Run(append(slices.Clone(command), flag, value, "--json")...)
					got := clitest.RequireCLIError(t, err, cli.ExitValidation)
					assert.Equal(t, db.InvalidLabelMessage, got.Message)
					assert.Equal(t, "validation", got.Code)
				}
			}
		})
	}
}
