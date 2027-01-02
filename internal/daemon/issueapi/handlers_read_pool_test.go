package issueapi_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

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

	for range 8 {
		_, release, err := env.DB.BeginExportSnapshot(t.Context())
		require.NoError(t, err)
		defer func() { require.NoError(t, release()) }()
	}
	// The setup must leave no connection for reads, or the writes prove nothing.
	readCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	read, err := http.NewRequestWithContext(readCtx, http.MethodGet, issues, nil)
	require.NoError(t, err)
	resp, err := env.HTTP.Do(read)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)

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
}
