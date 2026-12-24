package commands

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

const receiptJobUID = "01J00000000000000000000001"
const receiptRevision = "01J00000000000000000000002"

func TestCronReceiptCreateUpdateRestoreAndOptIn(t *testing.T) {
	env := testenv.New(t)
	project, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	parent, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Recurring parent", Author: "operator"})
	require.NoError(t, err)

	nativeFile := cronCLIFile(t, map[string]any{
		"name": "Native review",
		"definition": map[string]any{
			"version": 1, "kind": "job", "enabled": true,
			"trigger": map[string]any{"kind": "cron", "cron": "0 * * * *", "timezone": "UTC"},
			"action":  map[string]any{"kind": "notify", "recipient": "operator"},
			"issue":   map[string]any{"kind": "per-run", "parent_uid": parent.UID, "title": "Native review"},
			"overlap": "allow", "catchup": "all",
		},
	})

	// Default output without --receipt stays unwrapped.
	plain, _, err := executeCronCLI(t, env.URL, nil, "job", "create", "--uid", receiptJobUID, "--file", nativeFile)
	require.NoError(t, err)
	require.NotContains(t, plain, "receipt_version")
	var saved struct {
		Job struct {
			DefinitionEventUID string `json:"definition_event_uid"`
		} `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(plain), &saved))

	// Update with --receipt returns a live stored_progress preview.
	out, _, err := executeCronCLI(t, env.URL, nil, "job", "update", receiptJobUID, "--expected-event-uid", saved.Job.DefinitionEventUID, "--file", nativeFile, "--receipt")
	require.NoError(t, err)
	var updated cronReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &updated))
	require.Equal(t, 1, updated.Version)
	require.Equal(t, "update", updated.Action)
	require.Equal(t, "available", updated.Diagnostics.Preview.Status)
	require.Equal(t, "stored_progress", updated.Diagnostics.Preview.Basis)
	require.Equal(t, "daemon", updated.Diagnostics.Preview.Delivery)
	require.Len(t, updated.Diagnostics.Preview.Next, 3)

	// Closed parent skips hypothetical times while preserving the update.
	require.NoError(t, json.Unmarshal(updated.Persisted, &saved))
	_, _, _, err = env.DB.CloseIssue(t.Context(), parent.ID, "wontfix", "operator", "Close parent to verify receipt skips hypothetical preview times", nil)
	require.NoError(t, err)
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "update", receiptJobUID, "--expected-event-uid", saved.Job.DefinitionEventUID, "--file", nativeFile, "--receipt")
	require.NoError(t, err)
	var closed cronReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &closed))
	require.Equal(t, "skipped", closed.Diagnostics.Preview.Status)
	require.Empty(t, closed.Diagnostics.Preview.Next)
	require.Contains(t, fmt.Sprint(closed.Warnings), "parent_closed")

	// Adapter cron create + delete + restore preserve opaque numbers and preview triggers.
	adapterUID := "01J00000000000000000000008"
	adapterBody := cronCLIJob(t)
	adapterBody.Definition.Enabled = true
	adapterBody.Definition.Trigger = cron.Trigger{Kind: "cron", Cron: "0 * * * *", Timezone: "UTC"}
	adapterFile := cronCLIFile(t, adapterBody)
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "create", "--uid", adapterUID, "--file", adapterFile, "--receipt")
	require.NoError(t, err)
	var created cronReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	require.Equal(t, "available", created.Diagnostics.Preview.Status)
	require.Equal(t, "adapter_trigger", created.Diagnostics.Preview.Basis)
	require.Contains(t, string(created.Persisted), "9007199254740993")

	require.NoError(t, json.Unmarshal(created.Persisted, &saved))
	delOut, _, err := executeCronCLI(t, env.URL, nil, "job", "delete", adapterUID, "--expected-event-uid", saved.Job.DefinitionEventUID)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(delOut), &saved))
	out, _, err = executeCronCLI(t, env.URL, nil, "job", "restore", adapterUID, "--expected-event-uid", saved.Job.DefinitionEventUID, "--receipt")
	require.NoError(t, err)
	var restored cronReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &restored))
	require.Equal(t, "restore", restored.Action)
	require.Equal(t, "available", restored.Diagnostics.Preview.Status)
	require.Len(t, restored.Diagnostics.Preview.Next, 3)
}

func TestCronReceiptFallbackQuietAndFailedMutation(t *testing.T) {
	raw := fmt.Appendf(nil, `{"job":{"uid":%q,"definition_event_uid":%q,"name":"Inspection","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"cron","cron":"0 * * * *","timezone":"UTC"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspect"},"overlap":"forbid","catchup":"all","options":{"large":9007199254740993}}}}`, receiptJobUID, receiptRevision)
	file := cronCLIFile(t, cronCLIJob(t))

	t.Run("preview failure preserves saved response", func(t *testing.T) {
		for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
			validateCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/api/v1/projects":
					_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
				case r.URL.Path == "/api/v1/projects/7":
					_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
				case strings.HasSuffix(r.URL.Path, "/validate"):
					validateCalls++
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"error":{"code":"internal","message":"boom"}}`)
				default:
					_, _ = w.Write(raw)
				}
			}))
			defer server.Close()
			out, _, err := executeCronCLI(t, server.URL, nil, "job", "create", "--uid", receiptJobUID, "--file", file, "--receipt")
			require.NoError(t, err)
			require.Equal(t, 1, validateCalls)
			var receipt cronReceipt
			require.NoError(t, json.Unmarshal([]byte(out), &receipt))
			require.Equal(t, "unavailable", receipt.Diagnostics.Preview.Status)
			require.Contains(t, string(receipt.Persisted), "9007199254740993")
			require.NotEmpty(t, receipt.Warnings)
		}
	})

	t.Run("quiet skips preview", func(t *testing.T) {
		validateCalls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects":
				_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
			case "/api/v1/projects/7":
				_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
			default:
				if r.Method == http.MethodPut {
					_, _ = w.Write(raw)
				} else {
					validateCalls++
					w.WriteHeader(http.StatusInternalServerError)
				}
			}
		}))
		defer server.Close()
		clitest.ResetFlags(t)
		cmd := clitest.NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetContext(clitest.ContextWithBaseURL(t.Context(), server.URL))
		cmd.SetArgs([]string{"--project", "spoke-project", "--quiet", "--json", "cron", "job", "create", "--uid", receiptJobUID, "--file", file, "--receipt"})
		require.NoError(t, cmd.Execute())
		require.Zero(t, validateCalls)
		var fields map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(out.Bytes(), &fields))
		require.Contains(t, string(fields["persisted"]), receiptRevision)
		var receipt cronReceipt
		require.NoError(t, json.Unmarshal(out.Bytes(), &receipt))
		require.Equal(t, "skipped", receipt.Diagnostics.Preview.Status)
	})

	t.Run("failed mutation emits no receipt", func(t *testing.T) {
		validateCalls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects":
				_, _ = io.WriteString(w, `{"projects":[{"id":7,"name":"spoke-project"}]}`)
			case "/api/v1/projects/7":
				_, _ = io.WriteString(w, `{"project":{"id":7,"name":"spoke-project"}}`)
			default:
				if r.Method != http.MethodPut {
					validateCalls++
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"code":"cron_conflict","error":"revision changed"}`)
			}
		}))
		defer server.Close()
		out, _, err := executeCronCLI(t, server.URL, nil, "job", "update", receiptJobUID, "--expected-event-uid", receiptRevision, "--file", file, "--receipt")
		require.Error(t, err)
		require.Empty(t, out)
		require.Zero(t, validateCalls)
	})
}
