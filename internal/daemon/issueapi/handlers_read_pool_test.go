package issueapi_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// A create or comment looks up its project, issue and access rules outside its
// write transaction. Long reads, such as searches over a large history, must
// not hold every connection those lookups can use.
func TestWritesCompleteWhileLongReadsHoldEveryReadConnection(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Existing task", Author: "tester"})
	require.NoError(t, err)
	issues := fmt.Sprintf("%s/api/v1/projects/%d/issues", env.URL, project.ID)

	var releases []func() error
	release := func() {
		for _, r := range releases {
			require.NoError(t, r())
		}
		releases = nil
	}
	defer release()
	for range 8 {
		_, r, err := env.DB.BeginExportSnapshot(t.Context())
		require.NoError(t, err)
		releases = append(releases, r)
	}
	// This read must still be waiting after the writes, or a connection was
	// free and the writes prove nothing.
	read, err := http.NewRequestWithContext(t.Context(), http.MethodGet, issues, nil)
	require.NoError(t, err)
	readDone := make(chan error, 1)
	go func() {
		resp, err := env.HTTP.Do(read)
		if err == nil {
			err = resp.Body.Close()
		}
		readDone <- err
	}()

	post := func(url, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := env.HTTP.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	}
	post(issues, `{"actor":"tester","title":"Task filed during a long search"}`)
	post(issues+"/"+issue.ShortID+"/comments", `{"actor":"tester","body":"Progress noted during a long search"}`)

	require.Empty(t, readDone)
	release()
	require.NoError(t, <-readDone)
}
