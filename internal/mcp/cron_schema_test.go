package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/require"
)

// MCP tool outputSchema must describe an object, including pointer responses.
func TestCronOutputSchemasAreObjects(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{
		Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project",
		Actor: "example-agent", Version: "test", CronUsage: true, StartupSections: []string{"cron"},
	})
	result, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	foundUsage := false
	for _, tool := range result.Tools {
		if tool.Name == "kata_cron_run_usage" {
			foundUsage = true
			require.NotNil(t, tool.OutputSchema)
		}
		if tool.OutputSchema == nil {
			continue
		}
		data, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(data, &schema))
		require.Equal(t, "object", schema["type"], tool.Name)
	}
	require.True(t, foundUsage)
}

func TestCronJobInputsScalarOutputSchema(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{
		Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project",
		Actor: "example-agent", Version: "test", StartupSections: []string{"cron"},
	})
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var schema jsonschema.Schema
	found := false
	for _, tool := range listed.Tools {
		if tool.Name == "kata_cron_job_inputs" {
			data, err := json.Marshal(tool.OutputSchema)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(data, &schema))
			found = true
			break
		}
	}
	require.True(t, found)
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)
	for _, value := range []any{"text", float64(4), true} {
		require.NoError(t, resolved.Validate(map[string]any{"job_uid": "x", "definition_event_uid": "y", "declared_by": "job", "inputs": []any{map[string]any{"name": "x", "type": "int", "source": "job", "value": value}}, "errors": []any{}}))
	}
	require.Error(t, resolved.Validate(map[string]any{"job_uid": "x", "definition_event_uid": "y", "declared_by": "job", "inputs": []any{map[string]any{"name": "x", "type": "int", "source": "job", "value": map[string]any{}}}, "errors": []any{}}))
}

// MCP job reads request include=delivery, so their output schemas expose the
// optional delivery projection on job objects, while mutation responses omit
// it because mutation routes never populate delivery.
func TestCronJobOutputSchemasExposeDelivery(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{
		Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project",
		Actor: "example-agent", Version: "test", StartupSections: []string{"cron"},
	})
	result, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	wantDelivery := map[string]bool{
		"kata_cron_job":         true,
		"kata_cron_jobs":        true,
		"kata_cron_job_create":  false,
		"kata_cron_job_update":  false,
		"kata_cron_job_delete":  false,
		"kata_cron_job_pause":   false,
		"kata_cron_job_resume":  false,
		"kata_cron_job_restore": false,
	}
	var walk func(tool string, expectDelivery bool, node any) int
	walk = func(tool string, expectDelivery bool, node any) int {
		jobs := 0
		switch value := node.(type) {
		case map[string]any:
			if properties, ok := value["properties"].(map[string]any); ok && properties["definition"] != nil && properties["definition_event_uid"] != nil {
				if expectDelivery {
					require.Contains(t, properties, "delivery", tool)
				} else {
					require.NotContains(t, properties, "delivery", tool)
				}
				jobs++
			}
			for _, child := range value {
				jobs += walk(tool, expectDelivery, child)
			}
		case []any:
			for _, child := range value {
				jobs += walk(tool, expectDelivery, child)
			}
		}
		return jobs
	}
	checked := map[string]bool{}
	for _, tool := range result.Tools {
		expectDelivery, ok := wantDelivery[tool.Name]
		if !ok {
			continue
		}
		require.NotNil(t, tool.OutputSchema, tool.Name)
		data, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema any
		require.NoError(t, json.Unmarshal(data, &schema))
		checked[tool.Name] = walk(tool.Name, expectDelivery, schema) > 0
	}
	for tool := range wantDelivery {
		require.True(t, checked[tool], "checked job schema for %s", tool)
	}
}
