package db

import (
	"encoding/json/jsontext"
	"time"

	"go.kenn.io/kata/internal/notification"
)

// RepeatedImportEventType is the event a hub writes for a winning repeated
// adoption snapshot. Its payload is the whole issue as the copy had it: every
// field, the label set, the metadata and the comments, with the copy's
// updated_at. The hub decides that the copy wins when it arrives, and writes
// the event with the snapshot's clock, so replay applies it where the snapshot
// would have been. A reader needs RepeatedAdoptionEventFeature to replay it.
const RepeatedImportEventType = notification.RepeatedImportEventType

// RepeatedImportComment is one comment of a RepeatedImportEventType payload.
type RepeatedImportComment struct {
	AttributedTeammate jsontext.Value `json:"attributed_teammate,omitzero"`
	CommentUID         string         `json:"comment_uid"`
	Author             string         `json:"author"`
	Teammate           string         `json:"teammate,omitempty"`
	Body               string         `json:"body"`
	CreatedAt          string         `json:"created_at"`
	EditedAt           string         `json:"edited_at,omitempty"`
	ReplyToUID         string         `json:"reply_to_uid,omitempty"`
	ReplyKind          string         `json:"reply_kind,omitempty"`
}

// RepeatedImportPayload is the payload of a RepeatedImportEventType event.
type RepeatedImportPayload struct {
	Title               string                    `json:"title"`
	Body                string                    `json:"body"`
	Owner               *string                   `json:"owner"`
	AssignmentExpiresOn *string                   `json:"assignment_expires_on"`
	Priority            *int64                    `json:"priority"`
	Status              string                    `json:"status,omitempty"`
	ClosedReason        *string                   `json:"closed_reason"`
	ClosedAt            *string                   `json:"closed_at"`
	DeletedAt           *string                   `json:"deleted_at"`
	Metadata            map[string]jsontext.Value `json:"metadata"`
	Labels              []string                  `json:"labels"`
	Comments            []RepeatedImportComment   `json:"comments"`
	UpdatedAt           string                    `json:"updated_at"`
}

// timestampBefore reports whether timestamp a is earlier than b. An empty a is
// earlier than any b, and nothing is earlier than an empty b.
func timestampBefore(a, b string) bool {
	if b == "" {
		return false
	}
	if a == "" {
		return true
	}
	left, leftErr := time.Parse(time.RFC3339Nano, a)
	right, rightErr := time.Parse(time.RFC3339Nano, b)
	if leftErr != nil || rightErr != nil {
		return a < b
	}
	return left.Before(right)
}
