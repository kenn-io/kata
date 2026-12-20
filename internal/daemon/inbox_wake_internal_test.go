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
	require.False(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(ctx)}, event(other), 7, "reader"))
	restricted := db.WithAuthorizedProjects(ctx, []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV"})
	require.True(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(restricted)}, event(other), 7, "reader"))
	require.True(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(ctx)}, event(own), 7, "reader"))
	require.True(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(ctx)}, event(`{"diff":null}`), 7, "reader"))
	require.True(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(ctx)}, NewResetMsg(7, 0), 7, "reader"))
	require.True(t, inboxWakeMayMatter(inboxSnapshot{restricted: notificationReadRestricted(ctx)}, NewEventMsg(8, db.Event{Type: "issue.moved"}), 7, "reader"))
}
