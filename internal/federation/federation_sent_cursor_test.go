package federation

import (
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// A reset keeps a task only if the hub cannot have received it. A lost reply
// proves nothing, but a refusal or a failed connection does.
func TestPushRecordsCreationsTheHubMayHave(t *testing.T) {
	store, project := newMoveDeliveryHub(t, "project")
	want := int64(0)
	for i, test := range []struct {
		err     error
		maySent bool
	}{
		{&net.OpError{Op: "dial", Err: io.EOF}, false},
		{&HubStatusError{StatusCode: http.StatusBadRequest}, false},
		{io.EOF, true},
		{&HubStatusError{StatusCode: http.StatusBadGateway}, true},
		{&HubStatusError{StatusCode: http.StatusBadRequest}, false},
	} {
		batch := []db.Event{{ID: int64(i + 1), Type: "issue.created"}}
		_, err := sendFederationPushBatch(t.Context(), store.DB, project[0].ID, batch, func() (api.FederationIngestEventsBody, error) {
			sent, err := store.DB.FederationSentCursor(t.Context(), project[0].ID)
			require.NoError(t, err)
			require.Equal(t, batch[0].ID, sent, "recorded before the push, so a crash cannot hide it")
			return api.FederationIngestEventsBody{}, test.err
		})
		require.ErrorIs(t, err, test.err)
		if test.maySent {
			want = batch[0].ID
		}
		sent, err := store.DB.FederationSentCursor(t.Context(), project[0].ID)
		require.NoError(t, err)
		require.Equal(t, want, sent)
	}
}
