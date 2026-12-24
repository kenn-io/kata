package eventapi

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// Independent metadata writes do not change a recipient's authorized inbox.
// Unknown payloads and events affecting that recipient remain conservative.
func TestInboxWakeSkipsOtherRecipientMetadata(t *testing.T) {
	event := func(payload string) httpd.StreamMsg {
		return httpd.NewEventMsg(7, db.Event{ProjectID: 7, Type: "issue.metadata_updated", Payload: payload})
	}
	ctx := t.Context()
	other := `{"diff":{"` + notification.MetadataKey("other") + `":{"from":null,"to":{"from":"sender","message":"work"}}}}`
	own := `{"diff":{"` + notification.MetadataKey("reader") + `":{"from":null,"to":{"from":"sender","message":"work"}}}}`
	require.False(t, inboxWakeMayMatter(ctx, event(other), "reader", 7))
	restricted := db.WithAuthorizedProjects(ctx, []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	require.True(t, inboxWakeMayMatter(restricted, event(other), "reader", 7))
	require.True(t, inboxWakeMayMatter(ctx, event(own), "reader", 7))
	require.True(t, inboxWakeMayMatter(ctx, event(`{"diff":null}`), "reader", 7))
	require.True(t, inboxWakeMayMatter(ctx, httpd.NewResetMsg(7, 0), "reader", 7))
	require.True(t, inboxWakeMayMatter(ctx, httpd.NewEventMsg(8, db.Event{Type: "issue.moved"}), "reader", 7))
}

func TestInboxWakeSkipsCommentsInOtherProjects(t *testing.T) {
	ctx := t.Context()
	for _, kind := range []string{"issue.commented", "issue.comment_edited"} {
		msg := httpd.NewEventMsg(8, db.Event{Type: kind})
		require.False(t, inboxWakeMayMatter(ctx, msg, "reader", 7))
		require.True(t, inboxWakeMayMatter(ctx, msg, "reader", 8))
		require.True(t, inboxWakeMayMatter(ctx, msg, "reader", 0))
		require.True(t, inboxWakeMayMatter(ctx, httpd.NewEventMsg(0, db.Event{Type: kind}), "reader", 7))
	}
	require.True(t, inboxWakeMayMatter(ctx, httpd.NewEventMsg(8, db.Event{Type: "issue.reopened"}), "reader", 7))
}
