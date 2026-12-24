package issuecmd

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestBriefReadingListShapes(t *testing.T) {
	for _, key := range []string{"context.paths", "context.urls"} {
		for _, value := range []string{`"text"`, `["ok",3]`, `["ok",null]`, `{}`} {
			t.Run(key+value, func(t *testing.T) {
				packet, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.NoError(t, err)
				require.Len(t, packet.Warnings, 1)
				require.Contains(t, packet.Warnings[0], key)
				var rendered bytes.Buffer
				require.NoError(t, printBrief(&rendered, packet, 0))
				require.Contains(t, rendered.String(), "warning=")
				require.Contains(t, rendered.String(), key)
			})
		}
		for _, value := range []string{`null`, `[]`, `["ok"]`} {
			t.Run(key+value, func(t *testing.T) {
				packet, err := buildBrief(t.Context(), nil, []byte(fmt.Sprintf(`{"issue":{"metadata":{"%s":%s}}}`, key, value)), "example", "example")
				require.NoError(t, err)
				require.Empty(t, packet.Warnings)
			})
		}
	}
	packet, err := buildBrief(t.Context(), nil, []byte(`{"issue":{"metadata":{"context.paths":"README.md","context.urls":["https://example.com"]}}}`), "example", "example")
	require.NoError(t, err)
	require.Equal(t, []string{"https://example.com"}, packet.URLs)
	require.Len(t, packet.Warnings, 1)
	require.Contains(t, packet.Warnings[0], "context.paths")

	packet, err = buildBrief(t.Context(), nil, []byte(`{"issue":{"metadata":{"context.paths":["README.md"],"context.urls":"bad"}}}`), "", "")
	require.NoError(t, err)
	require.Len(t, packet.Paths, 1)
	require.Equal(t, "README.md", packet.Paths[0].Path)
	require.Len(t, packet.Warnings, 1)
	require.Contains(t, packet.Warnings[0], "context.urls")

	packet, err = buildBrief(t.Context(), nil, []byte(`{"issue":{"metadata":{"context.paths":"bad","context.urls":"bad"}}}`), "", "")
	require.NoError(t, err)
	require.Len(t, packet.Warnings, 2)
	require.Contains(t, packet.Warnings[0], "context.paths")
	require.Contains(t, packet.Warnings[1], "context.urls")

	packet, err = buildBrief(t.Context(), nil, []byte(`{"issue":{}}`), "example", "example")
	require.NoError(t, err)
	require.Empty(t, packet.Warnings)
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
