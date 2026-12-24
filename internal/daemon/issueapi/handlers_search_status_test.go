package issueapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/daemon/search"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestSearchCommentHandleMatchesShow(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var issues []db.Issue
	for _, uid := range []string{"01AAAAAAAAAAAAAAAAAAABCDEF", "01BBBBBBBBBBBBBBBBBBABCDEF"} {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Packing", Author: "tester"})
		require.NoError(t, err)
		issues = append(issues, issue)
		comment, _, err := env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "Use amber\n  crates"})
		require.NoError(t, err)
		_, err = env.DB.ExecContext(ctx, "UPDATE comments SET uid=? WHERE id=?", uid, comment.ID)
		require.NoError(t, err)
	}
	_, _, _, err = env.DB.SoftDeleteIssue(ctx, issues[0].ID, "tester", "")
	require.NoError(t, err)
	var page struct {
		Results []api.SearchHit `json:"results"`
	}
	daemontest.EnvGetJSON(t, env, daemontest.ProjectPath(project.ID)+"/search?q=amber&mode=lexical&sort=oldest&include_deleted=true", &page)
	require.Len(t, page.Results, 2)
	for i, hit := range page.Results {
		assert.Equal(t, issues[i].UID, hit.Issue.UID)
		var show struct {
			Comments []struct {
				Handle string `json:"handle"`
			} `json:"comments"`
		}
		daemontest.EnvGetJSON(t, env, daemontest.IssuePathRef(project.ID, issues[i].ShortID, "")+"?include_deleted=true", &show)
		require.Len(t, show.Comments, 1)
		require.NotNil(t, hit.MatchedComment)
		assert.Equal(t, show.Comments[0].Handle, hit.MatchedComment.Handle)
		assert.NotEmpty(t, hit.MatchedComment.Excerpt)
	}
	assert.Equal(t, "c:aabcdef", page.Results[0].MatchedComment.Handle)
	assert.Equal(t, "c:abcdef", page.Results[1].MatchedComment.Handle)
}

// Closed comment history must not consume the lexical candidate budget.
func TestSearchStatusFiltersCommentsBeforeCandidateLimit(t *testing.T) {
	search.SetCandidateLimitsForTest(t, 20, 60)
	env := testenv.New(t)
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	for i := range search.FetchCap + 5 {
		issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: fmt.Sprintf("historical task %d", i), Author: "tester"})
		require.NoError(t, err)
		_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: strings.Repeat("runnerrefused ", 10)})
		require.NoError(t, err)
		_, _, _, err = env.DB.CloseIssue(ctx, issue.ID, "done", "tester", "", nil)
		require.NoError(t, err)
	}
	current, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "current task", Author: "tester"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: current.ID, Author: "tester", Body: "runnerrefused " + strings.Repeat("context ", 100)})
	require.NoError(t, err)
	base := daemontest.ProjectPath(project.ID) + "/search?q=runnerrefused&mode=lexical&limit=1"
	var unfiltered struct {
		Results []api.SearchHit `json:"results"`
	}
	resp, body := daemontest.EnvGetRaw(t, env, base)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &unfiltered))
	require.Len(t, unfiltered.Results, 1)
	require.Equal(t, "closed", unfiltered.Results[0].Issue.Status, "fixture must rank closed history ahead of current work")
	for _, status := range []string{"open", "closed"} {
		var got struct {
			Results []api.SearchHit `json:"results"`
		}
		resp, body := daemontest.EnvGetRaw(t, env, base+"&status="+status)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		require.NoError(t, json.Unmarshal(body, &got))
		require.Len(t, got.Results, 1)
		assert.Equal(t, status, got.Results[0].Issue.Status)
		assert.Contains(t, got.Results[0].MatchedIn, "comments")
		if status == "open" {
			assert.Equal(t, current.UID, got.Results[0].Issue.UID)
		}
	}
}

func TestSearchStatusRejectsInvalidExplicitValues(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	for _, status := range []string{"", " ", "OPEN", "all", "pending"} {
		t.Run(fmt.Sprintf("status=%q", status), func(t *testing.T) {
			resp, body := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(project.ID)+"/search?q=work&status="+url.QueryEscape(status))
			daemontest.AssertAPIError(t, resp.StatusCode, body, http.StatusBadRequest, "validation")
		})
	}
}

func TestSearchCloseMessage(t *testing.T) {
	env := testenv.New(t)
	ctx := t.Context()
	project, issue := daemontest.SeedProjectAndIssue(t, env)
	_, _, _, err := env.DB.CloseIssue(ctx, issue.ID, "wontfix", "tester", "Removed \"obsolete\"\nformatter", nil)
	require.NoError(t, err)
	resp, body := daemontest.EnvGetRaw(t, env, daemontest.ProjectPath(project.ID)+"/search?q=obsolete+formatter&status=closed")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var got api.SearchResponse
	require.NoError(t, json.Unmarshal(body, &got.Body))
	require.Len(t, got.Body.Results, 1)
	require.Equal(t, issue.UID, got.Body.Results[0].Issue.UID)
	require.Equal(t, []string{"close_message"}, got.Body.Results[0].MatchedIn)
}
