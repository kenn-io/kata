package daemon_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronDispatchExplanationProjectScopedRead(t *testing.T) {
	for _, role := range []string{"local", "spoke"} {
		t.Run(role, func(t *testing.T) {
			env := testenv.New(t)
			p, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			other, err := env.DB.CreateProject(t.Context(), "hub-project")
			require.NoError(t, err)
			job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "operator", Definition: daemontest.CronHTTPDefinition(t)})
			require.NoError(t, err)
			foreign, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: other.ID, Name: "Private", Actor: "operator", Definition: daemontest.CronHTTPDefinition(t)})
			require.NoError(t, err)
			if role != "local" {
				_, err = env.DB.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{ProjectID: p.ID, HubURL: "https://daemon.example", HubProjectID: 1, HubProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAB", Actor: "operator"})
				require.NoError(t, err)
				_, err = env.DB.ExecContext(t.Context(), `UPDATE federation_bindings SET enabled=0 WHERE project_id=$1`, p.ID)
				require.NoError(t, err)
			}
			host := &capabilitiesReadHost{projectID: p.ID}
			server := daemon.NewServer(httpd.Config{DB: env.DB, HostAccess: host})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			type readCase struct {
				id   int64
				uid  string
				want int
			}
			cases := []readCase{{p.ID, job.UID, 200}}
			if role == "local" {
				cases = append(cases, readCase{other.ID, job.UID, 404}, readCase{p.ID, foreign.UID, 404}, readCase{p.ID, "01K5ZN7SP700000000000000001", 404})
			}
			for _, tc := range cases {
				request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", tc.id, tc.uid), nil)
				request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "reader", Actor: "reader"}))
				response := httptest.NewRecorder()
				server.Handler().ServeHTTP(response, request)
				require.Equalf(t, tc.want, response.Code, "%s", response.Body.String())
				if tc.want == 200 && role == "local" {
					require.Contains(t, response.Body.String(), `"reason":"external_adapter"`)
					require.Contains(t, response.Body.String(), `"last":null`)
					require.Contains(t, response.Body.String(), `"last_non_idle":null`)
				}
			}
			require.Len(t, host.calls, len(cases))
			require.Equal(t, "explainCronJobDispatch", host.calls[0].ID)
			require.False(t, host.calls[0].Policy.Mutation)
		})
	}
	t.Run("lowercase job UID", func(t *testing.T) {
		env := testenv.New(t)
		p, err := env.DB.CreateProject(t.Context(), "spoke-project")
		require.NoError(t, err)
		job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "operator", Definition: daemontest.CronHTTPDefinition(t)})
		require.NoError(t, err)
		status, raw := cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, strings.ToLower(job.UID)), nil)
		require.Equalf(t, 200, status, "%s", raw)
		require.Contains(t, string(raw), job.UID)
	})
}

type failingExplanationStore struct {
	db.Storage
	reason cron.DispatchReason
}

func (s failingExplanationStore) ExplainRecurringCron(context.Context, int64, string, time.Time) (db.RecurringExplanation, error) {
	reason := s.reason
	if reason == "" {
		reason = cron.DispatchError
	}
	return db.RecurringExplanation{Reason: reason, Detail: reason.PublicDetail()}, errors.New("local-sensitive-detail")
}

type archiveBeforeExplanationStore struct {
	db.Storage
	archive func() error
}

func (s archiveBeforeExplanationStore) ExplainRecurringCron(ctx context.Context, projectID int64, jobUID string, now time.Time) (db.RecurringExplanation, error) {
	if err := s.archive(); err != nil {
		return db.RecurringExplanation{}, err
	}
	return s.Storage.ExplainRecurringCron(ctx, projectID, jobUID, now)
}

func TestCronDispatchExplanationProjectArchivedAfterPreflight(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Inspect", Actor: "operator", Definition: daemontest.CronHTTPDefinition(t)})
	require.NoError(t, err)
	server := daemon.NewServer(httpd.Config{DB: archiveBeforeExplanationStore{Storage: env.DB, archive: func() error {
		// Model a separate writer, outside the read request's transaction fence.
		_, _, err := env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: p.ID, Actor: "operator", Force: false})
		return err
	}}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, job.UID), nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusNotFound, response.Code, response.Body.String())
}

func TestCronDispatchExplanationRedactsFailureAndObservation(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	job := nativeDispatchJob(t, env.DB, p.ID)
	recorder := httpd.NewCronDispatchRecorder()
	recorder.Record(t.Context(), db.RecurringCronCandidate{JobUID: job.UID, ProjectID: p.ID}, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, time.Now())
	server := daemon.NewServer(httpd.Config{DB: env.DB, CronRecorder: recorder})
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	idleRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, job.UID), nil)
	idleResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(idleResponse, idleRequest)
	require.Equal(t, http.StatusOK, idleResponse.Code)
	require.Contains(t, idleResponse.Body.String(), `"last_non_idle":null`)
	require.Contains(t, idleResponse.Body.String(), `"observing_since":`)

	recorder.Record(t.Context(), db.RecurringCronCandidate{JobUID: job.UID, ProjectID: p.ID}, db.DispatchRecurringCronOut{Reason: cron.DispatchError}, errors.New("local-sensitive-detail"), time.Now())
	recorder.Record(t.Context(), db.RecurringCronCandidate{JobUID: job.UID, ProjectID: p.ID}, db.DispatchRecurringCronOut{Reason: cron.DispatchIdle}, nil, time.Now().Add(time.Minute))

	// The route must wire both recorder outputs correctly and never reflect raw error detail.
	okRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, job.UID), nil)
	okResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(okResponse, okRequest)
	require.Equalf(t, http.StatusOK, okResponse.Code, "%s", okResponse.Body.String())
	require.NotContains(t, okResponse.Body.String(), "local-sensitive-detail")
	var body api.CronDispatchExplanation
	require.NoError(t, json.Unmarshal(okResponse.Body.Bytes(), &body))
	require.NotNil(t, body.Last)
	require.Equal(t, cron.DispatchIdle, body.Last.Reason)
	require.NotNil(t, body.LastNonIdle)
	require.Equal(t, cron.DispatchError, body.LastNonIdle.Reason)
	require.Equal(t, cron.DispatchError.PublicDetail(), body.LastNonIdle.Detail)

	// Internal explain failures (including errors paired with a tentative gate reason) return HTTP 500 without leaking raw DB detail.
	for _, reason := range []cron.DispatchReason{cron.DispatchError, cron.DispatchIdle, cron.DispatchJobMissing} {
		var logs bytes.Buffer
		failingServer := daemon.NewServer(httpd.Config{DB: failingExplanationStore{Storage: env.DB, reason: reason}, CronRecorder: recorder, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		t.Cleanup(func() { require.NoError(t, failingServer.Close()) })
		failRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, job.UID), nil)
		failResponse := httptest.NewRecorder()
		failingServer.Handler().ServeHTTP(failResponse, failRequest)
		require.Equal(t, http.StatusInternalServerError, failResponse.Code, failResponse.Body.String())
		require.NotContains(t, failResponse.Body.String(), "local-sensitive-detail")
		require.Contains(t, logs.String(), "explain recurring cron dispatch")
		require.Contains(t, logs.String(), "local-sensitive-detail")
	}
	for _, tc := range []struct {
		name   string
		reason cron.DispatchReason
	}{
		{"progress_invalid", cron.DispatchProgressInvalid},
		{"schedule_invalid", cron.DispatchScheduleInvalid},
		{"recipient_invalid", cron.DispatchRecipientInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			p, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			job := nativeDispatchJob(t, env.DB, p.ID)
			switch tc.reason {
			case cron.DispatchProgressInvalid:
				_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET metadata='{}' WHERE uid=$1`, job.Definition.Issue.ParentUID)
			case cron.DispatchScheduleInvalid:
				_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, `{"version":1,"local-sensitive-detail":true}`, job.UID)
			case cron.DispatchRecipientInvalid:
				job.Definition.Action.Recipient = "current-owner-or-author"
				job, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{UID: job.UID, ProjectID: p.ID, Name: job.Name, Actor: "operator", ExpectedEventUID: job.DefinitionEventUID, Definition: job.Definition})
				require.NoError(t, err)
				_, err = env.DB.ExecContext(t.Context(), `UPDATE issues SET owner=$1 WHERE uid=$2`, "owner\nprivate", job.Definition.Issue.ParentUID)
			}
			require.NoError(t, err)
			var logs bytes.Buffer
			server := daemon.NewServer(httpd.Config{DB: env.DB, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/dispatch", p.ID, job.UID), nil)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var body api.CronDispatchExplanation
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.Equal(t, tc.reason, body.Gate.Reason)
			require.Equal(t, tc.reason.PublicDetail(), body.Gate.Detail)
			require.NotContains(t, response.Body.String(), "private")
			require.NotContains(t, response.Body.String(), "local-sensitive-detail")
			require.Empty(t, logs.String())
		})
	}
}
