package db

import "fmt"

// IdempotentMutationTypeLiteral returns the SQL string literal for an issue
// event type that carries idempotency receipts. Receipt lookups write the type
// into the statement instead of binding it, so the planner can prove a partial
// index predicate such as type = 'issue.closed' even for a generic prepared
// plan. Only the fixed types below are accepted, so no caller input reaches
// the SQL text.
func IdempotentMutationTypeLiteral(eventType string) (string, error) {
	switch eventType {
	case "issue.created":
		return "'issue.created'", nil
	case "issue.closed":
		return "'issue.closed'", nil
	case "issue.commented":
		return "'issue.commented'", nil
	default:
		return "", fmt.Errorf("idempotency lookup: unsupported event type %q", eventType)
	}
}
