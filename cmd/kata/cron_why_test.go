package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronJobShowWhyHelpRequiresFeatureVersion(t *testing.T) {
	out, _, err := executeCronCLI(t, "http://daemon.example", nil, "job", "show", "--help")
	require.NoError(t, err)
	require.Contains(t, out, "--why requires daemon API "+api.CronDispatchAPIMinVersion)
}

func TestCronJobShowWhyAddsOnlyDispatch(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	body := cronCLIJob(t)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: body.Name, Actor: "operator", Definition: body.Definition.Native()})
	require.NoError(t, err)
	plain, _, err := executeCronCLI(t, env.URL, nil, "job", "show", job.UID)
	require.NoError(t, err)
	why, _, err := executeCronCLI(t, env.URL, nil, "job", "show", job.UID, "--why")
	require.NoError(t, err)
	var before, after map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(plain), &before))
	require.NoError(t, json.Unmarshal([]byte(why), &after))
	require.NotContains(t, before, "dispatch")
	var dispatch struct {
		Gate struct {
			Reason string `json:"reason"`
		} `json:"gate"`
	}
	require.NoError(t, json.Unmarshal(after["dispatch"], &dispatch))
	require.Equal(t, "external_adapter", dispatch.Gate.Reason)
	require.Contains(t, why, "9007199254740993")
	delete(after, "dispatch")
	require.Equal(t, before, after)
}

// Old API versions and malformed show responses fail through the public CLI.
func TestCronJobShowWhyRejectsUnsupportedResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		oldAPI bool
		want   string
	}{
		{name: "old daemon", oldAPI: true, want: "requires daemon API 0.103.0 or newer"},
		{name: "null show response", want: "cron job show response must be a JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			p, err := env.DB.CreateProject(t.Context(), "spoke-project")
			require.NoError(t, err)
			body := cronCLIJob(t)
			job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: body.Name, Actor: "operator", Definition: body.Definition.Native()})
			require.NoError(t, err)
			target, err := url.Parse(env.URL)
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.oldAPI && r.URL.Path == "/api/v1/health" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.102.0"}`))
					return
				}
				if !tc.oldAPI && strings.HasSuffix(r.URL.Path, "/cron/jobs/"+job.UID) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte("null"))
					return
				}
				if tc.oldAPI && strings.HasSuffix(r.URL.Path, "/dispatch") {
					calls++
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			_, _, err = executeCronCLI(t, server.URL, nil, "job", "show", job.UID, "--why")
			require.ErrorContains(t, err, tc.want)
			if tc.oldAPI {
				require.Zero(t, calls)
			}
		})
	}
}

func TestCronJobShowWhyNativeParentClosed(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: p.ID, Title: "Recurring commitment", Author: "operator"})
	require.NoError(t, err)
	definition := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60}, Action: cron.Action{Kind: "notify", Recipient: "operator"}, Issue: &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review"}, Overlap: "allow", Catchup: "all"}
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: "Review", Actor: "operator", Definition: definition})
	require.NoError(t, err)
	_, _, _, err = env.DB.CloseIssue(t.Context(), parent.ID, "done", "operator", "Pause delivery while the parent is closed", nil)
	require.NoError(t, err)
	plain, _, err := executeCronCLI(t, env.URL, nil, "job", "show", job.UID)
	require.NoError(t, err)
	why, _, err := executeCronCLI(t, env.URL, nil, "job", "show", job.UID, "--why")
	require.NoError(t, err)
	var before, after map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(plain), &before))
	require.NoError(t, json.Unmarshal([]byte(why), &after))
	var dispatch struct {
		Gate struct {
			Reason string `json:"reason"`
		} `json:"gate"`
	}
	require.NoError(t, json.Unmarshal(after["dispatch"], &dispatch))
	require.Equal(t, "parent_closed", dispatch.Gate.Reason)
	delete(after, "dispatch")
	require.Equal(t, before, after)
}

func TestCronJobShowWhyPreservesDefinitionDecodeError(t *testing.T) {
	env := testenv.New(t)
	p, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	body := cronCLIJob(t)
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: p.ID, Name: body.Name, Actor: "operator", Definition: body.Definition.Native()})
	require.NoError(t, err)
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, `{"version":1,"future_field":true}`, job.UID)
	require.NoError(t, err)
	_, _, plainErr := executeCronCLI(t, env.URL, nil, "job", "show", job.UID)
	_, _, whyErr := executeCronCLI(t, env.URL, nil, "job", "show", job.UID, "--why")
	require.ErrorContains(t, plainErr, "future_field")
	require.EqualError(t, whyErr, plainErr.Error())
	require.Equal(t, ExitValidation, exitCodeForErr(plainErr, true))
	require.Equal(t, exitCodeForErr(plainErr, true), exitCodeForErr(whyErr, true))

	target, err := url.Parse(env.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	dispatchCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"api_schema_version":"0.102.0"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/dispatch") {
			dispatchCalls++
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	_, _, oldErr := executeCronCLI(t, server.URL, nil, "job", "show", job.UID, "--why")
	require.EqualError(t, oldErr, plainErr.Error())
	require.Equal(t, exitCodeForErr(plainErr, true), exitCodeForErr(oldErr, true))
	require.Zero(t, dispatchCalls)
}
