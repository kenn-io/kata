package db

import (
	"strings"
)

// WorkflowDefinitionEvent derives membership from the declared event registry.
func WorkflowDefinitionEvent(kind string) bool {
	return IsCronDefinitionEvent(kind) && strings.HasPrefix(kind, "cron.workflow.")
}
