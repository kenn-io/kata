package agentsview

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
)

func TestRecordedSessionScopeAndReopen(t *testing.T) {
	var version, price atomic.Int32
	var mu sync.Mutex
	var lookups []string
	price.Store(500000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			version.Add(1)
			_, _ = fmt.Fprint(w, `{"api_version":15}`)
			return
		}
		mu.Lock()
		lookups = append(lookups, r.URL.RequestURI())
		mu.Unlock()
		var id string
		switch r.URL.Path {
		case "/api/v1/sessions/parent/usage":
			id = "parent"
		case "/api/v1/sessions/child/usage":
			id = "child"
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"agent":"claude","session_id":%q,"has_cost":true,"has_token_data":true,"cost":{"microdollars":%d},"cost_source":"reported"}`, id, price.Load())
	}))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "claude", SessionID: "parent"}, {Agent: "claude", SessionID: "child"}}
	summary := cron.Summary{Sessions: &sessions}
	first, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 1000000, *first.CostMicrodollars)
	require.EqualValues(t, 1, version.Load())
	price.Store(1000000)
	second, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 2000000, *second.CostMicrodollars)
	require.EqualValues(t, 2, version.Load())
	// Each recorded session is read on its own path with no query, so the parent
	// price never includes the child's, on either read.
	slices.Sort(lookups)
	require.Equal(t, []string{
		"/api/v1/sessions/child/usage", "/api/v1/sessions/child/usage",
		"/api/v1/sessions/parent/usage", "/api/v1/sessions/parent/usage",
	}, lookups)
}

func TestReopenAfterMissing(t *testing.T) {
	var indexed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			_, _ = fmt.Fprint(w, `{"api_version":29}`)
			return
		}
		if !indexed.Load() {
			w.WriteHeader(404)
			_, _ = fmt.Fprint(w, notFoundBody)
			return
		}
		_, _ = fmt.Fprint(w, `{"agent":"claude","session_id":"id","has_cost":true,"has_token_data":true,"cost":{"microdollars":400000},"cost_source":"reported"}`)
	}))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "claude", SessionID: "id"}}
	summary := cron.Summary{Sessions: &sessions}
	first, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.Equal(t, "not_found", first.Sessions[0].State)
	indexed.Store(true)
	second, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.Equal(t, "priced", second.Sessions[0].State)
}

func TestUsageCancellationStopsLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.current.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
			close(entered)
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithCancel(t.Context())
		sessions := []cron.Session{{Agent: "claude", SessionID: "id"}}
		start := time.Now()
		done := make(chan RunUsage, 1)
		go func() { result, _ := service.Usage(ctx, "run", cron.Summary{Sessions: &sessions}); done <- result }()
		<-entered
		cancel()
		result := <-done
		require.Zero(t, time.Since(start))
		require.Equal(t, "unavailable", result.Sessions[0].State)
		require.Empty(t, service.slots)
	})
}

func TestUsageLookupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.current.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		sessions := []cron.Session{{Agent: "claude", SessionID: "id"}}
		start := time.Now()
		result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
		require.NoError(t, err)
		require.Equal(t, 2*time.Second, time.Since(start))
		require.Equal(t, "unavailable", result.Sessions[0].State)
	})
}
