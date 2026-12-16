package db

import (
	"crypto/sha256"
	"fmt"
)

// ClaimNextReadyKeyDigest scopes a retry key to the operation and original
// project, so merging projects cannot make one receipt shadow another.
// Only the digest travels in replicated assignment payloads.
func ClaimNextReadyKeyDigest(projectUID, key string) string {
	if key == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte("claimNextReadyIssue\x00"+projectUID+"\x00"+key)))
}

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
	case "issue.assigned":
		return "'issue.assigned'", nil
	case "issue.closed":
		return "'issue.closed'", nil
	case "issue.commented":
		return "'issue.commented'", nil
	default:
		return "", fmt.Errorf("idempotency lookup: unsupported event type %q", eventType)
	}
}

// IdempotentMutationPredicate restricts receipt lookups on events AS e.
// A replicated assignment must never reserve a local selection key, even
// if its issue has since been materialized. Filter before choosing the
// newest event so an import cannot shadow an earlier local assignment.
func IdempotentMutationPredicate(eventType string) (string, error) {
	literal, err := IdempotentMutationTypeLiteral(eventType)
	if err != nil {
		return "", err
	}
	predicate := "e.type = " + literal
	if eventType == "issue.assigned" {
		predicate += ` AND e.issue_id IS NOT NULL AND e.origin_instance_uid = (SELECT value FROM meta WHERE key = 'instance_uid')`
	}
	return predicate, nil
}
