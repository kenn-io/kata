package issueapi_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

func TestIssuePlanningDatesNativeResolution(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.DefaultTimezone = "America/New_York" })
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Review", Author: "worker", Metadata: map[string]jsontext.Value{"scheduled_on": []byte(`"2026-10-06T09:00"`)}})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/planning-dates", project.ID, issue.ShortID)
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 200, status, "%s", raw)
	var response map[string]any
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Equal(t, issue.UID, response["issue_uid"])
	require.Equal(t, float64(issue.Revision), response["revision"])
	require.Contains(t, response, "deadline_on")
	require.Nil(t, response["deadline_on"])
	require.Equal(t, map[string]any{"field": "scheduled_on", "value": "2026-10-06T09:00", "timezone": "America/New_York", "instant": "2026-10-06T13:00:00Z"}, response["scheduled_on"])
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	other := daemontest.SeedProject(t, env, "other-project")
	status, _ = daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/issues/%s/planning-dates", other.ID, issue.UID), nil)
	require.Equal(t, 404, status)
}

func TestIssuePlanningDatesScopedReadBoundary(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("bootstrap-token"), testenv.WithRequireTokenIdentity())
	project := daemontest.SeedProject(t, env, "example-project")
	root := testfix.CreateIssue(t, env.DB, project.ID, "Root", nil)
	child := testfix.CreateIssue(t, env.DB, project.ID, "Child", &root)
	outside := testfix.CreateIssue(t, env.DB, project.ID, "Outside", nil)
	expiry := time.Now().Add(time.Hour)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "planning-reader", Actor: "worker", AdminActor: db.BootstrapActor, Scope: &db.APITokenScope{Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID}, ExpiresAt: &expiry})
	require.NoError(t, err)
	for _, tc := range []struct {
		issue  db.Issue
		status int
	}{{child, 200}, {outside, 404}} {
		path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/planning-dates", project.ID, tc.issue.UID)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer planning-reader")
		res, err := env.HTTP.Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equalf(t, tc.status, res.StatusCode, "%s", raw)
	}
}

func TestIssuePlanningDatesHistoricalReference(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	source, target, issue := daemontest.SeedMovePair(t, env)
	moved, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: target.ID, IfMatchRev: issue.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/planning-dates", source.ID, issue.ShortID)
	status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var response struct {
		IssueUID string `json:"issue_uid"`
		Revision int64  `json:"revision"`
	}
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Equal(t, issue.UID, response.IssueUID)
	require.Equal(t, moved.NewRevision, response.Revision)
}
