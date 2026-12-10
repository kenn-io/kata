package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCronBundleRoundTrip(t *testing.T) {
	f := newCronFixture(t)
	definition := cronDefinition()
	definition["enabled"] = true
	job := cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Fixture job", "definition": definition}, "job")
	bundle := cronOK(t, f.session, "cron_export", map[string]any{"job_uids": []any{job["uid"]}})
	before, err := f.store.MaxEventID(t.Context())
	require.NoError(t, err)
	args := map[string]any{"bundle": bundle, "dry_run": true}
	cronOK(t, f.session, "cron_import", args)
	after, err := f.store.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after)

	delete(args, "dry_run")
	report := cronOK(t, f.session, "cron_import", args)
	copied := report["items"].([]any)[0].(map[string]any)
	bundle["jobs"].([]any)[0].(map[string]any)["name"] = "Changed job"
	conflict := cronCall(t, f.session, "cron_import", args)
	require.True(t, conflict.IsError)
	items := conflict.StructuredContent.(map[string]any)["items"].([]any)
	require.Equal(t, "conflict", items[0].(map[string]any)["outcome"])

	args["replace"] = true
	args["keep_enabled"] = true
	replaced := cronOK(t, f.session, "cron_import", args)
	require.Equal(t, "replaced", replaced["items"].([]any)[0].(map[string]any)["outcome"])
	shown := cronRecord(t, f.session, "cron_job", map[string]any{"uid": copied["uid"]}, "job")
	require.Equal(t, true, shown["definition"].(map[string]any)["enabled"])
}

func TestCronBundleCrossProjectMappingsAndExactNumbers(t *testing.T) {
	f := newCronFixture(t)
	source, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Source fixture", Author: "example-agent"})
	require.NoError(t, err)
	definition := cronDefinition()
	definition["action"] = map[string]any{"kind": "notify", "recipient": "example-agent/worker"}
	definition["trigger"] = map[string]any{"kind": "interval", "interval_seconds": 60}
	definition["overlap"] = "allow"
	definition["catchup"] = "latest"
	definition["issue"] = map[string]any{"kind": "per-run", "title": "Fixture", "parent_uid": source.UID}
	job := cronRecord(t, f.session, "cron_job_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Mapped job", "definition": definition}, "job")
	bundle := cronOK(t, f.session, "cron_export", map[string]any{"job_uids": []any{job["uid"]}})

	target, err := f.store.CreateProject(t.Context(), "target-project")
	require.NoError(t, err)
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Target fixture", Author: "example-agent"})
	require.NoError(t, err)
	second, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: target.ID, Title: "Second target fixture", Author: "example-agent"})
	require.NoError(t, err)

	all := connectTestServerWithOptions(t, Options{Client: f.client, Scope: NewAllScope(), Actor: "example-agent", Version: "test"})
	require.True(t, cronCall(t, all, "cron_import", map[string]any{"bundle": bundle}).IsError)
	conflict := cronCall(t, all, "cron_import", map[string]any{"project": target.Name, "bundle": bundle, "issue_mappings": map[string]string{source.UID: issue.UID, strings.ToLower(source.UID): second.UID}})
	require.True(t, conflict.IsError)
	require.Equal(t, "conflicting issue mappings for "+source.UID, conflict.Content[0].(*sdkmcp.TextContent).Text)
	mapped := cronOK(t, all, "cron_import", map[string]any{"project": target.Name, "bundle": bundle, "issue_mappings": map[string]string{strings.ToLower(source.UID): issue.ShortID}})
	copied := mapped["items"].([]any)[0].(map[string]any)
	shown := cronRecord(t, all, "cron_job", map[string]any{"project": target.Name, "uid": copied["uid"]}, "job")
	require.Equal(t, issue.UID, shown["definition"].(map[string]any)["issue"].(map[string]any)["parent_uid"])

	// Exact numbers survive MCP bundle export and import.
	workflow := cronRecord(t, f.session, "cron_workflow_create", map[string]any{"uid": cronNewUID(t, f.session), "name": "Numeric fixture", "definition": cronWorkflowDefinition()}, "workflow")
	wfBundle := cronOK(t, f.session, "cron_export", map[string]any{"workflow_uids": []any{workflow["uid"]}})
	const token = "9007199254740993"
	entry := wfBundle["workflows"].([]any)[0].(map[string]any)
	entry["definition"].(map[string]any)["options"] = json.RawMessage(`{"number":` + token + `}`)
	result := cronCall(t, f.session, "cron_import", map[string]any{"bundle": wfBundle, "replace": true})
	require.False(t, result.IsError, "%s", mustJSON(t, result))
	wfCopied := result.StructuredContent.(map[string]any)["items"].([]any)[0].(map[string]any)
	exported := cronCall(t, f.session, "cron_export", map[string]any{"workflow_uids": []any{wfCopied["uid"]}})
	require.False(t, exported.IsError)
	require.Contains(t, exported.Content[0].(*sdkmcp.TextContent).Text, token)
}

func TestCronBundleSelection(t *testing.T) {
	session := connectTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
	selection := cronCall(t, session, "cron_export", map[string]any{})
	require.True(t, selection.IsError)
	require.Contains(t, selection.Content[0].(*sdkmcp.TextContent).Text, "select jobs and/or workflows")
}
