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
		Actor: "example-agent", Version: "test", StartupSections: []string{"cron"},
	})
	result, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range result.Tools {
		if tool.OutputSchema == nil {
			continue
		}
		data, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema map[string]any
		require.NoError(t, json.Unmarshal(data, &schema))
		require.Equal(t, "object", schema["type"], tool.Name)
	}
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
// optional delivery projection on job objects.
func TestCronJobOutputSchemasExposeDelivery(t *testing.T) {
	session := connectRawTestServerWithOptions(t, Options{
		Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project",
		Actor: "example-agent", Version: "test", StartupSections: []string{"cron"},
	})
	result, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var walk func(tool string, node any) int
	walk = func(tool string, node any) int {
		jobs := 0
		switch value := node.(type) {
		case map[string]any:
			if properties, ok := value["properties"].(map[string]any); ok && properties["definition"] != nil && properties["definition_event_uid"] != nil {
				require.Contains(t, properties, "delivery", tool)
				jobs++
			}
			for _, child := range value {
				jobs += walk(tool, child)
			}
		case []any:
			for _, child := range value {
				jobs += walk(tool, child)
			}
		}
		return jobs
	}
	checked := map[string]bool{}
	for _, tool := range result.Tools {
		if tool.Name != "kata_cron_job" && tool.Name != "kata_cron_jobs" {
			continue
		}
		require.NotNil(t, tool.OutputSchema, tool.Name)
		data, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema any
		require.NoError(t, json.Unmarshal(data, &schema))
		checked[tool.Name] = walk(tool.Name, schema) > 0
	}
	require.True(t, checked["kata_cron_job"], "job read schema exposes delivery")
	require.True(t, checked["kata_cron_jobs"], "job list schema exposes delivery")
}
