package commands

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/db"
)

func TestBriefReadingListShapes(t *testing.T) {
	for _, key := range []string{"context.paths", "context.urls"} {
		for _, value := range []string{`"text"`, `["ok",3]`, `["ok",null]`, `{}`} {
			t.Run(key+value, func(t *testing.T) {
				_, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.ErrorContains(t, err, key)
			})
		}
		for _, value := range []string{`null`, `[]`, `["ok"]`} {
			t.Run(key+value, func(t *testing.T) {
				_, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.NoError(t, err)
			})
		}
	}
	_, err := buildBrief(t.Context(), nil, []byte(`{"issue":{}}`), "example", "example")
	require.NoError(t, err)
}

func TestBriefNumericProjectIDWithUID(t *testing.T) {
	env, dir, _, target, _ := setupMoveCLIProjects(t)
	_, err := env.DB.CreateProject(t.Context(), fmt.Sprint(target.ID))
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "target issue", Author: "tester"})
	require.NoError(t, err)
	out, _, err := clitest.ExecuteRootCapture(t, clitest.ContextWithBaseURL(t.Context(), env.URL), "--workspace", dir, "brief", issue.UID, "--project", fmt.Sprint(target.ID))
	require.NoError(t, err)
	require.Contains(t, out, issue.Title)
}
