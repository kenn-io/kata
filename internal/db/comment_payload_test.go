package db

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/transcript"
)

func TestCommentPayloadMarshalsInWireOrder(t *testing.T) {
	p := CreateCommentParams{
		ReplyToUID: "parent", ReplyKind: "reply", Author: "writer", Teammate: "helper",
		Body: "note", IdempotencyKey: "key", IdempotencyFingerprint: "fingerprint",
	}
	const prefix = `{"reply_to_uid":"parent","reply_kind":"reply","comment_uid":"comment","author":"writer","teammate":"helper",`
	const suffix = `"body":"note","created_at":"2026-05-23T12:00:00.000Z","idempotency_key":"key","idempotency_fingerprint":"fingerprint"}`
	payload, err := p.MarshalEventPayload("comment", "2026-05-23T12:00:00.000Z")
	require.NoError(t, err)
	require.Equal(t, prefix+suffix, string(payload))
	p.Transcript = &transcript.Transcript{Agent: "example", SessionID: "one"}
	payload, err = p.MarshalEventPayload("comment", "2026-05-23T12:00:00.000Z")
	require.NoError(t, err)
	require.Equal(t, prefix+`"transcript":{"agent":"example","session_id":"one"},`+suffix, string(payload))
}
