package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/db"
)

type receiptPushStore struct {
	db.Storage
	pending bool
}

func (s *receiptPushStore) PendingRelayDeliveries(_ context.Context, _, stream string, _ int) ([]db.RelayEnvelope, error) {
	if stream != db.RelayStreamReceipt || !s.pending {
		return nil, nil
	}
	return []db.RelayEnvelope{{Sequence: 2, Stream: stream}}, nil
}

func (s *receiptPushStore) RelayAcknowledgedThrough(context.Context, string, int64, string) (int64, error) {
	return 1, nil
}

func (s *receiptPushStore) AckRelayDeliveries(_ context.Context, _ string, _ int64, _ string, _ int64, _ string) error {
	s.pending = false
	return nil
}

func TestRelayReceiptPushDoesNotRequireEventPrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var batch db.RelayBatch
		require.NoError(t, json.NewDecoder(r.Body).Decode(&batch))
		if batch.After > 0 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":400,"error":{"code":"relay_invalid","message":"relay offer skips the accepted prefix"}}`))
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(db.RelayAcceptance{Through: 2, Digest: "receipt-digest"}))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(t.Context(), server.URL, "test-token", clientpkg.Opts{})
	require.NoError(t, err)
	store := &receiptPushStore{pending: true}
	binding := db.FederationBinding{RelayConfig: &db.RelayBindingConfig{BindingUID: "binding", ResetEpoch: 1}}
	err = syncRelayPushEvents(t.Context(), store, db.Project{Name: "example-project"}, binding, 42, client, nil, nil, &relaySyncTurn{})
	require.NoError(t, err)
	require.False(t, store.pending)
}
