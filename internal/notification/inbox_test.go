package notification_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/notification"
)

func TestFormatInboxReplyKeepsMessageText(t *testing.T) {
	for _, tc := range []struct{ name, message, want string }{
		{"plain text", "Please review", "latest: reply c:new by lead/worker: Please review"},
		{"generated note", "latest: reply c:abc123 by lead/worker", "latest: reply c:new by lead/worker"},
		{"note with text", "latest: reply c:abc123 by lead/worker: Please review", "latest: reply c:new by lead/worker: Please review"},
		{"same kind", "latest: reply needs clarification", "latest: reply c:new by lead/worker: latest: reply needs clarification"},
		{"different handle", "latest: reply c:other by lead/worker: details", "latest: reply c:new by lead/worker: latest: reply c:other by lead/worker: details"},
		{"longer sender", "latest: reply c:abc123 by lead/worker2", "latest: reply c:new by lead/worker: latest: reply c:abc123 by lead/worker2"},
		{"text that starts the same way", "latest: build failed", "latest: reply c:new by lead/worker: latest: build failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := notification.FormatInboxReply(notification.Value{
				From: "lead", Teammate: "worker", Kind: "reply", Re: "prefixABC123", Message: tc.message,
			}, "c:new")
			assert.Equal(t, tc.want, got.Message)
		})
	}
}
