package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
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

func TestInboxWakeTitleDependencies(t *testing.T) {
	projection := newInboxProjection()
	projection.observe(7, api.InboxRequest{IssueUID: "visible"}, true)
	snapshot := inboxSnapshot{projection: projection}
	event := func(uid *string, payload string) StreamMsg {
		return NewEventMsg(7, db.Event{ProjectID: 7, IssueUID: uid, Type: "issue.updated", Payload: payload})
	}
	title := `{"title":"new","old_title":"old","updated_at":"now"}`
	require.False(t, inboxWakeMayMatter(snapshot, event(new("unrelated"), title), 7, "reader"))
	require.True(t, inboxWakeMayMatter(snapshot, event(new("visible"), title), 7, "reader"))
	require.True(t, inboxWakeMayMatter(inboxSnapshot{projection: projection, restricted: true}, event(new("unrelated"), title), 7, "reader"))
	for _, payload := range []string{`{}`, `{"title":"new"}`, `{"title":"new","old_title":"old","updated_at":"now","owner":null}`, `{"title":null,"old_title":"old","updated_at":"now"}`} {
		require.True(t, inboxWakeMayMatter(snapshot, event(new("unrelated"), payload), 7, "reader"))
	}
	require.True(t, inboxWakeMayMatter(snapshot, event(nil, title), 7, "reader"))
}
