package agentsview

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	price.Store(500000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			version.Add(1)
			fmt.Fprint(w, `{"api_version":15}`)
			return
		}
		id := strings.Split(r.URL.Path, "/")[4]
		amount := price.Load()
		if r.URL.Query().Get("subagents") == "true" && id == "parent" {
			amount *= 2
		}
		fmt.Fprintf(w, `{"agent":"claude","session_id":%q,"has_cost":true,"has_token_data":true,"cost":{"microdollars":%d},"cost_source":"reported"}`, id, amount)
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
}

func TestReopenAfterMissing(t *testing.T) {
	var indexed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			fmt.Fprint(w, `{"api_version":29}`)
			return
		}
		if !indexed.Load() {
			w.WriteHeader(404)
			fmt.Fprint(w, notFoundBody)
			return
		}
		fmt.Fprint(w, `{"agent":"claude","session_id":"id","has_cost":true,"has_token_data":true,"cost":{"microdollars":400000},"cost_source":"reported"}`)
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

func TestReopenAfterRepricing(t *testing.T) {
	var price atomic.Int32
	price.Store(1000000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			fmt.Fprint(w, `{"api_version":15}`)
			return
		}
		fmt.Fprintf(w, `{"agent":"claude","session_id":"id","has_cost":true,"has_token_data":true,"cost":{"microdollars":%d},"cost_source":"reported"}`, price.Load())
	}))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "claude", SessionID: "id"}}
	summary := cron.Summary{Sessions: &sessions}
	first, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 1000000, *first.CostMicrodollars)
	price.Store(2000000)
	second, err := service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 2000000, *second.CostMicrodollars)
}

func TestRecordedAliasesAndIncompleteParent(t *testing.T) {
	var versions atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			versions.Add(1)
			fmt.Fprint(w, `{"api_version":15}`)
			return
		}
		require.Empty(t, r.URL.RawQuery)
		fmt.Fprint(w, `{"agent":"claude","session_id":"canonical-parent","has_cost":true,"has_token_data":true,"cost":{"microdollars":500000},"cost_source":"reported"}`)
	}))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
	require.NoError(t, err)
	incomplete := true
	sessions := []cron.Session{{Agent: "claude", SessionID: "parent"}}
	result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions, SessionsIncomplete: &incomplete})
	require.NoError(t, err)
	require.Equal(t, "partial", result.State)
	require.EqualValues(t, 500000, *result.CostMicrodollars)
	sessions = append(sessions, cron.Session{Agent: "claude", SessionID: "alias"})
	result, err = service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
	require.NoError(t, err)
	require.Equal(t, "complete", result.State)
	require.EqualValues(t, 500000, *result.CostMicrodollars)
	require.EqualValues(t, 2, versions.Load())
}

func TestUsageCancellationStopsLookup(t *testing.T) {
	entered := make(chan struct{})
	service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	service.current.client.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(t.Context())
	sessions := []cron.Session{{Agent: "claude", SessionID: "id"}}
	done := make(chan RunUsage, 1)
	go func() { result, _ := service.Usage(ctx, "run", cron.Summary{Sessions: &sessions}); done <- result }()
	<-entered
	cancel()
	require.Equal(t, "unavailable", (<-done).Sessions[0].State)
}

func TestUsageLookupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.current.client.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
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
