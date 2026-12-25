package federation

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestCommentDisplayClientWaitsForPeerUpgrade(t *testing.T) {
	upgraded, writes := false, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if upgraded {
				w.Header().Set(feddb.EventFeaturesHeader, feddb.CommentDisplayEventFeature)
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		writes++
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(t.Context(), server.URL, "fixture-token", clientpkg.Opts{})
	require.NoError(t, err)
	events := []api.FederationIngestEventEnvelope{{Type: "issue.snapshot", Payload: jsontext.Value(`{"comments":[{"teammate":"route","attributed_teammate":"writer"}]}`)}}
	_, err = client.IngestProjectEvents(t.Context(), 42, events)
	require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
	require.Zero(t, writes)
	upgraded = true
	_, err = client.IngestProjectEvents(t.Context(), 42, events)
	require.NoError(t, err)
	require.Equal(t, 1, writes)
}
