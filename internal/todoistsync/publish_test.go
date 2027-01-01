package todoistsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

// itemAdd is the item_add command of one Sync API request.
type itemAdd struct {
	Type   string         `json:"type"`
	UUID   string         `json:"uuid"`
	TempID string         `json:"temp_id"`
	Args   map[string]any `json:"args"`
}

func readItemAdd(t *testing.T, r *http.Request) itemAdd {
	t.Helper()
	require.Equal(t, http.MethodPost, r.Method)
	var commands []itemAdd
	require.NoError(t, json.Unmarshal([]byte(r.PostFormValue("commands")), &commands))
	require.Len(t, commands, 1)
	require.Equal(t, "item_add", commands[0].Type)
	return commands[0]
}

func (c itemAdd) created(id string) map[string]any {
	return map[string]any{"sync_status": map[string]any{c.UUID: "ok"}, "temp_id_mapping": map[string]any{c.TempID: id}}
}

func TestPublishTodoist(t *testing.T) {
	var redirectRequests atomic.Int64
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectRequests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer destination.Close()
	for _, scenario := range []string{"success", "empty_body", "null_updated", "wrong_project", "refused", "drop", "400", "409", "503", "empty_response", "unmapped", "malformed", "redirect", "admission"} {
		t.Run(scenario, func(t *testing.T) {
			creates, admissions := 0, 0
			cfg := testConfig()
			row := testTask()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer fixture-secret", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				reply := func(v any) { raw, err := json.Marshal(v); require.NoError(t, err); _, _ = w.Write(raw) }
				switch r.URL.Path {
				case "/api/v1/user":
					reply(map[string]any{"id": cfg.AccountID})
				case "/api/v1/projects/" + cfg.ProjectID:
					reply(map[string]any{"id": cfg.ProjectID, "name": "Example tasks", "is_archived": false, "is_deleted": false})
				case "/api/v1/sync":
					creates++
					require.Equal(t, 1, admissions)
					body := "**世界**\nBody"
					if scenario == "empty_body" {
						body = ""
					}
					command := readItemAdd(t, r)
					require.Equal(t, map[string]any{"content": "Native 🐟 & 100%", "description": body, "project_id": cfg.ProjectID, "auto_parse_labels": false}, command.Args)
					switch scenario {
					case "drop":
						conn, _, err := w.(http.Hijacker).Hijack()
						require.NoError(t, err)
						_ = conn.Close()
						return
					case "400", "409", "503":
						status, err := strconv.Atoi(scenario)
						require.NoError(t, err)
						w.WriteHeader(status)
						_, _ = w.Write([]byte("secret diagnostic"))
						return
					case "refused":
						reply(map[string]any{"sync_status": map[string]any{command.UUID: map[string]any{"error": "secret diagnostic", "error_code": 20, "http_code": 400}}, "temp_id_mapping": map[string]any{}})
						return
					case "empty_response":
						w.WriteHeader(200)
						return
					case "malformed":
						_, _ = w.Write([]byte(`{"sync_status":`))
						return
					case "redirect":
						w.Header().Set("Location", destination.URL)
						w.WriteHeader(307)
						return
					case "unmapped":
						reply(map[string]any{"sync_status": map[string]any{command.UUID: "ok"}, "temp_id_mapping": map[string]any{}})
						return
					case "wrong_project":
						row.ProjectID = "otherproject"
					}
					reply(command.created(row.ID))
				case "/api/v1/tasks/" + row.ID:
					v := taskJSON(row)
					if scenario == "null_updated" {
						v["updated_at"] = nil
					}
					reply(v)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			cfg.APIOrigin = server.URL
			client := NewClient(ClientConfig{Daemon: config.TodoistSyncConfig{APIOrigin: server.URL, TokenEnv: "EXAMPLE_TOKEN"}, LookupEnv: func(string) (string, bool) { return "fixture-secret", true }})
			raw, err := EncodeConfig(cfg)
			require.NoError(t, err)
			session, err := NewAdapter(nil, client).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "todoist", SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(), Config: raw})
			require.NoError(t, err)
			issue := db.Issue{Title: "Native 🐟 & 100%", Body: "**世界**\nBody", Status: "open"}
			if scenario == "empty_body" {
				issue.Body = ""
			}
			remote, err := session.Create(t.Context(), issue, func(context.Context) error {
				admissions++
				if scenario == "admission" {
					return errors.New("denied")
				}
				return nil
			})
			if scenario == "success" || scenario == "empty_body" || scenario == "null_updated" {
				require.NoError(t, err)
				require.Equal(t, "task:"+row.ID, remote.ExternalID)
				require.Equal(t, "open", remote.Status)
				if scenario == "null_updated" {
					require.Nil(t, remote.SourceUpdatedAt)
				} else {
					require.Equal(t, row.UpdatedAt, *remote.SourceUpdatedAt)
				}
				restored, err := session.ReadCreated(t.Context(), remote)
				require.NoError(t, err)
				require.Equal(t, remote.ExternalID, restored.ExternalID)
				adopted, err := session.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: row.ID})
				require.NoError(t, err)
				require.Equal(t, remote.ExternalID, adopted.ExternalID)
			} else {
				require.Error(t, err)
				require.NotContains(t, err.Error(), "secret")
				_, definitive := errors.AsType[*issuesync.DefinitiveCreateError](err)
				require.Equal(t, scenario == "400" || scenario == "refused", definitive, "only a proven rejection may allow another create")
				if scenario == "wrong_project" {
					require.Equal(t, "task:"+row.ID, remote.ExternalID, "a created task keeps its ID for recovery")
				} else {
					require.Empty(t, remote.ExternalID)
				}
			}
			if scenario == "admission" {
				require.Zero(t, creates)
			} else {
				require.Equal(t, 1, creates)
			}
		})
	}
	require.Zero(t, redirectRequests.Load(), "publication redirects must not reach another origin")
}

func TestUnknownVersionChanges(t *testing.T) {
	row := testTask()
	remote := todoistPublicationObservation(testConfig(), row)
	batchFor := func(task Task) db.ImportBatchParams {
		batch, err := BuildImportBatch(testConfig(), []Task{task})
		require.NoError(t, err)
		return batch
	}
	initial := batchFor(row)
	mapping := db.ImportMapping{SourceUpdatedAt: remote.SourceUpdatedAt, SourceSnapshot: remote.SourceSnapshot}
	existing := db.Issue{Title: row.Content, Body: "Local edit", UpdatedAt: row.UpdatedAt.Add(time.Minute)}
	row.UpdatedAtUnknown = true
	t.Run("published title", func(t *testing.T) {
		task := row
		task.Content = "Renamed"
		batch := batchFor(task)
		item := batch.Items[0]
		content, newer := db.ImportedContent(batch, mapping, existing, item, db.SnapshotImport(batch, item), time.Time{})
		require.True(t, newer)
		require.Equal(t, item.Title, content.Title)
		require.Equal(t, existing.Body, content.Body)
	})
	t.Run("label alone", func(t *testing.T) {
		task := row
		task.Labels = []string{"urgent"}
		batch := batchFor(task)
		item := batch.Items[0]
		imported := mapping
		imported.SourceSnapshot = db.SnapshotImport(initial, initial.Items[0])
		require.True(t, db.ImportSourceNewer(imported, existing, item, db.SnapshotImport(batch, item)))
	})
}
