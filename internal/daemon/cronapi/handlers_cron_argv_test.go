package cronapi_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronWorkflowArgvHTTPRoundTripAndRejections(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, env, "example-project")
	base := fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID)

	wantArgv := []string{
		"/usr/bin/env",
		"",
		"  spaces  ",
		"café 🚀",
		`quotes 'single' "double"`,
		"$(whoami) | cat && echo > /dev/null",
		"line1\nline2",
	}
	wfUID := daemontest.CronHTTPUID(t)
	createBody := map[string]any{
		"actor": "operator",
		"name":  "Literal argv workflow",
		"definition": map[string]any{
			"version": 1,
			"steps": []map[string]any{
				{"key": "literal", "kind": "argv", "argv": wantArgv},
				{"key": "shell", "kind": "argv", "argv": []string{"sh", "-c", `printf '%s' "$1"`, "--", "ok"}, "after": []string{"literal"}},
			},
		},
	}

	// Validate route accepts valid argv workflow and preserves exact argv.
	status, raw := daemontest.CronHTTP(t, env, http.MethodPost, base+"/validate", createBody)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var validation api.CronValidationResult
	require.NoError(t, json.Unmarshal(raw, &validation))
	require.True(t, validation.Valid, "%s", raw)
	require.Empty(t, validation.Errors)

	// Create via stable-UID PUT, read back via show and list, then archive and restore.
	status, raw = daemontest.CronHTTP(t, env, http.MethodPut, base+"/"+wfUID, createBody)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var created struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	require.Equal(t, wantArgv, created.Workflow.Definition.Steps[0].Argv)
	require.Equal(t, []string{"sh", "-c", `printf '%s' "$1"`, "--", "ok"}, created.Workflow.Definition.Steps[1].Argv)

	status, raw = daemontest.CronHTTP(t, env, http.MethodGet, base+"/"+wfUID, nil)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var shown struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &shown))
	require.Equal(t, wantArgv, shown.Workflow.Definition.Steps[0].Argv)

	status, raw = daemontest.CronHTTP(t, env, http.MethodGet, base, nil)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var listed struct {
		Workflows []api.CronWorkflow `json:"workflows"`
	}
	require.NoError(t, json.Unmarshal(raw, &listed))
	require.Len(t, listed.Workflows, 1)
	require.Equal(t, wantArgv, listed.Workflows[0].Definition.Steps[0].Argv)

	// Archive and restore preserve literal argv.
	status, raw = daemontest.CronHTTP(t, env, http.MethodDelete, base+"/"+wfUID, map[string]any{"actor": "operator", "expected_event_uid": created.Workflow.DefinitionEventUID})
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var archived struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &archived))
	require.NotNil(t, archived.Workflow.DeletedAt)
	require.Equal(t, wantArgv, archived.Workflow.Definition.Steps[0].Argv)

	status, raw = daemontest.CronHTTP(t, env, http.MethodPost, base+"/"+wfUID+"/restore", map[string]any{"actor": "operator", "expected_event_uid": archived.Workflow.DefinitionEventUID})
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var restored struct {
		Workflow api.CronWorkflow `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.Nil(t, restored.Workflow.DeletedAt)
	require.Equal(t, wantArgv, restored.Workflow.Definition.Steps[0].Argv)

	// Deterministic HTTP rejection of null, empty, NUL-bearing, and mixed payloads.
	for _, tc := range []struct {
		name       string
		rawBody    string
		wantStatus int
	}{
		{"null argv array", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":null}]}}`, http.StatusBadRequest},
		{"null argv element", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":["echo",null]}]}}`, http.StatusBadRequest},
		{"empty argv array", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":[]}]}}`, http.StatusBadRequest},
		{"empty executable", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":["","arg"]}]}}`, http.StatusBadRequest},
		{"NUL byte in arg", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":["echo","a\u0000b"]}]}}`, http.StatusBadRequest},
		{"argv with command", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":["echo"],"command":"echo"}]}}`, http.StatusBadRequest},
		{"argv with prompt", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"argv","argv":["echo"],"prompt":"hi"}]}}`, http.StatusBadRequest},
		{"command with argv", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"command","command":"true","argv":["true"]}]}}`, http.StatusBadRequest},
		{"prompt with argv", `{"actor":"operator","name":"Bad","definition":{"version":1,"steps":[{"key":"a","kind":"prompt","prompt":"hi","argv":["true"]}]}}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+base, tc.rawBody, "")
			body := daemontest.ReadClose(t, resp)
			require.Equalf(t, tc.wantStatus, resp.StatusCode, "%s", body)

			// Validate endpoint must also report valid:false at document stage.
			vResp := daemontest.DoReqEnv(t, env, http.MethodPost, env.URL+base+"/validate", tc.rawBody, "")
			vBody := daemontest.ReadClose(t, vResp)
			require.Equalf(t, http.StatusOK, vResp.StatusCode, "%s", vBody)
			var vr api.CronValidationResult
			require.NoError(t, json.Unmarshal(vBody, &vr))
			require.False(t, vr.Valid, "%s", vBody)
			require.NotEmpty(t, vr.Errors)
			require.Equal(t, "document", vr.Errors[0].Stage)
		})
	}
}

func TestCronWorkflowArgvSpokeAdmission(t *testing.T) {
	argvBody := map[string]any{
		"actor": "operator",
		"name":  "Spoke argv",
		"definition": map[string]any{
			"version": 1,
			"steps":   []map[string]any{{"key": "run", "kind": "argv", "argv": []string{"/bin/echo", "ok"}}},
		},
	}

	for _, tc := range []struct {
		name        string
		hubFeatures string
		pushEnabled bool
		wantStatus  int
		wantCode    string
	}{
		{"compatible direct hub", feddb.SupportedEventFeatures, true, http.StatusCreated, ""},
		{"old hub without argv", feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronRunSummaryV2Feature, feddb.CronRunSessionsEventFeature), true, http.StatusConflict, "unsupported_event_features"},
		{"push disabled spoke", feddb.SupportedEventFeatures, false, http.StatusConflict, "federated_read_only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credStore := daemontest.NewReplicaCredentialStore()
			env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) {
				cfg.FederationCredentials = credStore
				cfg.FederationHubClient = federation.CredentialHTTPClient
			})
			project := daemontest.SeedProject(t, env, "spoke-project")
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(feddb.EventFeaturesHeader, tc.hubFeatures)
				_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q,"replay_horizon_event_id":1,"baseline_through_event_id":1}`, project.UID)
			}))
			t.Cleanup(hub.Close)
			credStore.Put(project.UID, config.FederationCredential{
				HubURL: hub.URL, HubProjectID: 42, Token: "hub-tok", Capabilities: "pull,push", AllowInsecure: true,
			})
			_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke,
				HubURL: hub.URL, HubProjectID: 42, HubProjectUID: project.UID,
				Enabled: true, PushEnabled: tc.pushEnabled, AllowInsecure: true, Actor: "operator",
			})
			require.NoError(t, err)

			before, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID), argvBody)
			require.Equalf(t, tc.wantStatus, status, "%s", raw)
			after, err := env.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			if tc.wantCode != "" {
				var errEnv api.ErrorEnvelope
				require.NoError(t, json.Unmarshal(raw, &errEnv))
				require.Equal(t, tc.wantCode, errEnv.Error.Code)
				require.Equal(t, before, after, "refused spoke write must commit no event")
			} else {
				require.Greater(t, after, before)
			}
		})
	}

	// Invalid argv body on a push-disabled spoke must fail validation (400) before spoke admission (409).
	t.Run("invalid argv fails validation before spoke admission", func(t *testing.T) {
		env := testenv.New(t, testenv.WithAuthToken("tok"))
		project := daemontest.SeedProject(t, env, "spoke-project")
		_, err := env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://daemon.example", HubProjectID: 42, HubProjectUID: project.UID,
			Enabled: true, PushEnabled: false, Actor: "operator",
		})
		require.NoError(t, err)
		status, raw := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/workflows", project.ID), map[string]any{
			"actor": "operator",
			"name":  "Invalid spoke argv",
			"definition": map[string]any{
				"version": 1,
				"steps":   []map[string]any{{"key": "run", "kind": "argv", "argv": []string{"", "x"}}},
			},
		})
		require.Equalf(t, http.StatusBadRequest, status, "%s", raw)
	})
}

func TestAdoptionAndRejoinPreflightWithArgvWorkflow(t *testing.T) {
	argvDef := cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "run", Kind: "argv", Argv: []string{"/bin/echo", ""}}}}

	t.Run("adoption refuses old hub without mutating state", func(t *testing.T) {
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID)
		require.NoError(t, err)
		_, _, err = store.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Literal", Actor: "worker", Definition: argvDef})
		require.NoError(t, err)

		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(feddb.EventFeaturesHeader, feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronRunSessionsEventFeature))
			_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
		}))
		t.Cleanup(hub.Close)
		params := daemontest.AdoptionParams(project, hub.URL)
		credentials := daemontest.NewReplicaCredentialStore()
		params.HubClientFactory = func(_ context.Context, _ config.FederationCredential) (*http.Client, error) {
			return hub.Client(), nil
		}
		_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.Contains(t, err.Error(), feddb.CronWorkflowArgvEventFeature)
		current, err := store.ProjectByID(t.Context(), project.ID)
		require.NoError(t, err)
		require.Equal(t, daemontest.ReplicaLocalProjectUID, current.UID)
		_, err = store.FederationBindingByProject(t.Context(), project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})

	t.Run("adoption succeeds on compatible hub", func(t *testing.T) {
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaLocalProjectUID)
		require.NoError(t, err)
		wf, _, err := store.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Literal", Actor: "worker", Definition: argvDef})
		require.NoError(t, err)

		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(feddb.EventFeaturesHeader, feddb.SupportedEventFeatures)
			_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
		}))
		t.Cleanup(hub.Close)
		params := daemontest.AdoptionParams(project, hub.URL)
		credentials := daemontest.NewReplicaCredentialStore()
		params.HubClientFactory = func(_ context.Context, _ config.FederationCredential) (*http.Client, error) {
			return hub.Client(), nil
		}
		_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
		require.NoError(t, err)
		adopted, err := store.CronWorkflow(t.Context(), project.ID, wf.UID)
		require.NoError(t, err)
		require.Equal(t, argvDef.Steps[0].Argv, adopted.Definition.Steps[0].Argv)
	})

	t.Run("direct rejoin refuses old hub when pending argv workflow exists", func(t *testing.T) {
		store := daemontest.OpenReplicaServiceStore(t)
		project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaHubProjectUID)
		require.NoError(t, err)
		_, _, err = store.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Literal", Actor: "worker", Definition: argvDef})
		require.NoError(t, err)

		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(feddb.EventFeaturesHeader, feddb.MergeEventFeatures(db.CronEventFeature, feddb.CronRunSessionsEventFeature))
			_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
		}))
		t.Cleanup(hub.Close)
		params := daemontest.AdoptionParams(project, hub.URL)
		params.AdoptExisting = false
		params.PushEnabled = true
		credentials := daemontest.NewReplicaCredentialStore()
		params.HubClientFactory = func(_ context.Context, _ config.FederationCredential) (*http.Client, error) {
			return hub.Client(), nil
		}
		_, err = replica.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
		require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
		require.Contains(t, err.Error(), feddb.CronWorkflowArgvEventFeature)
		_, err = store.FederationBindingByProject(t.Context(), project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})
}
