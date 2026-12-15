package db

import (
	"encoding/json/v2"

	"go.kenn.io/kata/internal/transcript"
)

// MarshalEventPayload encodes issue.commented with the effective author and
// the store's timestamp. Field order and tags are part of the hashed bytes.
func (p CreateCommentParams) MarshalEventPayload(commentUID, createdAt string) ([]byte, error) {
	return json.Marshal(struct {
		ReplyToUID             string                 `json:"reply_to_uid,omitempty"`
		ReplyKind              string                 `json:"reply_kind,omitempty"`
		CommentUID             string                 `json:"comment_uid"`
		Author                 string                 `json:"author"`
		Teammate               string                 `json:"teammate,omitempty"`
		Transcript             *transcript.Transcript `json:"transcript,omitempty"`
		Body                   string                 `json:"body"`
		CreatedAt              string                 `json:"created_at"`
		IdempotencyKey         string                 `json:"idempotency_key,omitempty"`
		IdempotencyFingerprint string                 `json:"idempotency_fingerprint,omitempty"`
	}{
		ReplyToUID:             p.ReplyToUID,
		ReplyKind:              p.ReplyKind,
		CommentUID:             commentUID,
		Author:                 p.Author,
		Teammate:               p.Teammate,
		Transcript:             p.Transcript,
		Body:                   p.Body,
		CreatedAt:              createdAt,
		IdempotencyKey:         p.IdempotencyKey,
		IdempotencyFingerprint: p.IdempotencyFingerprint,
	})
}
