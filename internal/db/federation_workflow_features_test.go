package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Workflow event membership follows the declared registry, so every declared
// workflow type is fenced and no other declared type is.
func TestWorkflowDefinitionEventFollowsRegistry(t *testing.T) {
	workflows := 0
	for _, declared := range federationEventTypes {
		isWorkflow := strings.HasPrefix(declared.name, "cron.workflow.")
		assert.Equal(t, isWorkflow, workflowDefinitionEvent(declared.name), declared.name)
		if !isWorkflow {
			continue
		}
		workflows++
		argv, err := payloadHasArgvWorkflow(declared.name, `{"definition":{"version":1,"steps":[{"kind":"argv"}]}}`)
		require.NoError(t, err, declared.name)
		assert.True(t, argv, declared.name)
	}
	require.NotZero(t, workflows)
	assert.False(t, workflowDefinitionEvent("cron.workflow.undeclared"))
}

// Argv is the only step a peer can opt into; anything else this version cannot
// decode is held for every peer.
func TestClassifyRetainedWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name, definition string
		argv, held       bool
	}{
		{name: "command", definition: `{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`},
		{name: "argv", definition: `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["true"]}]}`, argv: true},
		{name: "kind-only argv", definition: `{"version":1,"steps":[{"key":"literal","kind":"argv"}]}`, argv: true},
		{name: "escaped argv", definition: `{"version":1,"steps":[{"key":"literal","kind":"\u0061rgv","\u0061rgv":["true"]}]}`, argv: true},
		{name: "later version", definition: `{"version":2,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`, held: true},
		{name: "unknown step kind", definition: `{"version":1,"steps":[{"key":"later","kind":"future"}]}`, held: true},
		{name: "null steps", definition: `{"version":1,"steps":null}`, held: true},
		{name: "argv beside unknown step kind", definition: `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["true"]},{"key":"later","kind":"future","after":["literal"]}]}`, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv, err := classifyRetainedWorkflow("cron.workflow.updated", `{"definition":`+tc.definition+`}`)
			if tc.held {
				require.ErrorIs(t, err, ErrHeldWorkflowEvidence)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.argv, argv)
		})
	}
}
