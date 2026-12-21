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

// EffectiveCloseMessages folds the status history of several issues and
// returns, per issue UID, the message of the issue.closed event its closed
// status still rests on. An issue reopened since is absent, and so is one
// opened or closed again by a status change that is no close event (a
// provider sync, an import, a restatement): as on show, such an issue has no
// effective close. The events of FoldStatusEventTypes are enough: their order
// alone decides which close a status rests on, and a move snapshot, the one
// other place a status is read from, only seeds a baseline before them.
func EffectiveCloseMessages(events []FoldEvent) map[string]string {
	issues := FoldEvents(events).Issues
	messages := map[string]string{}
	for _, event := range events {
		if event.Type != "issue.closed" || issues[event.IssueUID].StatusIntentUID != event.UID {
			continue
		}
		var decoded struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(event.Payload, &decoded); err == nil && decoded.Message != "" {
			messages[event.IssueUID] = decoded.Message
		}
	}
	return messages
}
