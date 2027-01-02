package mcpserver

import (
	"encoding/json"
	"encoding/json/jsontext"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	kataclient "go.kenn.io/kata/pkg/client"
)

func TestMCPMetadataPreservesLargeIntegers(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "kata_db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	daemonServer := daemon.NewServer(httpd.Config{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { require.NoError(t, daemonServer.Close()) })
	httpServer := httptest.NewServer(daemonServer.Handler())
	t.Cleanup(httpServer.Close)
	apiClient, err := kataclient.NewWithHTTPClient(httpServer.URL, httpServer.Client())
	require.NoError(t, err)
	session := connectTestServerWithOptions(t, Options{
		Client: apiClient, ProjectID: project.ID, ProjectName: project.Name,
		Actor: "agent", Version: "test",
	})

	callRaw := func(name, rawArgs string) (string, map[string]any) {
		t.Helper()
		result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      name,
			Arguments: json.RawMessage(rawArgs),
		})
		require.NoError(t, callErr)
		require.NotEmpty(t, result.Content)
		text, ok := result.Content[0].(*sdkmcp.TextContent)
		require.True(t, ok, "expected text content for %s", name)
		require.False(t, result.IsError, "tool %s failed: %s", name, text.Text)
		var decoded map[string]any
		dec := json.NewDecoder(strings.NewReader(text.Text))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&decoded))
		return text.Text, decoded
	}

	const (
		largeID1 = "9007199254740993"
		largeID2 = "9007199254740997"
		negLarge = "-9007199254740993"
		nanoTS   = "1766640000123456789"
	)

	// 1. kata_create writes exact numbers and kata_show / kata_brief read them back verbatim.
	_, created := callRaw("kata_create", `{
		"title": "Order sync",
		"idempotency_key": "large-int-create",
		"metadata": {
			"order_id": `+largeID1+`,
			"ts_ns": `+nanoTS+`,
			"nested": {"ids": [`+negLarge+`, `+largeID2+`]}
		}
	}`)
	ref := created["issue"].(map[string]any)["ref"].(string)

	issue, err := store.IssueByShortID(t.Context(), project.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Contains(t, string(issue.Metadata), largeID1)
	require.Contains(t, string(issue.Metadata), nanoTS)
	require.Contains(t, string(issue.Metadata), negLarge)
	require.Contains(t, string(issue.Metadata), largeID2)

	showText, _ := callRaw("kata_show", `{"ref": "`+ref+`"}`)
	require.Contains(t, showText, largeID1)
	require.Contains(t, showText, nanoTS)
	require.Contains(t, showText, negLarge)
	require.Contains(t, showText, largeID2)

	briefText, _ := callRaw("kata_brief", `{"ref": "`+ref+`"}`)
	require.Contains(t, briefText, largeID1)
	require.Contains(t, briefText, nanoTS)

	// 2. kata_set_metadata writes exact numbers and preserves them on read.
	callRaw("kata_set_metadata", `{
		"ref": "`+ref+`",
		"patch": {"order_id": `+largeID2+`, "event_ns": `+nanoTS+`}
	}`)
	issue, err = store.IssueByShortID(t.Context(), project.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Contains(t, string(issue.Metadata), largeID2)
	showText, _ = callRaw("kata_show", `{"ref": "`+ref+`"}`)
	require.Contains(t, showText, largeID2)

	// 3. kata_edit metadata merge patch writes exact numbers.
	callRaw("kata_edit", `{
		"ref": "`+ref+`",
		"metadata": {"edit_order_id": `+largeID1+`}
	}`)
	issue, err = store.IssueByShortID(t.Context(), project.ID, ref, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Contains(t, string(issue.Metadata), largeID1)
	showText, _ = callRaw("kata_show", `{"ref": "`+ref+`"}`)
	require.Contains(t, showText, `"edit_order_id":`+largeID1)

	// 4. kata_recurrence_update (create & patch) and kata_recurrences preserve exact numbers.
	recCreateText, recCreated := callRaw("kata_recurrence_update", `{
		"action": "create",
		"dtstart": "2027-01-10",
		"rrule": "FREQ=WEEKLY",
		"timezone": "UTC",
		"initial_issue_ref": "`+ref+`",
		"template": {
			"title": "Weekly order audit",
			"metadata": {"order_id": `+largeID1+`, "ts_ns": `+nanoTS+`}
		}
	}`)
	require.Contains(t, recCreateText, largeID1)
	require.Contains(t, recCreateText, nanoTS)
	rec := recCreated["recurrence"].(map[string]any)
	recUID := rec["uid"].(string)
	recRev := rec["revision"].(json.Number).String()

	storedRec, err := store.GetRecurrenceByUID(t.Context(), recUID)
	require.NoError(t, err)
	require.Contains(t, string(storedRec.TemplateMetadata), largeID1)
	require.Contains(t, string(storedRec.TemplateMetadata), nanoTS)

	recPatchText, _ := callRaw("kata_recurrence_update", `{
		"action": "patch",
		"uid": "`+recUID+`",
		"revision": `+recRev+`,
		"template_patch": {
			"metadata": {"order_id": `+largeID2+`}
		}
	}`)
	require.Contains(t, recPatchText, largeID2)
	storedRec, err = store.GetRecurrenceByUID(t.Context(), recUID)
	require.NoError(t, err)
	require.Contains(t, string(storedRec.TemplateMetadata), largeID2)

	recListText, _ := callRaw("kata_recurrences", `{"uid": "`+recUID+`"}`)
	require.Contains(t, recListText, largeID2)

	// 5. kata_project_update and kata_project_show / kata_projects preserve exact numbers.
	allSession := connectTestServerWithOptions(t, Options{
		Client: apiClient, Scope: NewAllScope(), Actor: "agent", Version: "test",
	})
	callAllRaw := func(name, rawArgs string) string {
		t.Helper()
		result, callErr := allSession.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      name,
			Arguments: json.RawMessage(rawArgs),
		})
		require.NoError(t, callErr)
		require.NotEmpty(t, result.Content)
		text, ok := result.Content[0].(*sdkmcp.TextContent)
		require.True(t, ok, "expected text content for %s", name)
		require.False(t, result.IsError, "tool %s failed: %s", name, text.Text)
		return text.Text
	}
	projUpdateText := callAllRaw("kata_project_update", `{
		"project": "`+project.Name+`",
		"action": "metadata",
		"metadata": {"account_id": `+largeID1+`}
	}`)
	require.Contains(t, projUpdateText, largeID1)
	storedProj, err := store.ProjectByID(t.Context(), project.ID)
	require.NoError(t, err)
	require.Contains(t, string(storedProj.Metadata), largeID1)

	projShowText := callAllRaw("kata_project_show", `{"project": "`+project.Name+`"}`)
	require.Contains(t, projShowText, largeID1)
	projListText := callAllRaw("kata_projects", `{}`)
	require.Contains(t, projListText, largeID1)

	// 6. Direct store metadata written outside MCP is read back verbatim by kata_show.
	directIssue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID, Title: "Direct metadata", Author: "cli-user",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: directIssue.ID, Actor: "cli-user",
		Patch: map[string]jsontext.Value{
			"order_id": jsontext.Value(largeID1),
			"ts_ns":    jsontext.Value(nanoTS),
		},
	})
	require.NoError(t, err)
	directShowText, _ := callRaw("kata_show", `{"ref": "`+directIssue.ShortID+`"}`)
	require.Contains(t, directShowText, `"order_id":`+largeID1)
	require.Contains(t, directShowText, `"ts_ns":`+nanoTS)
}
