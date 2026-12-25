package feddb

import (
	"encoding/json/jsontext"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

func testEvent(eventType string, n int64, payload string) db.FoldEvent {
	return db.FoldEvent{
		UID:               fmt.Sprintf("event-%03d", n),
		OriginInstanceUID: "spoke-a",
		ProjectUID:        "project-1",
		IssueUID:          "issue-1",
		Type:              eventType,
		Actor:             "agent",
		HLCPhysicalMS:     n,
		HLCCounter:        0,
		CreatedAt:         "2026-05-23T12:00:00.000Z",
		Payload:           jsontext.Value(payload),
	}
}
