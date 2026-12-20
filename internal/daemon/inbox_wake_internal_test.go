package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// Independent metadata writes do not change a recipient's authorized inbox.
// Unknown payloads and events affecting that recipient remain conservative.
func TestInboxWakeSkipsOtherRecipientMetadata(t *testing.T) {
	event := func(payload string) StreamMsg {
		return NewEventMsg(7, db.Event{ProjectID: 7, Type: "issue.metadata_updated", Payload: payload})
	}
	ctx := t.Context()
	other := `{"diff":{"` + notification.MetadataKey("other") + `":{"from":null,"to":{"from":"sender","message":"work"}}}}`
	own := `{"diff":{"` + notification.MetadataKey("reader") + `":{"from":null,"to":{"from":"sender","message":"work"}}}}`
	require.False(t, inboxWakeMayMatter(ctx, event(other), 7, "reader", nil))
	restricted := db.WithAuthorizedProjects(ctx, []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	require.True(t, inboxWakeMayMatter(restricted, event(other), 7, "reader", nil))
	require.True(t, inboxWakeMayMatter(ctx, event(own), 7, "reader", nil))
	require.True(t, inboxWakeMayMatter(ctx, event(`{"diff":null}`), 7, "reader", nil))
	require.True(t, inboxWakeMayMatter(ctx, NewResetMsg(7, 0), 7, "reader", nil))
	require.True(t, inboxWakeMayMatter(ctx, NewEventMsg(8, db.Event{Type: "issue.moved"}), 7, "reader", nil))
}
