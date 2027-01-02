package issueapi_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

type successorProbe struct {
	ShortID   string `json:"short_id"`
	Successor *struct {
		ShortID     string `json:"short_id"`
		QualifiedID string `json:"qualified_id"`
	} `json:"successor"`
}

func TestFullAccessTokenReadsCrossProjectSuccessor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	other, err := env.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	old := testfix.CreateIssue(t, env.DB, project.ID, "Zebrafish ledger", nil)
	replacement := testfix.CreateIssue(t, env.DB, other.ID, "Replacement plan", nil)
	daemontest.NewScopedTokens(t, env, project, old)
	_, _, changed, err := env.DB.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
		"Replaced by a plan in another project.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	require.True(t, changed)

	coordinator := map[string]string{"Authorization": "Bearer coordinator-token"}
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10)
	get := func(path string) []byte {
		t.Helper()
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, base+path, nil, coordinator)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		return body
	}
	want := "other-project#" + replacement.ShortID

	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID), &show))
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, want, show.Issue.Successor.QualifiedID)

	var list struct {
		Issues []successorProbe `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(get("/issues?status=closed"), &list))
	require.Len(t, list.Issues, 1)
	require.NotNil(t, list.Issues[0].Successor)
	require.Equal(t, want, list.Issues[0].Successor.QualifiedID)

	var search struct {
		Results []successorProbe `json:"results"`
	}
	require.NoError(t, json.Unmarshal(get("/search?q="+url.QueryEscape("zebrafish")), &search))
	require.Len(t, search.Results, 1)
	require.NotNil(t, search.Results[0].Successor)
	require.Equal(t, want, search.Results[0].Successor.QualifiedID)
}

// A close can name an issue in another project by its qualified ref or its ULID.
func TestCloseNamesSuccessorInAnotherProject(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	replacement := daemontest.MakeIssue(t, env, daemontest.MakeProject(t, env, "", "other-project"), "Canonical plan")
	want := "other-project#" + replacement.ShortID

	for _, tc := range []struct{ evidence, reason, ref string }{
		{"superseded-by", "superseded", want},
		{"duplicate-of", "duplicate", replacement.UID},
	} {
		t.Run(tc.evidence, func(t *testing.T) {
			old := daemontest.MakeIssue(t, env, pid, "Old plan "+tc.reason)
			resp, body := closeIssueWithEvidence(t, env, pid, old.ID, "tester", tc.reason,
				"Continued in the canonical plan in the other project.", []map[string]any{{"type": tc.evidence, "issue_ref": tc.ref}})
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

			var show struct {
				Issue successorProbe `json:"issue"`
			}
			daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues/"+old.ShortID, &show)
			require.NotNil(t, show.Issue.Successor)
			require.Equal(t, want, show.Issue.Successor.QualifiedID)
		})
	}
}

// A successor that later moves to another project is named by its new qualified ref.
func TestClosedIssueNamesSuccessorAfterItMoves(t *testing.T) {
	env := testenv.New(t)
	pid := daemontest.MakeProject(t, env, "", "example-project")
	target, err := env.DB.ProjectByID(t.Context(), daemontest.MakeProject(t, env, "", "other-project"))
	require.NoError(t, err)
	old := daemontest.MakeIssue(t, env, pid, "Old plan")
	replacement := daemontest.MakeIssue(t, env, pid, "Canonical plan")
	resp, body := closeIssueWithEvidence(t, env, pid, old.ID, "tester", "superseded",
		"Continued in the canonical plan.", []map[string]any{{"type": "superseded-by", "issue_ref": replacement.ShortID}})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	resp, body = daemontest.EnvDoRaw(t, env, http.MethodPost, daemontest.IssuePathRef(pid, replacement.ShortID, "actions/move"),
		map[string]any{"actor": "tester", "to_project_uid": target.UID}, map[string]string{"If-Match": `"rev-1"`})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var moved struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(body, &moved))

	var show struct {
		Issue successorProbe `json:"issue"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(pid)+"/issues/"+old.ShortID, &show)
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, "other-project#"+moved.Issue.ShortID, show.Issue.Successor.QualifiedID)
}

func TestClosedIssueReadsCarrySuccessor(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	old := testfix.CreateIssue(t, env.DB, project.ID, "Zebrafish ledger", nil)
	replacement := testfix.CreateIssue(t, env.DB, project.ID, "Replacement plan", nil)
	finished := testfix.CreateIssue(t, env.DB, project.ID, "Zebrafish finished", nil)
	daemontest.NewScopedTokens(t, env, project, old)
	_, _, changed, err := env.DB.CloseIssueWithEvents(t.Context(), old.ID, "superseded", "tester",
		"Replaced by a newer plan.", []db.Evidence{{Type: "superseded-by", IssueRef: replacement.UID}})
	require.NoError(t, err)
	require.True(t, changed)
	_, _, changed, err = env.DB.CloseIssueWithEvents(t.Context(), finished.ID, "done", "tester",
		"All work landed.", []db.Evidence{{Type: "reviewed-paths", Paths: []string{"a.go"}}})
	require.NoError(t, err)
	require.True(t, changed)

	coordinator := map[string]string{"Authorization": "Bearer coordinator-token"}
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10)
	get := func(path string, headers map[string]string) []byte {
		t.Helper()
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodGet, base+path, nil, headers)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		return body
	}

	var show struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID, coordinator), &show))
	require.NotNil(t, show.Issue.Successor)
	require.Equal(t, replacement.ShortID, show.Issue.Successor.ShortID)
	require.Equal(t, "example-project#"+replacement.ShortID, show.Issue.Successor.QualifiedID)

	var list struct {
		Issues []struct {
			ShortID string `json:"short_id"`
			successorProbe
		} `json:"issues"`
	}
	require.NoError(t, json.Unmarshal(get("/issues?status=closed", coordinator), &list))
	successors := map[string]string{}
	for _, row := range list.Issues {
		if row.Successor != nil {
			successors[row.ShortID] = row.Successor.ShortID
		}
	}
	require.Equal(t, map[string]string{old.ShortID: replacement.ShortID}, successors)

	var search struct {
		Results []struct {
			Issue struct {
				ShortID string `json:"short_id"`
			} `json:"issue"`
			successorProbe
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(get("/search?q="+url.QueryEscape("zebrafish"), coordinator), &search))
	successors = map[string]string{}
	for _, hit := range search.Results {
		if hit.Successor != nil {
			successors[hit.Issue.ShortID] = hit.Successor.ShortID
		}
	}
	require.Len(t, search.Results, 2)
	require.Equal(t, map[string]string{old.ShortID: replacement.ShortID}, successors,
		"a done close has no successor")

	var scoped struct {
		Issue successorProbe `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(get("/issues/"+old.ShortID, map[string]string{"Authorization": "Bearer worker-token"}), &scoped))
	require.Nil(t, scoped.Issue.Successor, "an issue-scoped caller never sees successor evidence")
}

func TestCloseUnblocked(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"closed replacement", false}, {"open blocker", false}, {"replacement blocks", false},
		{"direct prerequisite", true},
		{"closed dependent", false}, {"replacement dependent", false}, {"closed blocker", true}, {"archived blocker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			ctx := t.Context()
			p, err := env.DB.CreateProject(ctx, "example-project")
			require.NoError(t, err)
			old := testfix.CreateIssue(t, env.DB, p.ID, "Compile", nil)
			next := testfix.CreateIssue(t, env.DB, p.ID, "Revise", nil)
			dep := testfix.CreateIssue(t, env.DB, p.ID, "Publish", nil)
			if tc.name == "replacement dependent" {
				dep = next
			}
			block := func(id, target int64) {
				t.Helper()
				_, err := env.DB.CreateLink(ctx, db.CreateLinkParams{FromIssueID: id, ToIssueID: target, Type: "blocks", Author: "tester"})
				require.NoError(t, err)
			}
			closeIssue := func(id int64) {
				t.Helper()
				_, _, _, err := env.DB.CloseIssueWithEvents(ctx, id, "done", "tester", "Completed work.", nil)
				require.NoError(t, err)
			}
			block(old.ID, dep.ID)
			reason, evidence := "duplicate", "duplicate-of"
			switch tc.name {
			case "closed replacement":
				closeIssue(next.ID)
			case "closed dependent":
				closeIssue(dep.ID)
			case "direct prerequisite":
				block(dep.ID, next.ID)
			case "replacement blocks":
				block(next.ID, dep.ID)
			case "open blocker", "closed blocker", "archived blocker":
				other, err := env.DB.CreateProject(ctx, "other-project")
				require.NoError(t, err)
				b := testfix.CreateIssue(t, env.DB, other.ID, "Review", nil)
				block(b.ID, dep.ID)
				if tc.name == "closed blocker" {
					closeIssue(b.ID)
					reason, evidence = "superseded", "superseded-by"
				}
				if tc.name == "archived blocker" {
					_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: other.ID, Actor: "tester", Force: true})
					require.NoError(t, err)
				}
			}
			path := "/api/v1/projects/" + strconv.FormatInt(p.ID, 10) + "/issues/" + old.ShortID + "/actions/close"
			resp, data := daemontest.EnvDoRaw(t, env, http.MethodPost, path, map[string]any{"dry_run": tc.name == "direct prerequisite", "actor": "tester", "reason": reason, "message": "Track the corrected import instead.", "evidence": []map[string]string{{"type": evidence, "issue_ref": next.ShortID}}}, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(data))
			var result struct {
				Successor *successorProbe
				Unblocked []successorProbe
			}
			require.NoError(t, json.Unmarshal(data, &result))
			if tc.want {
				require.NotNil(t, result.Successor)
				require.Equal(t, next.ShortID, result.Successor.ShortID)
				require.Len(t, result.Unblocked, 1)
				require.Equal(t, dep.ShortID, result.Unblocked[0].ShortID)
			} else {
				require.Nil(t, result.Successor)
				require.Nil(t, result.Unblocked)
			}
		})
	}
}

func TestCloseSuccessorLoop(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example")
	require.NoError(t, err)
	a := testfix.CreateIssue(t, env.DB, project.ID, "First plan", nil)
	b := testfix.CreateIssue(t, env.DB, project.ID, "Second plan", nil)
	c := testfix.CreateIssue(t, env.DB, project.ID, "Third plan", nil)
	base := "/api/v1/projects/" + strconv.FormatInt(project.ID, 10) + "/issues/"
	closeTo := func(from, to db.Issue, reason, kind string, dry bool, status int) string {
		t.Helper()
		resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, base+from.ShortID+"/actions/close", map[string]any{
			"actor": "tester", "reason": reason, "message": "Continue work in the designated replacement issue.", "dry_run": dry,
			"evidence": []map[string]string{{"type": kind, "issue_ref": to.ShortID}},
		}, nil)
		require.Equal(t, status, resp.StatusCode, string(body))
		return string(body)
	}
	closeTo(a, b, "duplicate", "duplicate-of", false, http.StatusOK)
	for _, dry := range []bool{true, false} {
		require.Contains(t, closeTo(b, a, "superseded", "superseded-by", dry, http.StatusBadRequest), "example#"+b.ShortID+" -> example#"+a.ShortID+" -> example#"+b.ShortID)
	}
	closeTo(b, c, "superseded", "superseded-by", false, http.StatusOK)
	for _, dry := range []bool{true, false} {
		require.Contains(t, closeTo(c, a, "duplicate", "duplicate-of", dry, http.StatusBadRequest), "example#"+c.ShortID+" -> example#"+a.ShortID+" -> example#"+b.ShortID+" -> example#"+c.ShortID)
	}
	_, _, _, err = env.DB.SoftDeleteIssue(t.Context(), b.ID, "tester", "")
	require.NoError(t, err)
	refusal := closeTo(c, a, "duplicate", "duplicate-of", true, http.StatusBadRequest)
	require.Contains(t, refusal, "loop")
	require.NotContains(t, refusal, "example#"+b.ShortID)
	_, _, _, err = env.DB.RestoreIssue(t.Context(), b.ID, "tester")
	require.NoError(t, err)
	resp, body := daemontest.EnvDoRaw(t, env, http.MethodPost, base+b.ShortID+"/actions/reopen", map[string]string{"actor": "tester", "message": "Resume this work independently."}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	closeTo(c, a, "duplicate", "duplicate-of", false, http.StatusOK)
	done := testfix.CreateIssue(t, env.DB, project.ID, "Completed plan", nil)
	_, _, _, err = env.DB.CloseIssueWithEvents(t.Context(), done.ID, "done", "tester", "All work landed.", []db.Evidence{{Type: "reviewed-paths", Paths: []string{"a.go"}}})
	require.NoError(t, err)
	closeTo(b, done, "duplicate", "duplicate-of", false, http.StatusOK)
}
