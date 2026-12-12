package db

import (
	"encoding/json/v2"
	"strings"
)

// NormalizeCloseMessage canonicalizes close prose for duplicate-message
// detection without changing the persisted event payload.
func NormalizeCloseMessage(message string) string {
	message = strings.TrimSpace(message)
	message = strings.Join(strings.Fields(message), " ")
	message = strings.ToLower(message)
	return strings.TrimRight(message, ".?!")
}

// LatestCloseMessages folds issue.closed and issue.reopened event rows into
// the close message of each issue whose newest status event is a close. Both
// stores feed it rows ordered newest first within an issue.
type LatestCloseMessages struct {
	messages map[string]string
	seen     map[string]struct{}
}

// NewLatestCloseMessages returns a fold that writes into messages.
func NewLatestCloseMessages(messages map[string]string) *LatestCloseMessages {
	return &LatestCloseMessages{messages: messages, seen: map[string]struct{}{}}
}

// Add offers one status event row. Only the first row of an issue counts.
func (l *LatestCloseMessages) Add(issueUID, eventType, payload string) {
	if _, ok := l.seen[issueUID]; ok {
		return
	}
	l.seen[issueUID] = struct{}{}
	if eventType != "issue.closed" {
		return
	}
	var decoded struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		return
	}
	l.messages[issueUID] = decoded.Message
}
