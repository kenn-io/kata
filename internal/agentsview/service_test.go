package agentsview

import (
	"fmt"
	"io"
	"math"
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

func TestAggregateCanonicalAndOverflow(t *testing.T) {
	zero, amount, maxValue := int64(0), int64(42), int64(math.MaxInt64)
	cases := []struct {
		name                string
		sessions            []SessionUsage
		incomplete          bool
		state               string
		total               *int64
		estimated, overflow bool
	}{
		{name: "unknown", sessions: []SessionUsage{{State: "not_found"}}, state: "unknown"},
		{name: "zero", sessions: []SessionUsage{{State: "priced", CanonicalSessionID: "a", CostMicrodollars: &zero}}, state: "complete", total: &zero},
		{name: "partial", sessions: []SessionUsage{{State: "priced", CanonicalSessionID: "a", CostMicrodollars: &amount, CostSource: "mixed"}, {State: "not_found"}}, state: "partial", total: &amount, estimated: true},
		{name: "duplicate maximum", sessions: []SessionUsage{{State: "priced", CanonicalSessionID: "a", CostMicrodollars: &maxValue}, {State: "priced", CanonicalSessionID: "a", CostMicrodollars: &maxValue}}, state: "complete", total: &maxValue},
		{name: "incomplete", sessions: []SessionUsage{{State: "priced", CanonicalSessionID: "a", CostMicrodollars: &amount, CostSource: "computed"}}, incomplete: true, state: "partial", total: &amount, estimated: true},
		{name: "overflow", sessions: []SessionUsage{{State: "priced", CanonicalSessionID: "a", CostMicrodollars: &maxValue}, {State: "priced", CanonicalSessionID: "b", CostMicrodollars: &amount}}, overflow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := aggregate(tc.sessions, tc.incomplete)
			if tc.overflow {
				require.ErrorIs(t, err, ErrTotalOverflow)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.state, got.State)
			require.Equal(t, tc.total, got.CostMicrodollars)
			require.Equal(t, tc.estimated, got.Estimated)
		})
	}
}

func TestNoSessionsDoesNotContactSource(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL}, false)
	require.NoError(t, err)
	result, err := service.Usage(t.Context(), "run", cron.Summary{})
	require.NoError(t, err)
	require.Equal(t, "no_sessions", result.State)
	require.Zero(t, requests.Load())
}

func TestReloadRetainsTargetAndChangesCredential(t *testing.T) {
	var requests atomic.Int32
	headers := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			require.Contains(t, []string{"Bearer first", "Bearer second"}, r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `{"api_version":15}`)
			return
		}
		requests.Add(1)
		headers <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, notFoundBody)
	}))
	t.Cleanup(server.Close)
	cfg := config.ResolvedAgentsView{URL: server.URL, BrowserURL: server.URL, Token: "first"}
	service, err := NewService(cfg, false)
	require.NoError(t, err)
	sessions := []cron.Session{{Agent: "example", SessionID: "id"}}
	summary := cron.Summary{Sessions: &sessions}
	_, err = service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	_, err = service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 2, requests.Load())
	changed := cfg
	changed.URL = "https://other.example"
	swapped, err := service.Reload(changed, false)
	require.NoError(t, err)
	require.False(t, swapped)
	_, err = service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 3, requests.Load())
	cfg.Token = "second"
	swapped, err = service.Reload(cfg, false)
	require.NoError(t, err)
	require.True(t, swapped)
	_, err = service.Usage(t.Context(), "run", summary)
	require.NoError(t, err)
	require.EqualValues(t, 4, requests.Load())
	require.Equal(t, "Bearer first", <-headers)
	require.Equal(t, "Bearer first", <-headers)
	require.Equal(t, "Bearer first", <-headers)
	require.Equal(t, "Bearer second", <-headers)
}

type usageRoundTripFunc func(*http.Request) (*http.Response, error)

func (f usageRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// versionedTransport keeps older usage fixtures focused on their usage responses.
func versionedTransport(next usageRoundTripFunc) http.RoundTripper {
	return usageRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/version" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"api_version":15}`)), Header: make(http.Header)}, nil
		}
		return next(r)
	})
}

const notFoundBody = `{"error":{"code":"session_not_found","message":"not found"}}`

func TestUsageLimitsConcurrentRequestsToFour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var active, maximum atomic.Int32
		release := make(chan struct{})
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example", BrowserURL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.current.http.Transport = versionedTransport(func(*http.Request) (*http.Response, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for {
				old := maximum.Load()
				if n <= old || maximum.CompareAndSwap(old, n) {
					break
				}
			}
			<-release
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(notFoundBody)), Header: make(http.Header)}, nil
		})
		sessions := make([]cron.Session, 8)
		for i := range sessions {
			sessions[i] = cron.Session{Agent: "example", SessionID: fmt.Sprint(i)}
		}
		done := make(chan error, 1)
		go func() {
			_, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
			done <- err
		}()
		synctest.Wait()
		gotMaximum := maximum.Load()
		close(release)
		require.NoError(t, <-done)
		require.EqualValues(t, 4, gotMaximum)
	})
}

func TestUsageAssemblesRecordedSession(t *testing.T) {
	for _, tc := range []struct {
		name, recorded, returned, state, total string
		incomplete                             bool
	}{
		{"opencode", "opencode", "opencode", "priced", "complete", false},
		// A priced session from an incomplete recorded list is only a lower bound.
		{"incomplete session list", "opencode", "opencode", "priced", "partial", true},
		// The client owns the identity rule; this one row proves the recorded agent reaches it.
		{"overlapping raw ID", "opencode", "kilo", "agent_mismatch", "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := NewService(config.ResolvedAgentsView{URL: "https://api.example", BrowserURL: "https://browser.example/archive"}, false)
			require.NoError(t, err)
			id := "ses_example"
			var path string
			service.current.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
				path = r.URL.Path
				body := fmt.Sprintf(`{"agent":%q,"session_id":"archive~canonical","has_cost":true,"has_token_data":true,"cost":{"microdollars":1},"cost_source":"reported"}`, tc.returned)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			step := "inspect"
			sessions := []cron.Session{{Agent: tc.recorded, SessionID: id, Step: &step}}
			summary := cron.Summary{Sessions: &sessions}
			if tc.incomplete {
				summary.SessionsIncomplete = &tc.incomplete
			}
			result, err := service.Usage(t.Context(), "run", summary)
			require.NoError(t, err)
			require.Equal(t, "run", result.RunUID)
			require.Equal(t, tc.incomplete, result.SessionsIncomplete)
			require.Len(t, result.Sessions, 1)
			session := result.Sessions[0]
			require.Equal(t, tc.recorded, session.Agent)
			require.Equal(t, id, session.SessionID)
			require.Equal(t, "/api/v1/sessions/"+id+"/usage", path)
			require.Equal(t, &step, session.Step)
			require.Equal(t, "https://browser.example/archive/sessions/opencode/ses_example", session.URL)
			require.Equal(t, tc.state, session.State)
			require.Equal(t, tc.total, result.State)
			if tc.state == "priced" {
				require.Equal(t, "archive~canonical", session.CanonicalSessionID)
				require.NotNil(t, result.CostMicrodollars)
				require.EqualValues(t, 1, *result.CostMicrodollars)
			} else {
				// A rejected session carries only its state: no price, identity or upstream metadata.
				require.Equal(t, SessionUsage{State: tc.state}, session.SessionUsage)
				require.Nil(t, result.CostMicrodollars)
			}
		})
	}
}

func TestUsageQueueGetsFullLookupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.current.http.Transport = versionedTransport(func(r *http.Request) (*http.Response, error) {
			select {
			case <-time.After(1500 * time.Millisecond):
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(notFoundBody)), Header: make(http.Header)}, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		sessions := make([]cron.Session, 8)
		for i := range sessions {
			sessions[i] = cron.Session{Agent: "example", SessionID: fmt.Sprint(i)}
		}
		result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 8)
		for _, session := range result.Sessions {
			require.Equal(t, "not_found", session.State)
		}
	})
}

func TestUsageRequestBudgetExpiresWhileQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		var versions, lookups atomic.Int32
		service.current.http.Transport = usageRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/v1/version" {
				versions.Add(1)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"api_version":15}`)), Header: make(http.Header)}, nil
			}
			lookups.Add(1)
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(notFoundBody)), Header: make(http.Header)}, nil
		})
		for range 4 {
			service.slots <- struct{}{}
		}
		sessions := []cron.Session{{Agent: "example", SessionID: "id"}}
		start := time.Now()
		// The version check is the call that queues first; with every slot held it
		// exhausts the request budget, so no lookup is ever admitted behind it.
		result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
		require.NoError(t, err)
		require.Equal(t, 5*time.Second, time.Since(start))
		require.Equal(t, "budget_exhausted", result.Sessions[0].State)
		require.Equal(t, "unknown", result.State)
		synctest.Wait()
		require.Zero(t, versions.Load())
		require.Zero(t, lookups.Load())
		for range 4 {
			<-service.slots
		}
		result, err = service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
		require.NoError(t, err)
		require.Equal(t, "not_found", result.Sessions[0].State)
		require.EqualValues(t, 1, versions.Load())
		require.EqualValues(t, 1, lookups.Load())
	})
}

func TestProbeHasIndependentBoundedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
		require.NoError(t, err)
		service.probeSlots <- struct{}{}
		start := time.Now()
		require.Equal(t, "unreachable", service.Probe(t.Context()))
		require.Equal(t, 2*time.Second, time.Since(start))
		<-service.probeSlots
	})
}

func TestIncompleteEmptySessionsRemainUnknown(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	t.Cleanup(server.Close)
	service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
	require.NoError(t, err)
	incomplete := true
	result, err := service.Usage(t.Context(), "run", cron.Summary{SessionsIncomplete: &incomplete})
	require.NoError(t, err)
	require.Equal(t, "unknown", result.State)
	require.Zero(t, calls.Load())
}

func TestUsageRejectsUnsupportedProducerVersion(t *testing.T) {
	for _, version := range []string{"5", "16", "0", "null"} {
		t.Run(version, func(t *testing.T) {
			var usageCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/version" {
					_, _ = fmt.Fprintf(w, `{"api_version":%s}`, version)
					return
				}
				usageCalls.Add(1)
				_, _ = io.WriteString(w, `{"agent":"example","session_id":"id","has_cost":true,"has_token_data":true,"cost":{"microdollars":1},"cost_source":"reported"}`)
			}))
			t.Cleanup(server.Close)
			service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
			require.NoError(t, err)
			sessions := []cron.Session{{Agent: "example", SessionID: "id"}}
			result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
			require.NoError(t, err)
			require.Equal(t, "unsupported_version", result.Sessions[0].State)
			require.Equal(t, "unknown", result.State)
			require.Zero(t, usageCalls.Load())
		})
	}
}

func TestProbeIndependentOfUsageSlots(t *testing.T) {
	service, err := NewService(config.ResolvedAgentsView{URL: "https://agentsview.example"}, false)
	require.NoError(t, err)
	service.current.http.Transport = usageRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := notFoundBody
		status := 404
		if r.URL.Path == "/api/v1/version" {
			body = `{"api_version":15}`
			status = 200
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	for range 4 {
		service.slots <- struct{}{}
	}
	require.Equal(t, "ok", service.Probe(t.Context()))
}

func TestUsageSupportedProducerVersions(t *testing.T) {
	for _, version := range []int{15, 29} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/version" {
					_, _ = fmt.Fprintf(w, `{"api_version":%d}`, version)
					return
				}
				_, _ = io.WriteString(w, `{"agent":"example","session_id":"id","has_cost":true,"has_token_data":true,"cost":{"microdollars":1},"cost_source":"reported","unpriced_models":["example"]}`)
			}))
			t.Cleanup(server.Close)
			service, err := NewService(config.ResolvedAgentsView{URL: server.URL}, false)
			require.NoError(t, err)
			sessions := []cron.Session{{Agent: "example", SessionID: "id"}}
			result, err := service.Usage(t.Context(), "run", cron.Summary{Sessions: &sessions})
			require.NoError(t, err)
			require.Equal(t, "complete", result.State)
			require.EqualValues(t, 1, *result.CostMicrodollars)
		})
	}
}
