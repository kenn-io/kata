package feddb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// Workflow event membership follows the declared registry, so every declared
// workflow type is fenced and no other declared type is.
func TestWorkflowDefinitionEventFollowsRegistry(t *testing.T) {
	workflows := 0
	for _, declared := range db.FederationEventTypes {
		isWorkflow := strings.HasPrefix(declared.Name, "cron.workflow.")
		assert.Equal(t, isWorkflow, db.WorkflowDefinitionEvent(declared.Name), declared.Name)
		if !isWorkflow {
			continue
		}
		workflows++
		argv, err := payloadHasArgvWorkflow(declared.Name, `{"definition":{"version":1,"steps":[{"kind":"argv"}]}}`)
		require.NoError(t, err, declared.Name)
		assert.True(t, argv, declared.Name)
	}
	require.NotZero(t, workflows)
	assert.False(t, db.WorkflowDefinitionEvent("cron.workflow.undeclared"))
}
