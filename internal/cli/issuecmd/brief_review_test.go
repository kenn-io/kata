package issuecmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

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

// A numeric --project with a UID is a project ID, even when a project has that
// number as its name.
func TestBriefNumericProjectIDWithUID(t *testing.T) {
	d := newFakeDaemon(t)
	respondProjects(d, fakeProject(9, "01HZNQ7VFPK1XGD8R5MABCD4NM", fmt.Sprint(fakeTargetID)))
	issue := fakeStoredIssue("abc4", "target issue", func(i *db.Issue) { i.ProjectID = fakeTargetID })
	d.Respond("GET "+fakeIssuePathIn(fakeTargetID, issue.UID), fakeShow(issue))
	require.Contains(t, d.Output("brief", issue.UID, "--project", fmt.Sprint(fakeTargetID)), "target issue")
}
