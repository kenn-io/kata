package federation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func TestRelayReceiptRevisionClientPreflight(t *testing.T) {
	for _, capable := range []bool{false, true} {
		t.Run(map[bool]string{false: "old", true: "aware"}[capable], func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if capable {
						w.Header().Set(feddb.EventFeaturesHeader, "relay_receipt_revision_v1")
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
			batch := db.RelayBatch{Stream: db.RelayStreamReceipt, Envelopes: []db.RelayEnvelope{{SourceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV:" + strings.Repeat("a", 64)}}}
			_, err = client.AcceptRelayDeliveries(t.Context(), 42, batch)
			if capable {
				require.NoError(t, err)
				require.Equal(t, 1, writes)
			} else {
				require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				require.Zero(t, writes)
			}
		})
	}
}
