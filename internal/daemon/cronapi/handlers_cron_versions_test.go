package cronapi_test

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/jsonl"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronDefinitionVersionsRoutes(t *testing.T) {
	env := testenv.New(t, testenv.WithAuthToken("tok"), func(cfg *httpd.Config) { cfg.EmbeddingProfile = httpd.EmbeddingProfile("restricted") })
	project := daemontest.SeedProject(t, env, "example-project")
	other := daemontest.SeedProject(t, env, "other-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, Name: "Inspect", Definition: daemontest.CronHTTPDefinition(t), Actor: "operator"})
	require.NoError(t, err)
	workflow, _, err := env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, Name: "Inspect workflow", Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}}, Actor: "operator"})
	require.NoError(t, err)
	for _, tc := range []struct{ kind, uid string }{{"jobs", job.UID}, {"workflows", workflow.UID}} {
		path := fmt.Sprintf("/api/v1/projects/%d/cron/%s/%s/versions", project.ID, tc.kind, tc.uid)
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, path, nil)
		require.Equalf(t, http.StatusOK, status, "%s", raw)
		var page struct {
			Versions []struct {
				EventUID  string `json:"event_uid"`
				Operation string `json:"operation"`
				Actor     string `json:"actor"`
				Current   bool   `json:"current"`
			} `json:"versions"`
			Next string `json:"next_before_event_uid"`
		}
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Len(t, page.Versions, 1)
		require.True(t, page.Versions[0].Current)
		require.Equal(t, "created", page.Versions[0].Operation)
		require.Equal(t, "operator", page.Versions[0].Actor)
		require.Empty(t, page.Next)
		for _, suffix := range []string{"?limit=-1", "?limit=101", "?before_event_uid=invalid", "?before_event_uid=" + daemontest.CronHTTPUID(t)} {
			status, _ := daemontest.CronHTTP(t, env, http.MethodGet, path+suffix, nil)
			require.Equal(t, http.StatusBadRequest, status, suffix)
		}
		status, raw = daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/%s/%s/versions", other.ID, tc.kind, tc.uid), nil)
		require.Equalf(t, http.StatusNotFound, status, "%s", raw)
		status, _ = daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/%s/%s/versions", project.ID, tc.kind, daemontest.CronHTTPUID(t)), nil)
		require.Equal(t, http.StatusNotFound, status)
	}
	job, _, err = env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: project.ID, UID: job.UID, Name: job.Name, Actor: "archiver", Definition: job.Definition, ExpectedEventUID: job.DefinitionEventUID, Deleted: true})
	require.NoError(t, err)
	workflow, _, err = env.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{ProjectID: project.ID, UID: workflow.UID, Name: workflow.Name, Actor: "archiver", Definition: workflow.Definition, ExpectedEventUID: workflow.DefinitionEventUID, Deleted: true})
	require.NoError(t, err)
	for _, tc := range []struct{ kind, uid string }{{"jobs", job.UID}, {"workflows", workflow.UID}} {
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/%s/%s/versions", project.ID, tc.kind, tc.uid), nil)
		require.Equal(t, http.StatusOK, status)
		var page db.CronVersionPage
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Len(t, page.Versions, 2)
		require.Equal(t, "deleted", page.Versions[0].Operation)
		require.True(t, page.Versions[0].Current)
		require.NotNil(t, page.Versions[0].DeletedAt)
	}
	_, _, err = env.DB.RemoveProject(t.Context(), db.RemoveProjectParams{ProjectID: project.ID, Actor: "operator", Force: true})
	require.NoError(t, err)
	for _, tc := range []struct{ kind, uid string }{{"jobs", job.UID}, {"workflows", workflow.UID}} {
		status, raw := daemontest.CronHTTP(t, env, http.MethodGet, fmt.Sprintf("/api/v1/projects/%d/cron/%s/%s/versions", project.ID, tc.kind, tc.uid), nil)
		require.Equal(t, http.StatusNotFound, status)
		var envelope struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &envelope))
		require.Equal(t, "project_not_found", envelope.Error.Code)
	}
}

func TestCronDefinitionVersionsAllowsNullWorkflowDefinition(t *testing.T) {
	source := testenv.New(t, testenv.WithAuthToken("tok"))
	project := daemontest.SeedProject(t, source, "example-project")
	workflow, _, err := source.DB.PutCronWorkflow(t.Context(), db.PutCronWorkflow{
		ProjectID:  project.ID,
		Name:       "Inspect workflow",
		Definition: cron.WorkflowDefinition{Version: 1, Steps: []cron.WorkflowStep{{Key: "inspect", Kind: "command", Command: "true"}}},
		Actor:      "operator",
	})
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, jsonl.Export(t.Context(), source.DB, &exported, jsonl.ExportOptions{IncludeDeleted: true}))

	var rewritten bytes.Buffer
	scanner := bufio.NewScanner(&exported)
	rewroteEvent := false
	for scanner.Scan() {
		line := bytes.Clone(scanner.Bytes())
		var env jsonl.Envelope
		if err := json.Unmarshal(line, &env); err == nil {
			switch env.Kind {
			case jsonl.KindCronWorkflow:
				continue
			case jsonl.KindEvent:
				var event db.EventExport
				require.NoError(t, json.Unmarshal(env.Data, &event))
				if event.Type == "cron.workflow.created" {
					var payload db.CronDefinitionEvent
					require.NoError(t, json.Unmarshal(event.Payload, &payload))
					payload.Definition = jsontext.Value(`null`)
					event.Payload, err = json.Marshal(payload)
					require.NoError(t, err)
					event.ContentHash, err = db.EventContentHash(db.EventHashInput{
						UID:               event.UID,
						OriginInstanceUID: event.OriginInstanceUID,
						ProjectUID:        project.UID,
						IssueUID:          event.IssueUID,
						RelatedIssueUID:   event.RelatedIssueUID,
						Type:              event.Type,
						Actor:             event.Actor,
						HLCPhysicalMS:     event.HLCPhysicalMS,
						HLCCounter:        event.HLCCounter,
						CreatedAt:         event.CreatedAt,
						Payload:           event.Payload,
					})
					require.NoError(t, err)
					env.Data, err = json.Marshal(event)
					require.NoError(t, err)
					line, err = json.Marshal(env)
					require.NoError(t, err)
					rewroteEvent = true
				}
			}
		}
		rewritten.Write(line)
		rewritten.WriteByte('\n')
	}
	require.NoError(t, scanner.Err())
	require.True(t, rewroteEvent)

	restored := testenv.New(t, testenv.WithAuthToken("tok"))
	require.NoError(t, jsonl.Import(t.Context(), &rewritten, restored.DB))

	path := fmt.Sprintf("/api/v1/projects/%d/cron/workflows/%s/versions", project.ID, workflow.UID)
	status, raw := daemontest.CronHTTP(t, restored, http.MethodGet, path, nil)
	require.Equalf(t, http.StatusOK, status, "%s", raw)
	var page struct {
		Versions []struct {
			EventUID   string         `json:"event_uid"`
			Operation  string         `json:"operation"`
			Definition jsontext.Value `json:"definition"`
			Current    bool           `json:"current"`
		} `json:"versions"`
	}
	require.NoError(t, json.Unmarshal(raw, &page))
	require.Len(t, page.Versions, 1)
	require.Equal(t, workflow.DefinitionEventUID, page.Versions[0].EventUID)
	require.Equal(t, "created", page.Versions[0].Operation)
	require.Equal(t, "null", string(page.Versions[0].Definition))
	require.False(t, page.Versions[0].Current)
}
