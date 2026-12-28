package cronapi_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// Invalid definitions are preflight results; malformed envelopes are requests.
func TestCronValidateHTTP(t *testing.T) {
	env, project, _, native := daemontest.NativeCronEnrollmentFixture(t, testenv.WithAuthToken("tok"))
	t.Run("collision wire", func(t *testing.T) {
		definition := daemontest.CronHTTPDefinition(t)
		definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 9 * * *", Timezone: "UTC"}
		_, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Daily peer", Definition: definition, Actor: "operator"})
		require.NoError(t, err)
		definition.Enabled = false
		path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate?count=1&from=2026-11-03T00:00:00Z", project.ID)
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path, map[string]any{"name": "Candidate", "definition": definition})
		require.Equal(t, http.StatusOK, status, string(raw))
		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Equal(t, true, out["valid"])
		require.Empty(t, out["errors"])
		require.Len(t, out["warnings"].([]any), 1)
		schedule := out["schedule"].(map[string]any)
		report, ok := schedule["collisions"].(map[string]any)
		require.True(t, ok, "previewable schedules need the collision report: %s", raw)
		items := report["items"].([]any)
		require.Len(t, items, 1)
		item := items[0].(map[string]any)
		require.IsType(t, float64(0), item["occurrences"])
		require.IsType(t, float64(0), item["peer_count"])
		require.IsType(t, "", item["local"])
		require.Len(t, schedule["next"], 1, "count bounds the next-fire preview")
		require.Equal(t, float64(7), item["occurrences"], "count does not shorten the collision horizon")
		require.Equal(t, "paused", out["warnings"].([]any)[0].(map[string]any)["code"])
	})
	t.Run("adapter cron without explicit timezone is adapter_defined", func(t *testing.T) {
		for _, trigger := range []cron.Trigger{
			{Kind: "cron", Cron: "0 9 * * *"},
			{Kind: "cron", Cron: "0 9 * * *", Timezone: "Local"},
		} {
			definition := daemontest.CronHTTPDefinition(t)
			definition.Trigger = trigger
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate?count=3&from=2026-11-03T00:00:00Z", project.ID)
			status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path, map[string]any{"name": "LocalZone", "definition": definition})
			require.Equal(t, http.StatusOK, status, string(raw))
			var out db.CronValidation
			require.NoError(t, json.Unmarshal(raw, &out))
			require.True(t, out.Valid)
			require.Equal(t, "adapter_defined", out.Schedule.Basis)
			require.Empty(t, out.Schedule.Next)
			require.Nil(t, out.Schedule.Collisions)
		}
	})
	t.Run("size is judged on the stored document as on create", func(t *testing.T) {
		padded := `{"name":"Padded","definition":{` + strings.Repeat(" ", cron.DefinitionLimit+1) + `"version":1,"kind":"job","enabled":true,"trigger":{"kind":"interval","interval_seconds":60},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all"}}`
		require.Greater(t, len(padded), cron.DefinitionLimit)
		response := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate", project.ID), padded, "")
		var out db.CronValidation
		require.NoError(t, json.Unmarshal(daemontest.ReadClose(t, response), &out))
		require.True(t, out.Valid, "%v", out.Errors)
		response = daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), strings.Replace(padded, `{"name":"Padded",`, `{"actor":"operator","name":"Padded",`, 1), "")
		require.Equal(t, http.StatusCreated, response.StatusCode, string(daemontest.ReadClose(t, response)))
	})
	t.Run("enabled is required as on create", func(t *testing.T) {
		definition := map[string]any{"version": 1, "kind": "job", "trigger": map[string]any{"kind": "manual"}, "action": map[string]any{"kind": "execute", "prompt": "Inspect"}, "issue": map[string]any{"kind": "per-run", "title": "Inspection"}, "overlap": "forbid", "catchup": "all"}
		body := map[string]any{"name": "Inspect", "definition": definition}
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate", project.ID), body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out db.CronValidation
		require.NoError(t, json.Unmarshal(raw, &out))
		require.False(t, out.Valid)
		require.Equal(t, "document", out.Errors[0].Stage)
		body["actor"] = "operator"
		status, _ = daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), body)
		require.Equal(t, http.StatusBadRequest, status, "create refuses the same document")
	})
	t.Run("raw HTTP null members match create admission", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			resource string
			raw      string
			valid    bool
		}{
			{"workflow after null", "workflows", `{"name":"NullAfter","definition":{"version":1,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect","after":null}]}}`, false},
			{"workflow after element null", "workflows", `{"name":"NullAfterItem","definition":{"version":1,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect","after":[null]}]}}`, false},
			{"workflow options null", "workflows", `{"name":"NullWFOptions","definition":{"version":1,"options":null,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect"}]}}`, false},
			{"workflow step options null", "workflows", `{"name":"NullStepOptions","definition":{"version":1,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect","options":null}]}}`, false},
			{"workflow step retries null", "workflows", `{"name":"NullRetries","definition":{"version":1,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect","retries":null}]}}`, true},
			{"workflow about null", "workflows", `{"name":"NullAbout","definition":{"version":1,"about":null,"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect"}]}}`, true},
			{"workflow opaque option value null", "workflows", `{"name":"OpaqueWFOptions","definition":{"version":1,"options":{"executor":null},"steps":[{"key":"inspect","kind":"prompt","prompt":"Inspect","options":{"flag":null}}]}}`, true},
			{"job options null", "jobs", `{"name":"NullJobOptions","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","options":null}}`, false},
			{"job secret_refs value null", "jobs", `{"name":"NullSecretVal","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","secret_refs":{"options":null}}}`, false},
			{"job timeout null", "jobs", `{"name":"NullTimeout","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","timeout_seconds":null}}`, true},
			{"job grace null", "jobs", `{"name":"NullGrace","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","grace_seconds":null}}`, true},
			{"job trigger timezone null", "jobs", `{"name":"NullTZ","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual","timezone":null},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all"}}`, true},
			{"job secret_refs null", "jobs", `{"name":"NullSecrets","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","secret_refs":null}}`, true},
			{"job opaque option value null", "jobs", `{"name":"OpaqueJobOptions","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all","options":{"executor":null}}}`, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+fmt.Sprintf("/api/v1/projects/%d/cron/%s/validate", project.ID, tc.resource), tc.raw, "")
				raw := daemontest.ReadClose(t, resp)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
				var out db.CronValidation
				require.NoError(t, json.Unmarshal(raw, &out))
				require.Equal(t, tc.valid, out.Valid, "raw HTTP validate mismatch for %s: %+v", tc.name, out.Errors)
				if !tc.valid {
					require.Equal(t, "document", out.Errors[0].Stage)
				}
				createBody := strings.Replace(tc.raw, `{"name":`, `{"actor":"operator","name":`, 1)
				createResp := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+fmt.Sprintf("/api/v1/projects/%d/cron/%s", project.ID, tc.resource), createBody, "")
				createRaw := daemontest.ReadClose(t, createResp)
				if tc.valid {
					require.Equal(t, http.StatusCreated, createResp.StatusCode, "raw HTTP create must accept %s: %s", tc.name, string(createRaw))
				} else {
					require.Equal(t, http.StatusBadRequest, createResp.StatusCode, "raw HTTP create must reject %s: %s", tc.name, string(createRaw))
				}
			})
		}
	})
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	for _, resource := range []string{"jobs", "workflows"} {
		path := fmt.Sprintf("/api/v1/projects/%d/cron/%s/validate", project.ID, resource)
		definition := any(native)
		if resource == "workflows" {
			definition = map[string]any{"version": 1, "steps": []any{map[string]any{"key": "inspect", "kind": "prompt", "prompt": "Inspect"}}}
		}
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path+"?count=2&from=2026-11-03T00:00:00Z", map[string]any{"name": "Inspect", "definition": definition})
		require.Equalf(t, 200, status, "%s", raw)
		var result db.CronValidation
		require.NoError(t, json.Unmarshal(raw, &result))
		require.True(t, result.Valid)
		if resource == "jobs" {
			require.NotNil(t, result.Schedule)
			require.Len(t, result.Schedule.Next, 2)
			require.Equal(t, "2026-11-03T00:00:00Z", result.Schedule.From.Format(time.RFC3339))
		} else {
			require.Nil(t, result.Schedule)
		}
		{
			response := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+path, `{"name":"Inspect","definition":[]}`, "")
			raw := daemontest.ReadClose(t, response)
			require.Equalf(t, 200, response.StatusCode, "%s", raw)
			result = db.CronValidation{}
			require.NoError(t, json.Unmarshal(raw, &result))
			require.False(t, result.Valid)
			require.Equal(t, "document", result.Errors[0].Stage)
			require.Nil(t, result.Schedule)
		}
		bodies := []string{`{"uid":null}`}
		if resource == "jobs" {
			bodies = []string{`null`, `[]`, `1`, `{`, `{"name":1}`, `{"name":"Inspect","extra":true}`, `{"name":null}`, `{"uid":null}`, `{"expected_event_uid":null}`, `{"actor":null}`}
		}
		for _, body := range bodies {
			response := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+path, body, "")
			raw := daemontest.ReadClose(t, response)
			require.Equalf(t, 400, response.StatusCode, "body %s: %s", body, raw)
		}
	}
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate", project.ID)
	for _, query := range []string{"?count=bad"} {
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path+query, map[string]any{"name": "Inspect", "definition": daemontest.CronHTTPDefinition(t)})
		require.Equalf(t, 400, status, "%s", raw)
	}
	response := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+path, `{"name":"`+strings.Repeat("x", 1<<20)+`"}`, "")
	require.Equalf(t, 413, response.StatusCode, "%s", daemontest.ReadClose(t, response))
	status, raw := daemontest.CronHTTP(t, env, http.MethodPost, "/api/v1/projects/999999/cron/jobs/validate", map[string]any{"name": "Inspect", "definition": daemontest.CronHTTPDefinition(t)})
	require.Equalf(t, 404, status, "%s", raw)
}

func TestCronValidateInvalidFromPrecedesDocument(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	for _, from := range []string{"bad", "0000-01-01T00:00:00+14:00", "9999-12-31T23:59:59-12:00"} {
		t.Run("jobs/"+from, func(t *testing.T) {
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate?from=%s", project.ID, url.QueryEscape(from))
			status, raw := daemontest.CronHTTP(t, env, http.MethodPost, path, map[string]any{"name": "Inspect", "definition": jsontext.Value(`[]`)})
			require.Equal(t, http.StatusBadRequest, status, "%s", raw)
		})
	}
}

func TestCronValidateInputParityAndArchivedProject(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "operator"})
	require.NoError(t, err)

	validateJob := func(body map[string]any) db.CronValidation {
		t.Helper()
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate", project.ID), body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out db.CronValidation
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	validateWorkflow := func(body map[string]any) db.CronValidation {
		t.Helper()
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/workflows/validate", project.ID), body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out db.CronValidation
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}

	// Malformed workflow options.inputs fails both validate and save.
	badWorkflow := map[string]any{
		"name": "BadInputs",
		"definition": map[string]any{
			"version": 1,
			"steps":   []any{map[string]any{"key": "review", "kind": "prompt", "prompt": "Review"}},
			"options": map[string]any{"inputs": map[string]any{"BAD_NAME": map[string]any{"type": "string"}}},
		},
	}
	wfRes := validateWorkflow(badWorkflow)
	require.False(t, wfRes.Valid)
	require.Equal(t, "inputs", wfRes.Errors[0].Stage)
	badWorkflow["actor"] = "operator"
	status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID), badWorkflow)
	require.Equal(t, http.StatusBadRequest, status, string(raw))

	// Valid workflow with a declared integer input.
	wfDef := cron.WorkflowDefinition{
		Version: 1,
		Steps:   []cron.WorkflowStep{{Key: "review", Kind: "prompt", Prompt: "Review"}},
		Options: jsontext.Value(`{"inputs":{"limit":{"type":"int","min":1}}}`),
	}
	wf, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Typed", Definition: wfDef, Actor: "operator"})
	require.NoError(t, err)

	// Notify job with options.inputs fails both validate and save.
	notifyJob := map[string]any{
		"name": "NotifyInputs",
		"definition": map[string]any{
			"version": 1, "kind": "job", "enabled": true,
			"trigger": map[string]any{"kind": "manual"},
			"action":  map[string]any{"kind": "notify", "recipient": "operator", "message": "Check"},
			"issue":   map[string]any{"kind": "existing", "uid": issue.UID},
			"overlap": "forbid", "catchup": "latest",
			"options": map[string]any{"inputs": map[string]any{"topic": map[string]any{"type": "string"}}},
		},
	}
	res := validateJob(notifyJob)
	require.False(t, res.Valid)
	require.Equal(t, "inputs", res.Errors[0].Stage)
	notifyJob["actor"] = "operator"
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), notifyJob)
	require.Equal(t, http.StatusBadRequest, status, string(raw))

	// Workflow job declaring its own inputs or wrong/undeclared input_values fails both validate and save.
	for _, tc := range []struct {
		name    string
		options map[string]any
	}{
		{"workflow job declares inputs", map[string]any{"inputs": map[string]any{"extra": map[string]any{"type": "string"}}}},
		{"undeclared input_value", map[string]any{"input_values": map[string]any{"unknown": "x"}}},
		{"ill-typed input_value", map[string]any{"input_values": map[string]any{"limit": "not-an-int"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"name": "WFJob",
				"definition": map[string]any{
					"version": 1, "kind": "job", "enabled": true,
					"trigger": map[string]any{"kind": "manual"},
					"action":  map[string]any{"kind": "execute", "workflow_uid": wf.UID},
					"issue":   map[string]any{"kind": "per-run", "title": "Run"},
					"overlap": "forbid", "catchup": "latest",
					"options": tc.options,
				},
			}
			res := validateJob(body)
			require.False(t, res.Valid, tc.name)
			require.Equal(t, "inputs", res.Errors[0].Stage)
			body["actor"] = "operator"
			status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), body)
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", tc.name, string(raw))
		})
	}

	// Save a valid workflow job, then break its pinned input by editing the workflow.
	jobDef := cron.JobDefinition{
		Version: 1, Kind: "job", Enabled: true,
		Trigger: cron.Trigger{Kind: "manual"},
		Action:  cron.Action{Kind: "execute", WorkflowUID: wf.UID},
		Issue:   &cron.IssuePolicy{Kind: "per-run", Title: "Run"},
		Overlap: "forbid", Catchup: "latest",
		Options: jsontext.Value(`{"input_values":{"limit":5}}`),
	}
	savedJob, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "WFJob", Definition: jobDef, Actor: "operator"})
	require.NoError(t, err)
	wfDef.Options = jsontext.Value(`{"inputs":{"limit":{"type":"bool"}}}`)
	_, _, err = env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, UID: wf.UID, ExpectedEventUID: wf.DefinitionEventUID, Name: wf.Name, Definition: wfDef, Actor: "operator"})
	require.NoError(t, err)

	// Disable-only update is exempt in both validate and save; keeping enabled=true fails both.
	disabledDef := jobDef
	disabledDef.Enabled = false
	res = validateJob(map[string]any{"uid": savedJob.UID, "expected_event_uid": savedJob.DefinitionEventUID, "name": savedJob.Name, "definition": disabledDef})
	require.True(t, res.Valid, "%+v", res.Errors)
	res = validateJob(map[string]any{"uid": savedJob.UID, "expected_event_uid": savedJob.DefinitionEventUID, "name": savedJob.Name, "definition": jobDef})
	require.False(t, res.Valid)
	require.Equal(t, "inputs", res.Errors[0].Stage)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", project.ID, savedJob.UID), map[string]any{"actor": "operator", "expected_event_uid": savedJob.DefinitionEventUID, "name": savedJob.Name, "definition": disabledDef})
	require.Equal(t, http.StatusOK, status, string(raw))

	// Re-enabling a job with invalidated inputs fails both validate and save.
	var updated struct {
		Job struct {
			DefinitionEventUID string `json:"definition_event_uid"`
		} `json:"job"`
	}
	require.NoError(t, json.Unmarshal(raw, &updated))
	res = validateJob(map[string]any{"uid": savedJob.UID, "expected_event_uid": updated.Job.DefinitionEventUID, "name": savedJob.Name, "definition": jobDef})
	require.False(t, res.Valid)
	require.Equal(t, "inputs", res.Errors[0].Stage)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", project.ID, savedJob.UID), map[string]any{"actor": "operator", "expected_event_uid": updated.Job.DefinitionEventUID, "name": savedJob.Name, "definition": jobDef})
	require.Equal(t, http.StatusBadRequest, status, string(raw))

	// Archived project returns 404 project_not_found, matching every other cron route.
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/validate", project.ID), map[string]any{"name": "Inspect", "definition": daemontest.CronHTTPDefinition(t)})
	require.Equal(t, http.StatusNotFound, status, string(raw))
	require.Contains(t, string(raw), "project_not_found")
}
