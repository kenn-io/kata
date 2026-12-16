package agentguide

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChecklistGuidance(t *testing.T) {
	for name, guide := range map[string]string{"quickstart": Quickstart(), "cli": Contract, "mcp": MCPContract} {
		for _, term := range []string{"checklist", "small steps", "child issue", "owner", "claim", "close evidence"} {
			require.Contains(t, guide, term, name)
		}
	}
}
