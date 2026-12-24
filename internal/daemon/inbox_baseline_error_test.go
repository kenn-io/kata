package daemon_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testenv"
)

type failingInboxStore struct {
	db.Storage
	failure error
}

func (s failingInboxStore) ListAllIssues(context.Context, db.ListAllIssuesParams) ([]db.Issue, error) {
	return nil, s.failure
}

func TestInboxStreamBaselineError(t *testing.T) {
	store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	for _, tc := range []struct {
		name    string
		failure error
		status  int
		code    string
	}{
		{"mapped", api.NewError(503, "access_unavailable", "access unavailable", "", nil), 503, "access_unavailable"},
		{"internal", errors.New("private failure"), 500, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := testenv.NewServer(httpd.Config{DB: failingInboxStore{store, tc.failure}, Broadcaster: httpd.NewEventBroadcaster()})
			t.Cleanup(func() { _ = service.Close() })
			server := httptest.NewServer(service.Handler())
			t.Cleanup(server.Close)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/events/stream?for=reader", nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode, string(body))
			require.Contains(t, string(body), tc.code)
		})
	}
}

type flipInboxStore struct {
	db.Storage
	flipped *atomic.Bool
}

func (s flipInboxStore) ListAllIssues(ctx context.Context, p db.ListAllIssuesParams) ([]db.Issue, error) {
	rows, err := s.Storage.ListAllIssues(ctx, p)
	s.flipped.Store(true)
	return rows, err
}

type flipInboxHost struct {
	flipped *atomic.Bool
	failure error
}

func (h flipInboxHost) Authorize(_ context.Context, r httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	if r.Operation.ID == "listInbox" && h.flipped.Load() {
		return httpd.HostAccessDecision{}, h.failure
	}
	return httpd.HostAccessDecision{Revalidate: func(context.Context) error { return nil }, TransactionFence: func(context.Context, db.Transaction) error { return nil }}, nil
}
func TestInboxStreamBaselineFinalAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		status  int
		code    string
	}{
		{"denied", httpd.ErrHostAccessDenied, 404, "not_found"},
		{"unavailable", errors.New("private failure"), 503, "access_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := sqlitestore.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			var flipped atomic.Bool
			service := testenv.NewServer(httpd.Config{DB: flipInboxStore{store, &flipped}, Broadcaster: httpd.NewEventBroadcaster(), HostAccess: flipInboxHost{&flipped, tc.failure}})
			t.Cleanup(func() { _ = service.Close() })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := httpd.WithPrincipal(r.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Subject: "host-user", Actor: "agent"})
				service.Handler().ServeHTTP(w, r.WithContext(ctx))
			}))
			t.Cleanup(server.Close)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/events/stream?for=reader", nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.True(t, flipped.Load(), "baseline was read; status=%d body=%s", resp.StatusCode, body)
			require.Equal(t, tc.status, resp.StatusCode, string(body))
			require.Contains(t, string(body), tc.code)
		})
	}
}
