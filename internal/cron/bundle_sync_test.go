package cron

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
)

func TestBundleDefinitionsEqual(t *testing.T) {
	for _, pair := range [][2]string{
		{`{"outer":[{"n":9007199254740993,"s":"\u00e9"}],"flag":true}`, `{ "flag": true, "outer": [ { "s": "é", "n": 9007199254740993 } ] }`},
		{`{"b":2,"a":1}`, `{"a":1,"b":2}`},
	} {
		equal, err := BundleDefinitionsEqual([]byte(pair[0]), []byte(pair[1]))
		require.NoError(t, err)
		require.True(t, equal, "%s vs %s", pair[0], pair[1])
	}
	for _, pair := range [][2]string{
		{`{"n":1}`, `{"n":1.0}`},
		{`{"n":1e0}`, `{"n":1E+0}`},
		{`{"n":9007199254740992}`, `{"n":9007199254740993}`},
		{`{"a":[1,2]}`, `{"a":[2,1]}`},
	} {
		equal, err := BundleDefinitionsEqual([]byte(pair[0]), []byte(pair[1]))
		require.NoError(t, err)
		require.False(t, equal, "%s vs %s", pair[0], pair[1])
	}
}

type fakeBundleDaemon struct {
	read func(ctx context.Context, projectID int64, kind, id string) (int, []byte, error)
	put  func(ctx context.Context, projectID int64, kind, id string, body BundlePutBody) (int, []byte, error)
}

func (f fakeBundleDaemon) Read(ctx context.Context, projectID int64, kind, id string) (int, []byte, error) {
	return f.read(ctx, projectID, kind, id)
}

func (f fakeBundleDaemon) Put(ctx context.Context, projectID int64, kind, id string, body BundlePutBody) (int, []byte, error) {
	return f.put(ctx, projectID, kind, id, body)
}

func TestImportBundleExistingEnablementMatrix(t *testing.T) {
	const eventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB8"
	const projectUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	project := BundleProject{ID: 7, UID: projectUID, Name: "target-project"}

	for _, sourceEnabled := range []bool{false, true} {
		for _, destEnabled := range []bool{false, true} {
			for _, tc := range []struct {
				replace, keepEnabled bool
			}{
				{false, false},
				{false, true},
				{true, false},
				{true, true},
			} {
				name := fmt.Sprintf("src=%t/dst=%t/rep=%t/keep=%t", sourceEnabled, destEnabled, tc.replace, tc.keepEnabled)
				t.Run(name, func(t *testing.T) {
					b := bundlePlanFixture(t)
					job, err := ParseJob(b.Jobs[0].Definition)
					require.NoError(t, err)
					job.Enabled = sourceEnabled
					b.Jobs[0].Definition, err = json.Marshal(job)
					require.NoError(t, err)

					plan, err := PlanBundle(b, BundleTarget{ProjectUID: projectUID, KeepEnabled: tc.keepEnabled})
					require.NoError(t, err)
					plannedJob := plan.Jobs[0]

					destJob, err := ParseJob(plannedJob.Definition)
					require.NoError(t, err)
					destJob.Enabled = destEnabled
					destRaw, err := json.Marshal(destJob, json.Deterministic(true))
					require.NoError(t, err)

					current := map[string]any{
						"uid":                  plannedJob.UID,
						"project_id":           project.ID,
						"name":                 plannedJob.Name,
						"definition_event_uid": eventUID,
						"definition":           jsontext.Value(destRaw),
					}
					finalEnabled := destEnabled
					allowWrites := false
					daemon := fakeBundleDaemon{
						read: func(context.Context, int64, string, string) (int, []byte, error) {
							raw, err := json.Marshal(map[string]any{"job": current})
							return http.StatusOK, raw, err
						},
						put: func(_ context.Context, _ int64, _ string, _ string, body BundlePutBody) (int, []byte, error) {
							require.True(t, allowWrites, "dry-run must not call Put")
							if body.Expected == "" {
								raw, err := json.Marshal(map[string]any{"error": map[string]any{"code": "cron_conflict", "message": "conflict", "data": map[string]any{"current": current}}})
								return http.StatusConflict, raw, err
							}
							require.Equal(t, eventUID, body.Expected)
							var written JobDefinition
							require.NoError(t, json.Unmarshal(body.Definition, &written))
							finalEnabled = written.Enabled
							resp := map[string]any{
								"job": map[string]any{
									"uid":                  plannedJob.UID,
									"project_id":           project.ID,
									"name":                 body.Name,
									"definition_event_uid": eventUID,
									"definition":           body.Definition,
								},
							}
							raw, err := json.Marshal(resp)
							return http.StatusOK, raw, err
						},
					}

					wantEnabled := destEnabled
					if tc.replace && tc.keepEnabled {
						wantEnabled = sourceEnabled
					}
					wantOutcome := "unchanged"
					if wantEnabled != destEnabled {
						wantOutcome = "replaced"
					}

					singlePlan := ImportPlan{Jobs: []PlannedDefinition{plannedJob}, KeepEnabled: plan.KeepEnabled}
					dryReport, err := ImportBundle(t.Context(), daemon, project, singlePlan, BundleImportOptions{Replace: tc.replace, DryRun: true, Actor: "operator"})
					require.NoError(t, err)
					require.Equal(t, wantOutcome, dryReport.Items[0].Outcome)

					allowWrites = true
					report, err := ImportBundle(t.Context(), daemon, project, singlePlan, BundleImportOptions{Replace: tc.replace, Actor: "operator"})
					require.NoError(t, err)
					require.Equal(t, wantOutcome, report.Items[0].Outcome)
					require.Equal(t, wantEnabled, finalEnabled)
				})
			}
		}
	}
}

func TestImportBundleRejectsMismatchedIdentityAndMissingProject(t *testing.T) {
	const eventUID = "01ARZ3NDEKTSV4RRFFQ69G5FB8"
	const projectUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	project := BundleProject{ID: 7, UID: projectUID, Name: "target-project"}
	b := bundlePlanFixture(t)
	plan, err := PlanBundle(b, BundleTarget{ProjectUID: projectUID})
	require.NoError(t, err)
	entry := plan.Workflows[0]

	t.Run("conflict identity mismatch blocks CAS replace", func(t *testing.T) {
		puts := 0
		daemon := fakeBundleDaemon{
			put: func(context.Context, int64, string, string, BundlePutBody) (int, []byte, error) {
				puts++
				raw, err := json.Marshal(map[string]any{"error": map[string]any{"code": "cron_conflict", "message": "conflict", "data": map[string]any{"current": map[string]any{"uid": bundleTestUID, "project_id": project.ID, "name": "Other", "definition_event_uid": eventUID, "definition": entry.Definition}}}})
				return http.StatusConflict, raw, err
			},
		}
		report, err := ImportBundle(t.Context(), daemon, project, plan, BundleImportOptions{Replace: true, Actor: "operator"})
		require.Error(t, err)
		require.Len(t, report.Items, 1)
		require.Equal(t, "conflict", report.Items[0].Outcome)
		require.Equal(t, 1, puts)
	})

	t.Run("2xx write with wrong UID is uncertain", func(t *testing.T) {
		daemon := fakeBundleDaemon{
			put: func(context.Context, int64, string, string, BundlePutBody) (int, []byte, error) {
				raw, err := json.Marshal(map[string]any{"workflow": map[string]any{"uid": bundleTestUID}})
				return http.StatusOK, raw, err
			},
		}
		report, err := ImportBundle(t.Context(), daemon, project, plan, BundleImportOptions{Actor: "operator"})
		require.Error(t, err)
		require.Len(t, report.Items, 1)
		require.Equal(t, "uncertain", report.Items[0].Outcome)
	})

	t.Run("unfollowed redirect on initial PUT fails and stops further writes", func(t *testing.T) {
		puts := 0
		daemon := fakeBundleDaemon{
			put: func(context.Context, int64, string, string, BundlePutBody) (int, []byte, error) {
				puts++
				return http.StatusTemporaryRedirect, []byte("redirected"), nil
			},
		}
		report, err := ImportBundle(t.Context(), daemon, project, plan, BundleImportOptions{Actor: "operator"})
		require.Error(t, err)
		var respErr *BundleResponseError
		require.ErrorAs(t, err, &respErr)
		require.Equal(t, http.StatusTemporaryRedirect, respErr.Status)
		require.Equal(t, err.Error(), report.Error)
		require.Len(t, report.Items, 1)
		require.Equal(t, "workflow", report.Items[0].Kind)
		require.Equal(t, "failed", report.Items[0].Outcome)
		require.Equal(t, 1, puts)
	})

	t.Run("unfollowed redirect on CAS replace fails and stops further writes", func(t *testing.T) {
		puts := 0
		daemon := fakeBundleDaemon{
			put: func(_ context.Context, _ int64, _ string, _ string, body BundlePutBody) (int, []byte, error) {
				puts++
				if body.Expected == "" {
					raw, err := json.Marshal(map[string]any{"error": map[string]any{
						"code":    "cron_conflict",
						"message": "conflict",
						"data": map[string]any{"current": map[string]any{
							"uid":                  entry.UID,
							"project_id":           project.ID,
							"name":                 "Different name",
							"definition_event_uid": eventUID,
							"definition":           entry.Definition,
						}},
					}})
					return http.StatusConflict, raw, err
				}
				return http.StatusFound, []byte("redirected"), nil
			},
		}
		report, err := ImportBundle(t.Context(), daemon, project, plan, BundleImportOptions{Replace: true, Actor: "operator"})
		require.Error(t, err)
		var respErr *BundleResponseError
		require.ErrorAs(t, err, &respErr)
		require.Equal(t, http.StatusFound, respErr.Status)
		require.Equal(t, err.Error(), report.Error)
		require.Len(t, report.Items, 1)
		require.Equal(t, "workflow", report.Items[0].Kind)
		require.Equal(t, "failed", report.Items[0].Outcome)
		require.Equal(t, 2, puts)
	})

	for _, code := range []string{"not_found", "project_not_found"} {
		t.Run("dry-run/"+code, func(t *testing.T) {
			daemon := fakeBundleDaemon{
				read: func(context.Context, int64, string, string) (int, []byte, error) {
					return http.StatusNotFound, []byte(fmt.Sprintf(`{"error":{"code":%q,"message":"missing"}}`, code)), nil
				},
			}
			var item PlannedDefinition
			item.UID = bundleTestUID
			report, err := ImportBundle(t.Context(), daemon, project, ImportPlan{Jobs: []PlannedDefinition{item}}, BundleImportOptions{DryRun: true, Actor: "operator"})
			require.Len(t, report.Items, 1)
			if code == "not_found" {
				require.NoError(t, err)
				require.Equal(t, "created", report.Items[0].Outcome)
			} else {
				require.Error(t, err)
				require.Equal(t, "failed", report.Items[0].Outcome)
			}
		})
	}
}

func TestNewBundleDaemonRoutesRawResponsesAndLimits(t *testing.T) {
	const definitionUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	type response struct {
		status int
		body   string
	}
	type request struct {
		method, path string
		err          error
	}
	responses := make(chan response, 1)
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		requests <- request{r.Method, r.URL.Path, err}
		next := <-responses
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(server.Close)
	client, err := generated.NewDefaultClient(server.URL)
	require.NoError(t, err)
	d := NewBundleDaemon(client)

	for _, tc := range []struct{ kind, id, path, body string }{
		{"job", "", "/api/v1/projects/7/cron/jobs", `{"jobs":[]}`},
		{"job", definitionUID, "/api/v1/projects/7/cron/jobs/" + definitionUID, `{"job":{"name":"Job fixture"}}`},
		{"workflow", "", "/api/v1/projects/7/cron/workflows", `{"workflows":[]}`},
		{"workflow", definitionUID, "/api/v1/projects/7/cron/workflows/" + definitionUID, `{"workflow":{"uid":"` + definitionUID + `","project_id":7,"name":"Historical","definition_event_uid":"` + definitionUID + `","definition":{"version":99,"options":[1,9007199254740993],"steps":[]}}}`},
	} {
		responses <- response{http.StatusOK, tc.body}
		status, body, err := d.Read(t.Context(), 7, tc.kind, tc.id)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, []byte(tc.body), body)
		sent := <-requests
		require.NoError(t, sent.err)
		require.Equal(t, http.MethodGet, sent.method)
		require.Equal(t, tc.path, sent.path)
	}

	const denied = `{"error":{"code":"forbidden","message":"Read-only fixture"}}`
	b := bundlePlanFixture(t)
	for _, tc := range []struct {
		kind string
		def  jsontext.Value
	}{
		{"job", b.Jobs[0].Definition},
		{"workflow", b.Workflows[0].Definition},
	} {
		responses <- response{http.StatusForbidden, denied}
		status, body, err := d.Put(t.Context(), 7, tc.kind, definitionUID, BundlePutBody{Actor: "fixture-actor", Name: "Fixture", Definition: tc.def, Expected: definitionUID})
		require.NoError(t, err)
		require.Equal(t, http.StatusForbidden, status)
		require.Equal(t, []byte(denied), body)
		sent := <-requests
		require.NoError(t, sent.err)
		require.Equal(t, http.MethodPut, sent.method)
		require.Equal(t, "/api/v1/projects/7/cron/"+tc.kind+"s/"+definitionUID, sent.path)
	}
}
