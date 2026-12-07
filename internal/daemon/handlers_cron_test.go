package daemon_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func cronHTTP(t *testing.T, env *testenv.Env, method, path string, body any) (int, []byte) {
	t.Helper()
	raw := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		raw = string(encoded)
	}
	response := doReqEnv(t, env, method, env.URL+path, raw, "")
	return response.StatusCode, readClose(t, response)
}
func cronHTTPUID(t *testing.T) string {
	t.Helper()
	value, err := uid.New()
	require.NoError(t, err)
	return value
}
func cronHTTPDefinition(_ *testing.T) cron.JobDefinition {
	return cron.JobDefinition{Version: 1, Kind: "job", Enabled: true, Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 60}, Action: cron.Action{Kind: "execute", Prompt: "Inspect"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Inspection result"}, Overlap: "forbid", Catchup: "all", Options: []byte(`{"model":"example"}`)}
}

func TestCronNativePushDisabledSpokeWriteHint(t *testing.T) {
	for _, operation := range []string{"create", "update", "delete", "restore"} {
		t.Run(operation, func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			project := seedProject(t, env, "spoke-project")
			parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Periodic work", Author: "operator"})
			require.NoError(t, err)
			definition := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true,
				Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200},
				Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
				Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review service"}, Overlap: "allow", Catchup: "all"}
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
			method := http.MethodPost
			body := map[string]any{"actor": "operator", "name": "Periodic review", "definition": definition}
			if operation != "create" {
				job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Periodic review", Actor: "operator", Definition: definition})
				require.NoError(t, err)
				if operation == "restore" {
					job, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, UID: job.UID, ExpectedEventUID: job.DefinitionEventUID, Name: job.Name, Definition: job.Definition, Actor: "operator", Deleted: true})
					require.NoError(t, err)
				}
				body["expected_event_uid"] = job.DefinitionEventUID
				path += "/" + job.UID
				switch operation {
				case "update":
					method = http.MethodPut
				case "delete":
					method = http.MethodDelete
					delete(body, "name")
					delete(body, "definition")
				case "restore":
					path += "/restore"
					delete(body, "name")
					delete(body, "definition")
				}
			}
			binding, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID,
				Role: db.FederationRoleSpoke, HubURL: "https://daemon.example", HubProjectID: 42,
				HubProjectUID: project.UID, Enabled: true, PushEnabled: false, Actor: "operator"})
			require.NoError(t, err)
			before, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			status, raw := cronHTTP(t, env, method, path, body)
			require.Equalf(t, http.StatusConflict, status, "%s", raw)
			var response api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &response))
			require.Equal(t, "federated_read_only", response.Error.Code)
			require.Equal(t, "native recurring jobs are created and edited on the project's owning hub", response.Error.Message)
			require.Equal(t, "Run the same command against the project's owning hub, for example with --daemon <hub-name>.", response.Error.Hint)
			after, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after)
			// Ordinary adapter jobs remain writable on push-enabled spokes.
			binding.PushEnabled = true
			_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
			require.NoError(t, err)
			status, raw = cronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID),
				map[string]any{"actor": "operator", "name": "Adapter job", "definition": cronHTTPDefinition(t)})
			require.Equalf(t, http.StatusCreated, status, "%s", raw)
		})
	}
}

func TestCronNativeHubCreate(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			env := testenv.New(t, testenv.WithAuthToken("tok"))
			project := seedProject(t, env, "hub-project")
			parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Periodic work", Author: "operator"})
			require.NoError(t, err)
			binding, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "operator")
			require.NoError(t, err)
			binding.Enabled = enabled
			_, err = env.DB.UpsertFederationBinding(t.Context(), binding)
			require.NoError(t, err)
			definition := cron.JobDefinition{Version: 1, Kind: "job", Enabled: true,
				Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 7200},
				Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
				Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: parent.UID, Title: "Review service"}, Overlap: "allow", Catchup: "all"}
			status, raw := cronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID),
				map[string]any{"actor": "operator", "name": "Periodic review", "definition": definition})
			if enabled {
				require.Equalf(t, http.StatusCreated, status, "%s", raw)
			} else {
				require.Equalf(t, http.StatusConflict, status, "%s", raw)
				var response api.ErrorEnvelope
				require.NoError(t, json.Unmarshal(raw, &response))
				require.Equal(t, "federated_read_only", response.Error.Code)
				require.Equal(t, "federated spoke project is read-only\nfederated spoke operation unsupported", response.Error.Message)
				require.Empty(t, response.Error.Hint)
			}
		})
	}
}

func TestCronDefinitionAPI(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "cron-example")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
	sub := env.Broadcaster.Subscribe(daemon.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	definition := cronHTTPDefinition(t)
	body := map[string]any{"actor": "worker", "name": "Inspect", "definition": definition}
	status, raw := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, http.StatusCreated, status, "%s", raw)
	var created struct {
		Job    db.CronJob `json:"job"`
		Events []db.Event `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	require.NotEmpty(t, created.Job.UID)
	require.Len(t, created.Events, 1)
	require.JSONEq(t, string(definition.Options), string(created.Job.Definition.Options))
	require.Equal(t, []int64{created.Events[0].ID}, drainBroadcastIDs(t, sub.Ch, 50*time.Millisecond))
	path += "/" + created.Job.UID
	status, raw = cronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 200, status, "%s", raw)
	definition.Action.Prompt = "Updated content"
	body["definition"] = definition
	body["expected_event_uid"] = created.Job.DefinitionEventUID
	status, raw = cronHTTP(t, env, http.MethodPut, path, body)
	require.Equalf(t, 200, status, "%s", raw)
	var updated struct {
		Job    db.CronJob `json:"job"`
		Events []db.Event `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &updated))
	require.Len(t, updated.Events, 1)
	status, raw = cronHTTP(t, env, http.MethodPut, path, body)
	require.Equalf(t, 409, status, "%s", raw)
	require.Contains(t, string(raw), updated.Job.DefinitionEventUID, "conflict includes current definition")
	before, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	other := seedProject(t, env, "other-cron")
	status, raw = cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", other.ID, created.Job.UID), nil)
	require.Equalf(t, 404, status, "%s", raw)
	action := map[string]any{"actor": "worker", "expected_event_uid": updated.Job.DefinitionEventUID}
	status, raw = cronHTTP(t, env, http.MethodDelete, path, action)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &updated))
	require.NotNil(t, updated.Job.DeletedAt)
	action["expected_event_uid"] = updated.Job.DefinitionEventUID
	status, raw = cronHTTP(t, env, http.MethodPost, path+"/restore", action)
	require.Equalf(t, 200, status, "%s", raw)
	require.NotContains(t, string(raw), `"deleted_at"`)
	updated.Job = db.CronJob{} // Decode each response independently; absent fields do not clear reused structs.
	require.NoError(t, json.Unmarshal(raw, &updated))
	require.Nil(t, updated.Job.DeletedAt)
	after, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Greater(t, after, before)
	malformed := map[string]any{"actor": "worker", "name": "Invalid", "definition": map[string]any{"version": 99}}
	status, _ = cronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), malformed)
	require.Contains(t, []int{400, 422}, status)
}

func TestCronWorkflowAPI(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "workflow-example")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}}
	body := map[string]any{"actor": "worker", "name": "Inspect workflow", "definition": definition}
	status, raw := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 201, status, "%s", raw)
	var response struct {
		Workflow db.CronWorkflow `json:"workflow"`
		Events   []db.Event      `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Len(t, response.Events, 1)
	status, raw = cronHTTP(t, env, http.MethodGet, path, nil)
	require.Equalf(t, 200, status, "%s", raw)
	require.Contains(t, string(raw), response.Workflow.UID)
	path += "/" + response.Workflow.UID
	body["expected_event_uid"] = response.Workflow.DefinitionEventUID
	body["name"] = "Edited workflow"
	status, raw = cronHTTP(t, env, http.MethodPut, path, body)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &response))
	action := map[string]any{"actor": "worker", "expected_event_uid": response.Workflow.DefinitionEventUID}
	status, raw = cronHTTP(t, env, http.MethodDelete, path, action)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &response))
	require.NotNil(t, response.Workflow.DeletedAt)
	action["expected_event_uid"] = response.Workflow.DefinitionEventUID
	status, raw = cronHTTP(t, env, http.MethodPost, path+"/restore", action)
	require.Equalf(t, 200, status, "%s", raw)
	require.NotContains(t, string(raw), `"deleted_at"`)
	response.Workflow = db.CronWorkflow{}
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Nil(t, response.Workflow.DeletedAt)
}

func TestCronWorkflowHTTPAcceptsLargeIndentedDefinition(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "workflow-example")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	definition := jsontext.Value(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true"}],"options":{"values":[` + strings.Repeat("0,", 39999) + `0]}}`)
	require.Less(t, len(definition), cron.DefinitionLimit)
	require.NoError(t, definition.Indent(jsontext.WithIndent("  ")))
	require.Greater(t, len(definition), cron.DefinitionLimit)
	body := `{"actor":"worker","name":"Workflow","definition":` + string(definition) + `}`
	require.Less(t, len(body), 1<<20)
	for _, member := range []string{`"argv": null`, `"argv": ["true"]`} {
		invalid := strings.Replace(body, `"kind": "command"`, `"kind": "command", `+member, 1)
		response := doReqEnv(t, env, http.MethodPost, env.URL+path, invalid, "")
		raw := readClose(t, response)
		require.Equalf(t, http.StatusBadRequest, response.StatusCode, "%s", raw)
		require.Contains(t, string(raw), "argv")
	}
	response := doReqEnv(t, env, http.MethodPost, env.URL+path, body, "")
	raw := readClose(t, response)
	require.Equalf(t, http.StatusCreated, response.StatusCode, "%s", raw)
	var created struct {
		Workflow db.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	body = fmt.Sprintf(`{"actor":"worker","name":"Edited","expected_event_uid":%q,"definition":%s}`, created.Workflow.DefinitionEventUID, definition)
	response = doReqEnv(t, env, http.MethodPut, env.URL+path+"/"+created.Workflow.UID, body, "")
	raw = readClose(t, response)
	require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
}

// Validation and saving judge the same workflow: the raw argv member is
// refused by both, and size is measured on the normalized definition by both.
func TestCronWorkflowHTTPValidateAgreesWithSave(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "workflow-example")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	validate := func(definition string) db.CronValidation {
		response := doReqEnv(t, env, http.MethodPost, env.URL+path+"/validate", `{"name":"Workflow","definition":`+definition+`}`, "")
		raw := readClose(t, response)
		require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
		var out db.CronValidation
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}
	save := func(definition string) (int, []byte) {
		response := doReqEnv(t, env, http.MethodPost, env.URL+path, `{"actor":"worker","name":"Workflow","definition":`+definition+`}`, "")
		return response.StatusCode, readClose(t, response)
	}
	for _, member := range []string{`null`, `[]`} {
		definition := `{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true","argv":` + member + `}]}`
		out := validate(definition)
		require.False(t, out.Valid, member)
		require.Len(t, out.Errors, 1)
		require.Equal(t, "document", out.Errors[0].Stage)
		require.Contains(t, out.Errors[0].Message, "argv")
		status, raw := save(definition)
		require.Equalf(t, http.StatusBadRequest, status, "%s", raw)
	}
	// Escapes make the submitted definition larger than the stored limit, but
	// the normalized definition fits, as it always has on save.
	escaped := `{"version":1,"steps":[{"key":"inspect","kind":"command","command":"` + strings.Repeat(`\u0061`, 50000) + `"}]}`
	require.Greater(t, len(escaped), cron.DefinitionLimit)
	out := validate(escaped)
	require.True(t, out.Valid, "%v", out.Errors)
	status, raw := save(escaped)
	require.Equalf(t, http.StatusCreated, status, "%s", raw)
}

func TestCronWorkflowHTTPRejectsNullArgv(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "workflow-example")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	request := func(method, target, body string) (int, []byte) {
		response := doReqEnv(t, env, method, env.URL+target, body, "")
		return response.StatusCode, readClose(t, response)
	}
	ordinary := `{"actor":"worker","name":"Workflow","definition":{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true"},{"key":"review","kind":"prompt","prompt":"Review"}]}}`
	status, raw := request(http.MethodPost, path, ordinary)
	require.Equalf(t, http.StatusCreated, status, "%s", raw)
	var created struct {
		Workflow db.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	require.NotEmpty(t, created.Workflow.UID)
	original, err := env.DB.CronWorkflow(t.Context(), project.ID, created.Workflow.UID)
	require.NoError(t, err)

	for _, operation := range []struct {
		name, method, target, body string
	}{
		{"create", http.MethodPost, path, `{"actor":"worker","name":"Rejected","definition":{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true","argv":null}]}}`},
		{"replace", http.MethodPut, path + "/" + created.Workflow.UID, fmt.Sprintf(`{"actor":"worker","name":"Rejected","expected_event_uid":%q,"definition":{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true","argv":null}]}}`, created.Workflow.DefinitionEventUID)},
	} {
		t.Run(operation.name, func(t *testing.T) {
			before, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			status, raw := request(operation.method, operation.target, operation.body)
			require.Equalf(t, http.StatusBadRequest, status, "%s", raw)
			var response api.ErrorEnvelope
			require.NoError(t, json.Unmarshal(raw, &response))
			require.Equal(t, "validation", response.Error.Code)
			require.Contains(t, response.Error.Message, "argv")
			after, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after)
			stored, err := env.DB.CronWorkflow(t.Context(), project.ID, created.Workflow.UID)
			require.NoError(t, err)
			require.Equal(t, original, stored)
			status, raw = request(http.MethodGet, path, "")
			require.Equalf(t, http.StatusOK, status, "%s", raw)
			var list struct {
				Workflows []db.CronWorkflow `json:"workflows"`
			}
			require.NoError(t, json.Unmarshal(raw, &list))
			require.Len(t, list.Workflows, 1)
		})
	}

}

func TestCronDefinitionWritePolicy(t *testing.T) {
	for _, kind := range []string{"readonly", "bootstrap", "enrollment", "identity"} {
		t.Run(kind, func(t *testing.T) {
			options := []testenv.Option{testenv.WithAuthToken("tok")}
			if kind == "readonly" {
				options = []testenv.Option{testenv.WithInsecureReadonly()}
			}
			if kind == "bootstrap" || kind == "identity" {
				options = append(options, testenv.WithRequireTokenIdentity())
			}
			env := testenv.New(t, options...)
			project := seedProject(t, env, "cron-policy")
			token := "tok"
			want := http.StatusForbidden
			if kind == "readonly" {
				token = ""
				want = http.StatusUnauthorized
			}
			if kind == "enrollment" {
				_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "operator")
				require.NoError(t, err)
				enrollment := createClaimEnrollment(t, env, project.ID, cronHTTPUID(t), "pull,push")
				token = enrollment.Token
			}
			if kind == "identity" {
				_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "example-identity-token", Actor: "credential-worker", AdminActor: db.BootstrapActor})
				require.NoError(t, err)
				token = "example-identity-token"
				want = http.StatusCreated
			}
			before, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
			headers := map[string]string{}
			if token != "" {
				headers["Authorization"] = "Bearer " + token
			}
			response, raw := envDoRaw(t, env, http.MethodPost, path, map[string]any{"actor": "supplied-worker", "name": "Inspect", "definition": cronHTTPDefinition(t)}, headers)
			require.Equalf(t, want, response.StatusCode, "%s", raw)
			if kind == "identity" {
				var value struct {
					Job    db.CronJob `json:"job"`
					Events []db.Event `json:"events"`
				}
				require.NoError(t, json.Unmarshal(raw, &value))
				require.Equal(t, "credential-worker", value.Job.Author)
				for _, event := range value.Events {
					require.Equal(t, "credential-worker", event.Actor)
				}
			} else {
				after, err := env.DB.MaxEventID(t.Context())
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
		})
	}
}

func TestCronInputPayloadWorkflowChangeAndProjectScope(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	{
		path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
		definition := cronHTTPDefinition(t)
		definition.Options = []byte(`{"inputs":{"batch":{"type":"int","min":1,"max":5}},"input_values":{"batch":8}}`)
		body := map[string]any{"actor": "worker", "name": "Inspect", "definition": definition}
		status, raw := cronHTTP(t, env, http.MethodPost, path, body)
		require.Equalf(t, 400, status, "%s", raw)
		definition.Options = []byte(`{"inputs":{"batch":{"type":"int","min":1,"max":5},"empty_default":{"type":"string","default":""},"empty_fixed":{"type":"string"},"flag":{"type":"bool","default":true},"unset":{"type":"string"}},"input_values":{"batch":3,"empty_fixed":""}}`)
		body["definition"] = definition
		status, raw = cronHTTP(t, env, http.MethodPost, path, body)
		require.Equalf(t, 201, status, "%s", raw)
		var response struct {
			Job db.CronJob `json:"job"`
		}
		require.NoError(t, json.Unmarshal(raw, &response))
		status, raw = cronHTTP(t, env, http.MethodGet, path+"/"+response.Job.UID+"/inputs", nil)
		require.Equalf(t, 200, status, "%s", raw)
		var resolved struct {
			DeclaredBy string           `json:"declared_by"`
			Inputs     []map[string]any `json:"inputs"`
		}
		require.NoError(t, json.Unmarshal(raw, &resolved))
		require.Equal(t, "job", resolved.DeclaredBy)
		require.Len(t, resolved.Inputs, 5)
		require.Equal(t, float64(3), resolved.Inputs[0]["value"])
		require.Equal(t, "job", resolved.Inputs[0]["source"])
		require.Equal(t, "", resolved.Inputs[1]["value"])
		require.Equal(t, "default", resolved.Inputs[1]["source"])
		require.Equal(t, "", resolved.Inputs[2]["value"])
		require.Equal(t, "job", resolved.Inputs[2]["source"])
		require.Equal(t, true, resolved.Inputs[3]["value"])
		require.NotContains(t, resolved.Inputs[4], "value")
	}
	other := seedProject(t, env, "other-project")
	workflows := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}, Options: []byte(`{"inputs":{"target":{"type":"enum","values":["staging","production"]}}}`)}
	body := map[string]any{"actor": "worker", "name": "Inspect", "definition": definition}
	status, raw := cronHTTP(t, env, http.MethodPost, workflows, body)
	require.Equalf(t, 201, status, "%s", raw)
	var created struct {
		Workflow db.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	job := cronHTTPDefinition(t)
	job.Action = cron.Action{Kind: "execute", WorkflowUID: created.Workflow.UID}
	jobs := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
	job.Options = []byte(`{"input_values":{"target":"production"},"adapter":{"large":9007199254740993,"number":1}}`)
	status, raw = cronHTTP(t, env, http.MethodPost, jobs, map[string]any{"actor": "worker", "name": "Inspect", "definition": job})
	require.Equalf(t, 201, status, "%s", raw)
	var result struct {
		Job api.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	definition.Options = []byte(`{"inputs":{"target":{"type":"enum","values":["staging"]}}}`)
	body["definition"] = definition
	body["expected_event_uid"] = created.Workflow.DefinitionEventUID
	status, raw = cronHTTP(t, env, http.MethodPut, workflows+"/"+created.Workflow.UID, body)
	require.Equalf(t, 200, status, "%s", raw)
	status, raw = cronHTTP(t, env, http.MethodGet, jobs+"/"+result.Job.UID+"/inputs", nil)
	require.Equalf(t, 200, status, "%s", raw)
	require.Contains(t, string(raw), "invalid_value")
	job.Enabled = false
	putJob := func(name string, def cron.JobDefinition, revision string) (int, []byte) {
		return cronHTTP(t, env, http.MethodPut, jobs+"/"+result.Job.UID, map[string]any{"actor": "worker", "name": name, "definition": def, "expected_event_uid": revision})
	}
	changed := job
	changed.Options = []byte(`{"adapter":{"number":1.0,"large":9007199254740993},"input_values":{"target":"production"}}`)
	status, _ = putJob("Inspect", changed, result.Job.DefinitionEventUID)
	require.Equal(t, 400, status)
	changed.Options = []byte(`{"adapter":{"number":1,"large":9007199254740992},"input_values":{"target":"production"}}`)
	status, _ = putJob("Inspect", changed, result.Job.DefinitionEventUID)
	require.Equal(t, 400, status)
	status, _ = putJob("Changed", job, result.Job.DefinitionEventUID)
	require.Equal(t, 400, status)
	job.Options = []byte(`{ "adapter": { "number": 1, "large": 9007199254740993 }, "input_values": { "target": "production" } }`)
	staleUID := result.Job.DefinitionEventUID
	status, raw = putJob("Inspect", job, staleUID)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &result))
	disabled := result.Job
	status, raw = putJob("Inspect", job, staleUID)
	require.Equalf(t, 409, status, "%s", raw)
	var conflict struct {
		Error struct {
			Code string `json:"code"`
			Data struct {
				Current api.CronJob `json:"current"`
			} `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &conflict))
	require.Equal(t, "cron_conflict", conflict.Error.Code)
	require.Equal(t, disabled, conflict.Error.Data.Current)
	require.NotEqual(t, staleUID, conflict.Error.Data.Current.DefinitionEventUID)
	changed = job
	changed.TimeoutSeconds++
	status, raw = putJob("Inspect", changed, disabled.DefinitionEventUID)
	require.Equalf(t, 400, status, "%s", raw)
	status, raw = putJob("Inspect", job, disabled.DefinitionEventUID)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &result))
	require.NotEqual(t, disabled.DefinitionEventUID, result.Job.DefinitionEventUID)
	require.Equal(t, disabled.Revision+1, result.Job.Revision)
	job.Enabled = true
	status, _ = putJob("Inspect", job, result.Job.DefinitionEventUID)
	require.Equal(t, 400, status)
	job.Enabled = false
	action := map[string]any{"actor": "worker", "expected_event_uid": result.Job.DefinitionEventUID}
	status, raw = cronHTTP(t, env, http.MethodDelete, jobs+"/"+result.Job.UID, action)
	require.Equalf(t, 200, status, "%s", raw)
	require.NoError(t, json.Unmarshal(raw, &result))
	action["expected_event_uid"] = result.Job.DefinitionEventUID
	status, raw = cronHTTP(t, env, http.MethodPost, jobs+"/"+result.Job.UID+"/restore", action)
	require.Equalf(t, 200, status, "%s", raw)
	status, _ = cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/inputs", other.ID, result.Job.UID), nil)
	require.Equal(t, 404, status)
}

func TestCronInputWorkflowWriteValidation(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)
	definition := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}, Options: []byte(`{"inputs":42}`)}
	body := map[string]any{"actor": "worker", "name": "Inspect", "definition": definition}
	status, _ := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equal(t, 400, status)
	definition.Options = []byte(`{}`)
	body["definition"] = definition
	status, raw := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 201, status, "%s", raw)
	var created struct {
		Workflow db.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	definition.Options = []byte(`{"inputs":42}`)
	body["definition"] = definition
	body["expected_event_uid"] = created.Workflow.DefinitionEventUID
	status, _ = cronHTTP(t, env, http.MethodPut, path+"/"+created.Workflow.UID, body)
	require.Equal(t, 400, status)
}

func TestCronNotifyInputWrites(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID)
	definition := cronHTTPDefinition(t)
	definition.Action = cron.Action{Kind: "notify", Recipient: "current-owner-or-author"}
	issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "worker"})
	require.NoError(t, err)
	definition.Issue = &cron.IssuePolicy{Kind: "existing", UID: issue.UID}
	body := map[string]any{"actor": "worker", "name": "Notify", "definition": definition}
	status, raw := cronHTTP(t, env, http.MethodPost, path, body)
	require.Equalf(t, 201, status, "%s", raw)
	var created struct {
		Job db.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	for _, options := range []string{`{"inputs":{"x":{"type":"bool"}}}`, `{"input_values":{"x":true}}`} {
		definition.Options = []byte(options)
		body["definition"] = definition
		status, _ = cronHTTP(t, env, http.MethodPost, path, body)
		require.Equal(t, 400, status)
		body["expected_event_uid"] = created.Job.DefinitionEventUID
		status, _ = cronHTTP(t, env, http.MethodPut, path+"/"+created.Job.UID, body)
		require.Equal(t, 400, status)
		delete(body, "expected_event_uid")
	}
	for _, options := range []string{`{"inputs":{"x":{"type":"bool"}}}`, `{"input_values":{"x":true}}`} {
		t.Run(options, func(t *testing.T) {
			definition := definition
			definition.Options = []byte(options)
			job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Notify", Actor: "worker", Definition: definition})
			require.NoError(t, err)
			path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", project.ID, job.UID)
			definition.Enabled = false
			put := func(def cron.JobDefinition, revision string) (int, []byte) {
				return cronHTTP(t, env, http.MethodPut, path, map[string]any{"actor": "worker", "name": job.Name, "definition": def, "expected_event_uid": revision})
			}
			status, raw := put(definition, job.DefinitionEventUID)
			require.Equalf(t, http.StatusOK, status, "%s", raw)
			var result struct {
				Job db.CronJob `json:"job"`
			}
			require.NoError(t, json.Unmarshal(raw, &result))
			definition.Enabled = true
			status, raw = put(definition, result.Job.DefinitionEventUID)
			require.Equalf(t, http.StatusBadRequest, status, "%s", raw)
		})
	}
}

// TestCronInputsArchivedWorkflowContract refuses resolution of a retained tombstone.
func TestCronInputsArchivedWorkflowContract(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	workflow, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Inspect", Actor: "worker", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}, Options: []byte(`{"inputs":{"target":{"type":"string"}}}`)}})
	require.NoError(t, err)
	definition := cronHTTPDefinition(t)
	definition.Action = cron.Action{Kind: "execute", WorkflowUID: workflow.UID}
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Actor: "worker", Definition: definition})
	require.NoError(t, err)
	job, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, UID: job.UID, Name: job.Name, Actor: "worker", Definition: definition, ExpectedEventUID: job.DefinitionEventUID, Deleted: true})
	require.NoError(t, err)
	workflow, _, err = env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, Name: workflow.Name, Actor: "worker", Definition: workflow.Definition, ExpectedEventUID: workflow.DefinitionEventUID, Deleted: true})
	require.NoError(t, err)
	status, raw := cronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s/inputs", project.ID, job.UID), nil)
	require.Equalf(t, 200, status, "%s", raw)
	require.Contains(t, string(raw), "declaration_invalid")
	var resolved struct {
		WorkflowDefinitionEventUID string `json:"workflow_definition_event_uid"`
	}
	require.NoError(t, json.Unmarshal(raw, &resolved))
	require.Equal(t, workflow.DefinitionEventUID, resolved.WorkflowDefinitionEventUID)
	definition.Options = []byte(`{"input_values":{"target":"ok"}}`)
	status, raw = cronHTTP(t, env, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", project.ID, job.UID), map[string]any{"actor": "worker", "name": job.Name, "definition": definition, "expected_event_uid": job.DefinitionEventUID})
	require.Equalf(t, 400, status, "%s", raw)
	require.Contains(t, string(raw), "referenced workflow not found")
}

func TestCronJobCreateExplainsUnsupportedCron(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := seedProject(t, env, "example-project")
	definition := cronHTTPDefinition(t)
	definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 9 L * *"}
	status, raw := cronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", project.ID), map[string]any{"actor": "operator", "name": "Periodic review", "definition": definition})
	require.Equal(t, http.StatusBadRequest, status)
	var response api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &response))
	require.Equal(t, "validation", response.Error.Code)
	require.Contains(t, response.Error.Message, "invalid cron expression")
	require.Contains(t, response.Error.Message, "L, W, and # syntax is not supported")
}
