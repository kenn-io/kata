package issueapi_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

type eventRowCounter struct {
	db.Storage
	rows atomic.Int64
}

func (s *eventRowCounter) EventsAfter(ctx context.Context, params db.EventsAfterParams) ([]db.Event, error) {
	events, err := s.Storage.EventsAfter(ctx, params)
	s.rows.Add(int64(len(events)))
	return events, err
}

// Showing a closed issue must not read the edits in its history. A closed
// issue that tools used as a metadata table held 217,000 of them, and one read
// took 6 GB (https://github.com/kenn-io/kata/issues/2900).
func TestShowClosedIssueReadsOnlyStatusHistory(t *testing.T) {
	var counter *eventRowCounter
	env := testenv.New(t, func(cfg *httpd.Config) {
		counter = &eventRowCounter{Storage: cfg.DB}
		cfg.DB = counter
	})
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue := testfix.CreateIssue(t, env.DB, project.ID, "Shared table", nil)
	_, closed, changed, err := env.DB.CloseIssueWithEvents(ctx, issue.ID, "done", "tester", "Finished",
		[]db.Evidence{{Type: "commit", SHA: "abcdef1"}})
	require.NoError(t, err)
	require.True(t, changed)
	for i := range 20 {
		_, err := env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "tester",
			Patch: map[string]jsontext.Value{"table.row": jsontext.Value(fmt.Sprintf(`"value %d"`, i))},
		})
		require.NoError(t, err)
		body := fmt.Sprintf("Body %d", i)
		_, _, _, err = env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "tester"})
		require.NoError(t, err)
	}

	resp, raw := daemontest.EnvDoRaw(t, env, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/issues/%s", project.ID, issue.ShortID), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var shown struct {
		CloseEventUID string        `json:"close_event_uid"`
		CloseEvidence []db.Evidence `json:"close_evidence"`
	}
	require.NoError(t, json.Unmarshal(raw, &shown))
	require.Equal(t, closed[0].UID, shown.CloseEventUID)
	require.Equal(t, []db.Evidence{{Type: "commit", SHA: "abcdef1"}}, shown.CloseEvidence)
	require.EqualValues(t, 2, counter.rows.Load(), "the issue has one create and one close")
}
