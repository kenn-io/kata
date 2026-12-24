package notification_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/notification"
)

func TestFormatInboxReplyKeepsMessageText(t *testing.T) {
	for _, tc := range []struct{ name, message, want string }{
		{"plain text", "Please review", "latest: reply c:new by lead/worker: Please review"},
		{"generated note", "latest: reply c:old by lead/worker", "latest: reply c:new by lead/worker"},
		{"note with text", "latest: reply c:old by lead/worker: Please review", "latest: reply c:new by lead/worker: Please review"},
		{"text that starts the same way", "latest: build failed", "latest: reply c:new by lead/worker: latest: build failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := notification.FormatInboxReply(notification.Value{
				From: "lead", Teammate: "worker", Kind: "reply", Re: "uid", Message: tc.message,
			}, "c:new")
			assert.Equal(t, tc.want, got.Message)
		})
	}
}
