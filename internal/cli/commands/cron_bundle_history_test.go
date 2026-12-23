package commands

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/testenv"
)

func TestCronBundleHistoricalReadBypassesCurrentSDKShape(t *testing.T) {
	project, workflow, event := cronCLIUID(t), cronCLIUID(t), cronCLIUID(t)
	definition := jsontext.Value(`{"version":1,"options":[1,9007199254740993],"steps":[]}`)
	_, err := cron.DecodeWorkflow(definition)
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"aliases":[]}`)
		case "/api/v1/projects/7/cron/workflows/" + workflow:
			require.NoError(t, json.MarshalWrite(w, map[string]any{"workflow": map[string]any{"uid": workflow, "project_id": 7, "name": "Historical", "definition_event_uid": event, "definition": definition}}))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	out, _, err := executeCronCLI(t, server.URL, nil, "export", "--workflow", workflow)
	require.NoError(t, err)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	require.Contains(t, string(b.Workflows[0].Definition), `[1,9007199254740993]`)
}

func TestCronBundleHistoricalReadUsesAPIPresence(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	id := cronCLIUID(t)
	_, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", id, "--file", cronCLIFile(t, cronCLIJob(t)))
	require.NoError(t, err)
	// Test-local row fixture: older readable shape omits enabled and violates current action admission.
	prefix := `{"version":1,"kind":"job","trigger":{"kind":"manual"},"action":{"kind":"execute"},"issue":{"kind":"per-run","title":"Inspect"},"overlap":"forbid","catchup":"skip","options":{"padding":"`
	suffix := `"}}`
	historical := prefix + strings.Repeat("x", cron.DefinitionLimit-len(prefix)-len(suffix)) + suffix
	_, err = env.DB.ExecContext(t.Context(), `UPDATE cron_jobs SET definition_json=$1 WHERE uid=$2`, historical, id)
	require.NoError(t, err)
	shown, _, err := executeCronCLI(t, env.URL, nil, "job", "show", id)
	require.NoError(t, err)
	var response struct {
		Job struct {
			Definition jsontext.Value `json:"definition"`
		} `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(shown), &response))
	require.Contains(t, string(response.Job.Definition), `"enabled":false`, "the existing API supplies current field presence")
	require.Greater(t, len(response.Job.Definition), cron.DefinitionLimit)
	out, _, err := executeCronCLI(t, env.URL, nil, "export", "--job", id)
	require.NoError(t, err)
	var b cron.Bundle
	require.NoError(t, json.Unmarshal([]byte(out), &b))
	require.JSONEq(t, string(response.Job.Definition), string(b.Jobs[0].Definition))
}

func TestCronBundleRejectsOversizedDaemonResponse(t *testing.T) {
	previous := cronBundleResponseLimit
	cronBundleResponseLimit = 64
	t.Cleanup(func() { cronBundleResponseLimit = previous })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 65)))
	}))
	t.Cleanup(server.Close)
	daemon, err := newCronBundleDaemon(cli.DaemonAPI{BaseURL: server.URL, Client: server.Client()})
	require.NoError(t, err)
	_, _, err = daemon.Read(t.Context(), 7, "job", "")
	require.ErrorContains(t, cronBundleCLIError(err), "exceeds size limit")
}

func TestCronBundleRejectsRedirectWithoutFollowing(t *testing.T) {
	followed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	t.Cleanup(server.Close)
	daemon, err := newCronBundleDaemon(cli.DaemonAPI{BaseURL: server.URL, Client: server.Client()})
	require.NoError(t, err)
	_, _, err = daemon.Read(t.Context(), 7, "job", "")
	require.ErrorContains(t, cronBundleCLIError(err), "do not accept redirects")
	require.False(t, followed)
}

func TestCronBundleProjectLoadsResolvedProjectDirectly(t *testing.T) {
	clitest.ResetFlags(t)
	t.Chdir(t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects/resolve":
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project","uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV"},"aliases":[]}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	project, err := cronBundleProject(t.Context(), nil, cli.DaemonAPI{Ctx: t.Context(), BaseURL: server.URL, Client: server.Client()}, false)
	require.NoError(t, err)
	require.Equal(t, "01ARZ3NDEKTSV4RRFFQ69G5FAV", project.UID)
}

func TestCronBundleExportRejectsFutureJobBeforeFollowingReference(t *testing.T) {
	project, job, workflow := cronCLIUID(t), cronCLIUID(t), cronCLIUID(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"aliases":[]}`)
		case "/api/v1/projects/7/cron/jobs/" + job:
			_, _ = fmt.Fprintf(w, `{"job":{"uid":%q,"name":"future","definition":{"version":2,"action":{"workflow_uid":%q}}}}`, job, workflow)
		default:
			t.Errorf("unexpected request before rejecting version: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	out, _, err := executeCronCLI(t, server.URL, nil, "export", "--job", job)
	require.ErrorContains(t, err, "unsupported job version")
	require.ErrorContains(t, err, job)
	require.Empty(t, out)
}

func TestCronBundleExportAllIdentifiesInvalidDefinition(t *testing.T) {
	for _, kind := range []string{"job", "workflow"} {
		future := `{"version":2}`
		if kind == "workflow" {
			future = `{"version":2,"steps":[]}`
		}
		for _, document := range []string{future, `{"version":"invalid"}`, `null`} {
			t.Run(kind+document, func(t *testing.T) {
				project, id := cronCLIUID(t), cronCLIUID(t)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/health":
						_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.112.0","schema_version":1,"version":"test","uptime":"1s"}`)
					case "/api/v1/projects":
						_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
					case "/api/v1/projects/7":
						_, _ = io.WriteString(w, `{"aliases":[]}`)
					case "/api/v1/projects/7/cron/jobs", "/api/v1/projects/7/cron/workflows":
						key := "jobs"
						if strings.HasSuffix(r.URL.Path, "workflows") {
							key = "workflows"
						}
						if key == kind+"s" {
							_, _ = fmt.Fprintf(w, `{%q:[{"uid":%q,"name":"bad","definition":%s}]}`, key, id, document)
						} else {
							_, _ = fmt.Fprintf(w, `{%q:[]}`, key)
						}
					default:
						t.Errorf("unexpected route %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(server.Close)
				out, _, err := executeCronCLI(t, server.URL, nil, "export", "--all")
				require.ErrorContains(t, err, kind)
				require.ErrorContains(t, err, id)
				require.Empty(t, out)
			})
		}
	}
}

func TestCronBundleExportAllUsesHeldCatalogFromDaemon(t *testing.T) {
	for _, held := range []string{`,"held_workflow_uids":["01ARZ3NDEKTSV4RRFFQ69G5FAV"]`, ``} {
		t.Run("held"+held, func(t *testing.T) {
			project := cronCLIUID(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.112.0","schema_version":1,"version":"test","uptime":"1s"}`)
				case "/api/v1/projects":
					_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
				case "/api/v1/projects/7":
					_, _ = io.WriteString(w, `{"aliases":[]}`)
				case "/api/v1/projects/7/cron/jobs":
					_, _ = io.WriteString(w, `{"jobs":[]}`)
				case "/api/v1/projects/7/cron/workflows":
					_, _ = fmt.Fprintf(w, `{"workflows":[]%s}`, held)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			file := filepath.Join(t.TempDir(), "backup.json")
			require.NoError(t, os.WriteFile(file, []byte("previous archive\n"), 0o600))
			_, _, err := executeCronCLI(t, server.URL, nil, "export", "--all", "--output", file)
			raw, readErr := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
			require.NoError(t, readErr)
			if held == "" {
				require.NoError(t, err)
				require.Contains(t, string(raw), "kata.cron.bundle")
				return
			}
			require.ErrorContains(t, err, "01ARZ3NDEKTSV4RRFFQ69G5FAV")
			require.Equal(t, "previous archive\n", string(raw))
		})
	}
}

func TestCronBundleExportAllNeedsDaemonThatReportsHeldWorkflows(t *testing.T) {
	project := cronCLIUID(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/health":
			_, _ = io.WriteString(w, `{"ok":true,"api_schema_version":"0.111.0","schema_version":1,"version":"test","uptime":"1s"}`)
		case "/api/v1/projects":
			_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"aliases":[]}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "backup.json")
	require.NoError(t, os.WriteFile(file, []byte("previous archive\n"), 0o600))
	_, _, err := executeCronCLI(t, server.URL, nil, "export", "--all", "--output", file)
	require.ErrorContains(t, err, "daemon API 0.112.0 or newer")
	raw, readErr := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, readErr)
	require.Equal(t, "previous archive\n", string(raw))
}

func TestCronBundleExportJobFailsWhenWorkflowMissing(t *testing.T) {
	project, job, workflow := cronCLIUID(t), cronCLIUID(t), cronCLIUID(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/projects":
			_, _ = fmt.Fprintf(w, `{"projects":[{"id":7,"name":"spoke-project","uid":%q}]}`, project)
		case "/api/v1/projects/7":
			_, _ = io.WriteString(w, `{"aliases":[]}`)
		case "/api/v1/projects/7/cron/jobs/" + job:
			_, _ = fmt.Fprintf(w, `{"job":{"uid":%q,"name":"Nightly","definition":{"version":1,"action":{"kind":"execute","workflow_uid":%q}}}}`, job, workflow)
		case "/api/v1/projects/7/cron/workflows/" + workflow:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"workflow not found"}}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	file := filepath.Join(t.TempDir(), "backup.json")
	require.NoError(t, os.WriteFile(file, []byte("previous archive\n"), 0o600))
	out, _, err := executeCronCLI(t, server.URL, nil, "export", "--job", job, "--output", file)
	require.ErrorContains(t, err, "workflow not found")
	require.Empty(t, out)
	raw, readErr := os.ReadFile(file) //nolint:gosec // G304: export path is test-owned under t.TempDir.
	require.NoError(t, readErr)
	require.Equal(t, "previous archive\n", string(raw))
}
