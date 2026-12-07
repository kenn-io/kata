package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCronValidateDecodedInputParity(t *testing.T) {
	f := newCronFixture(t)
	for _, name := range []string{"missing-enabled", "null-enabled", "false-enabled", "true-enabled", "null-after", "null-options", "null-workflow-options", "null-step-options"} {
		t.Run(name, func(t *testing.T) {
			resource := "job"
			definition := cronDefinition()
			switch name {
			case "missing-enabled":
				delete(definition, "enabled")
			case "null-enabled":
				definition["enabled"] = nil
			case "true-enabled":
				definition["enabled"] = true
			case "null-options":
				definition["options"] = nil
			case "null-workflow-options", "null-step-options":
				resource, definition = "workflow", cronWorkflowDefinition()
				if name == "null-workflow-options" {
					definition["options"] = nil
				} else {
					definition["steps"].([]any)[0].(map[string]any)["options"] = nil
				}
			case "null-after":
				resource, definition = "workflow", cronWorkflowDefinition()
				definition["steps"].([]any)[0].(map[string]any)["after"] = nil
			}
			savable := name == "false-enabled" || name == "true-enabled" || name == "null-after"
			created := cronCall(t, f.session, "cron_"+resource+"_create", map[string]any{"uid": cronNewUID(t, f.session), "name": name, "definition": definition})
			require.Equal(t, !savable, created.IsError, "%s: %s", name, string(mustJSON(t, created.Content)))
			result := cronOK(t, f.session, "cron_"+resource+"_validate", map[string]any{"name": name, "definition": definition})
			require.Equal(t, savable, result["valid"], "%s: %+v", name, result)
			if !savable {
				first := result["errors"].([]any)[0].(map[string]any)
				require.Equal(t, "document", first["stage"])
				return
			}
			saved := created.StructuredContent.(map[string]any)[resource].(map[string]any)
			require.JSONEq(t, string(mustJSON(t, saved["definition"])), string(mustJSON(t, result["definition"])))
			if resource == "job" {
				require.Equal(t, name == "true-enabled", result["definition"].(map[string]any)["enabled"])
				if name != "true-enabled" {
					require.Equal(t, "paused", result["warnings"].([]any)[0].(map[string]any)["code"])
				}
			}
		})
	}
}
