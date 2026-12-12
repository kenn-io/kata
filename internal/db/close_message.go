package db

import (
	"encoding/json/jsontext"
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

// CloseMessageEventTypes are the issue events the fold reads a status from.
// An issue.moved event carries the snapshot a moved issue's history starts
// from when its earlier events are out of reach.
var CloseMessageEventTypes = []string{
	"issue.created", "issue.snapshot", "issue.updated", "issue.closed", "issue.reopened", "issue.moved",
}

// EffectiveCloseMessages folds the status history of several issues and
// returns, per issue UID, the message of the issue.closed event its closed
// status still rests on. An issue reopened since is absent, and so is one
// opened or closed again by a status change that is no close event (a
// provider sync, an import): as on show, such an issue has no effective close.
func EffectiveCloseMessages(events []Event) map[string]string {
	fold := make([]FoldEvent, 0, len(events))
	closePayloads := map[string]string{}
	for _, event := range events {
		issueUID := EventIssueUID(event.IssueUID)
		if issueUID == "" {
			continue
		}
		fold = append(fold, FoldEvent{
			UID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID: event.ProjectUID, IssueUID: issueUID,
			Type: event.Type, Actor: event.Actor,
			HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
			CreatedAt: event.CreatedAt.UTC().Format(EventTimestampFormat),
			Payload:   jsontext.Value(event.Payload),
		})
		if event.Type == "issue.closed" {
			closePayloads[event.UID] = event.Payload
		}
	}
	messages := map[string]string{}
	for issueUID, issue := range FoldEvents(fold).Issues {
		payload, ok := closePayloads[issue.StatusIntentUID]
		if issue.Status != "closed" || !ok {
			continue
		}
		var decoded struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(payload), &decoded); err != nil || decoded.Message == "" {
			continue
		}
		messages[issueUID] = decoded.Message
	}
	return messages
}
