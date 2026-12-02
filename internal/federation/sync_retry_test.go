package federation

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

func TestSentRequestGoAwayBacksOff(t *testing.T) {
	for _, afterHeaders := range []bool{false, true} {
		t.Run(fmt.Sprintf("after headers %t", afterHeaders), func(t *testing.T) {
			fixture := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			client := fixture.Client()
			cert := fixture.TLS.Certificates[0]
			fixture.Close()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			server := tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12})
			done := make(chan error, 1)
			go func() {
				conn, err := server.Accept()
				if err == nil {
					defer func() { _ = conn.Close() }()
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					err = sendGoAway(conn, afterHeaders)
				}
				done <- err
			}()
			transport := client.Transport.(*http.Transport).Clone()
			transport.ForceAttemptHTTP2 = true
			client.Transport = transport
			t.Cleanup(transport.CloseIdleConnections)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+listener.Addr().String(), nil)
			require.NoError(t, err)
			resp, err := (replicationDoer{client: client}).Do(t.Context(), req)
			if err == nil {
				defer func() { _ = resp.Body.Close() }()
				_, err = io.ReadAll(resp.Body)
			}
			require.Error(t, err)
			require.NoError(t, <-done)
			require.ErrorContains(t, err, "GOAWAY")
			reason, status, _ := classifySyncRetry(err)
			require.Equal(t, syncRetryUnavailable, reason, "%T: %v", err, err)
			require.Zero(t, status)
		})
	}
}

func sendGoAway(conn net.Conn, afterHeaders bool) error {
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil {
		return err
	}
	if string(preface) != http2.ClientPreface {
		return fmt.Errorf("unexpected HTTP/2 preface %q", preface)
	}
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		return err
	}
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			return err
		}
		headers, ok := frame.(*http2.HeadersFrame)
		if !ok {
			continue
		}
		if afterHeaders {
			var block bytes.Buffer
			encoder := hpack.NewEncoder(&block)
			if err := encoder.WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); err != nil {
				return err
			}
			if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: headers.StreamID, EndHeaders: true, BlockFragment: block.Bytes()}); err != nil {
				return err
			}
		}
		return framer.WriteGoAway(headers.StreamID, http2.ErrCodeNo, nil)
	}
}

const authInvalidBody = `{"error":{"code":"auth_invalid","message":"federation token is not valid for this project"}}`

func refusedSyncError(status int) error {
	return fmt.Errorf("sync failed: %w", &HubStatusError{Path: "/api/v1/projects/42/federation/events", StatusCode: status, Body: authInvalidBody})
}

func mustSyncRetryIdentity(t testing.TB, binding db.FederationBinding, credential config.FederationCredential) [32]byte {
	t.Helper()
	identity, err := syncRetryIdentity(binding, credential)
	require.NoError(t, err)
	return identity
}

// noJitter keeps the schedule exact so the test can name every delay.
func noJitter(time.Duration) time.Duration { return 0 }

func TestSyncRetryRefusedBackoffDoublesToCap(t *testing.T) {
	retries := newSyncRetries(noJitter)
	identity := mustSyncRetryIdentity(t, db.FederationBinding{ProjectID: 1}, config.FederationCredential{Token: "token"})
	completed := time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)
	want := []time.Duration{
		time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		15 * time.Minute, 15 * time.Minute, 15 * time.Minute,
	}
	for i, delay := range want {
		retries.record(1, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
		require.True(t, retries.blocked(1, identity, completed.Add(delay-time.Nanosecond)), "attempt %d", i)
		require.False(t, retries.blocked(1, identity, completed.Add(delay)), "attempt %d", i)
		status, ok := retries.FederationSyncRetry(1)
		require.True(t, ok)
		require.Equal(t, api.FederationSyncRetry{
			Reason: syncRetryRefused, HTTPStatus: http.StatusForbidden,
			Failures: i + 1, NextAttemptAt: completed.Add(delay),
		}, status)
		completed = completed.Add(delay)
	}
}

// Jitter spreads retries, but no wait ends before the sync interval: a wake
// from a local write inside the interval leaves the binding waiting.
func TestSyncRetryWaitNeverShortensTheInterval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		interval time.Duration
	}{
		{"unavailable", &HubStatusError{StatusCode: http.StatusServiceUnavailable}, 30 * time.Second},
		{"refused with a long interval", refusedSyncError(http.StatusForbidden), 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retries := newSyncRetries(func(limit time.Duration) time.Duration { return limit - time.Nanosecond })
			completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			retries.record(1, [32]byte{}, tc.err, tc.interval, completed)
			require.True(t, retries.blocked(1, [32]byte{}, completed.Add(tc.interval-time.Nanosecond)))
			require.False(t, retries.blocked(1, [32]byte{}, completed.Add(tc.interval)))
		})
	}
}

// A refused turn that was also throttled waits at least as long as the hub
// asked, and still reports the refusal.
func TestSyncRetryRefusalKeepsTheTurnsRetryAfter(t *testing.T) {
	retries := newSyncRetries(noJitter)
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	err := errors.Join(refusedSyncError(http.StatusUnauthorized), &HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 10 * time.Minute})
	retries.record(1, [32]byte{}, err, 30*time.Second, completed)
	retry, ok := retries.FederationSyncRetry(1)
	require.True(t, ok)
	require.Equal(t, api.FederationSyncRetry{Reason: syncRetryRefused, HTTPStatus: http.StatusUnauthorized, Failures: 1, NextAttemptAt: completed.Add(10 * time.Minute)}, retry)
}

// A turn that hit several throttled responses waits for the longest hint.
func TestSyncRetryKeepsTheLongestRetryAfter(t *testing.T) {
	err := errors.Join(
		&HubStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 30 * time.Second},
		&HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 10 * time.Minute},
		&HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: time.Minute},
	)
	reason, status, retryAfter := classifySyncRetry(err)
	require.Equal(t, syncRetryUnavailable, reason)
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Equal(t, 10*time.Minute, retryAfter)
}

func TestSyncRetryJitterOnlyShortensTheDelay(t *testing.T) {
	var asked []time.Duration
	retries := newSyncRetries(func(limit time.Duration) time.Duration {
		asked = append(asked, limit)
		return limit - time.Nanosecond
	})
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 6 {
		retries.record(1, [32]byte{}, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
		status, _ := retries.FederationSyncRetry(1)
		completed = status.NextAttemptAt
	}
	// Jitter takes up to a quarter off each delay; the doubling continues
	// from the unjittered delay.
	require.Equal(t, []time.Duration{
		15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
		15 * time.Minute / 4, 15 * time.Minute / 4,
	}, asked)
}

func TestSyncRetryUnavailableUsesShorterBackoff(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			retries := newSyncRetries(noJitter)
			completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			for i, delay := range []time.Duration{
				30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute,
			} {
				retries.record(1, [32]byte{}, &HubStatusError{StatusCode: code}, 30*time.Second, completed)
				status, ok := retries.FederationSyncRetry(1)
				require.True(t, ok)
				require.Equal(t, api.FederationSyncRetry{Reason: syncRetryUnavailable, HTTPStatus: code, Failures: i + 1, NextAttemptAt: completed.Add(delay)}, status)
				completed = completed.Add(delay)
			}
		})
	}
}

func TestSyncRetryHonorsRetryAfter(t *testing.T) {
	retries := newSyncRetries(noJitter)
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	retries.record(1, [32]byte{}, &HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 10 * time.Minute}, 30*time.Second, completed)
	status, _ := retries.FederationSyncRetry(1)
	require.Equal(t, completed.Add(10*time.Minute), status.NextAttemptAt)

	// A shorter hint than the backoff does not shorten it.
	completed = status.NextAttemptAt
	retries.record(1, [32]byte{}, &HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: time.Second}, 30*time.Second, completed)
	status, _ = retries.FederationSyncRetry(1)
	require.Equal(t, completed.Add(time.Minute), status.NextAttemptAt)

	// A hint beyond the bound waits only for the bound.
	completed = status.NextAttemptAt
	retries.record(1, [32]byte{}, &HubStatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 48 * time.Hour}, 30*time.Second, completed)
	status, _ = retries.FederationSyncRetry(1)
	require.Equal(t, completed.Add(maxHonoredRetryAfter), status.NextAttemptAt)
}

func TestSyncRetryClassification(t *testing.T) {
	notEnrolled := &HubStatusError{StatusCode: http.StatusForbidden, Body: `{"error":{"code":"` + db.FederationProjectNotEnrolledCode + `"}}`}
	response := &http.Response{Request: &http.Request{URL: &url.URL{Path: "/events"}}}
	var batch struct {
		Events []any `json:"events"`
	}
	malformed := decodeReplicationResponse(response, []byte(`{"events":`), &batch)
	require.Error(t, malformed)
	for _, tc := range []struct {
		name   string
		err    error
		reason string
		status int
	}{
		{"success", nil, "", 0},
		{"local failure", errors.New("disk full"), "", 0},
		{"malformed response", malformed, "", 0},
		{"bad gateway", &HubStatusError{StatusCode: http.StatusBadGateway}, syncRetryUnavailable, http.StatusBadGateway},
		{"server error", &HubStatusError{StatusCode: http.StatusInternalServerError}, syncRetryUnavailable, http.StatusInternalServerError},
		{"gateway timeout", &HubStatusError{StatusCode: http.StatusGatewayTimeout}, syncRetryUnavailable, http.StatusGatewayTimeout},
		{"reset", &url.Error{Op: "Get", URL: "https://hub.example", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}}, syncRetryUnavailable, 0},
		{"dropped", &url.Error{Op: "Get", URL: "https://hub.example", Err: io.EOF}, syncRetryUnavailable, 0},
		{"signing", &url.Error{Op: "Post", URL: "https://hub.example", Err: signingpolicy.ErrKey}, "", 0},
		{"canceled request", &url.Error{Op: "Get", URL: "https://hub.example", Err: &net.OpError{Op: "dial", Err: context.Canceled}}, "", 0},
		{"refusal wins over reset", errors.Join(refusedSyncError(http.StatusForbidden), &url.Error{Op: "Get", URL: "https://hub.example", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}}), syncRetryRefused, http.StatusForbidden},
		{"bad request", &HubStatusError{StatusCode: http.StatusBadRequest}, "", 0},
		{"forbidden", refusedSyncError(http.StatusForbidden), syncRetryRefused, http.StatusForbidden},
		{"unauthorized", refusedSyncError(http.StatusUnauthorized), syncRetryRefused, http.StatusUnauthorized},
		// The hub refused one pushed issue; the pull still runs and the
		// credential is still accepted.
		{"project not enrolled", notEnrolled, "", 0},
		{"refused pull after a refused push", errors.Join(notEnrolled, refusedSyncError(http.StatusForbidden)), syncRetryRefused, http.StatusForbidden},
		{"throttled", &HubStatusError{StatusCode: http.StatusTooManyRequests}, syncRetryUnavailable, http.StatusTooManyRequests},
		{"unavailable", fmt.Errorf("poll: %w", &HubStatusError{StatusCode: http.StatusServiceUnavailable}), syncRetryUnavailable, http.StatusServiceUnavailable},
		{"refusal wins over unavailability", errors.Join(&HubStatusError{StatusCode: http.StatusServiceUnavailable}, refusedSyncError(http.StatusForbidden)), syncRetryRefused, http.StatusForbidden},
		{"relay cross-project links", &HubStatusError{StatusCode: http.StatusConflict, relayCrossProjectLinks: true}, syncRetryRelayCrossProjectLinks, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, status, _ := classifySyncRetry(tc.err)
			require.Equal(t, tc.reason, reason)
			require.Equal(t, tc.status, status)
		})
	}
}

func TestReplicationBodyIncompleteBacksOff(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stall        bool
		http2        bool
		afterHeaders bool
	}{
		{name: "short body"},
		{name: "stalled body", stall: true},
		{name: "HTTP2 reset before headers", http2: true},
		{name: "HTTP2 reset after headers", http2: true, afterHeaders: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.http2 {
					if tc.afterHeaders {
						_, _ = w.Write([]byte(`{"events":`))
						w.(http.Flusher).Flush()
					}
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Length", "10")
				_, _ = w.Write([]byte("short"))
				w.(http.Flusher).Flush()
				if tc.stall {
					<-r.Context().Done()
				}
			}))
			if tc.http2 {
				hub.EnableHTTP2 = true
				hub.StartTLS()
			} else {
				hub.Start()
			}
			t.Cleanup(hub.Close)
			client := hub.Client()
			if tc.stall {
				client.Timeout = 100 * time.Millisecond //nolint:kennlint // deadlinetest: exercise a stalled response body timeout.
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL, nil)
			require.NoError(t, err)
			resp, err := (replicationDoer{client: client}).Do(t.Context(), req)
			if err == nil {
				defer func() { _ = resp.Body.Close() }()
				_, err = io.ReadAll(resp.Body)
			}
			require.Error(t, err)
			if !tc.http2 {
				require.ErrorIs(t, err, errIncompleteHubResponse)
			}
			reason, status, _ := classifySyncRetry(err)
			require.Equal(t, syncRetryUnavailable, reason, "%T: %v", err, err)
			require.Zero(t, status)
		})
	}
}

func TestSyncRetryResets(t *testing.T) {
	binding := db.FederationBinding{ProjectID: 1, HubURL: "https://hub.example", HubProjectID: 42, Enabled: true}
	credential := config.FederationCredential{HubURL: "https://hub.example", HubProjectID: 42, Token: "token"}
	identity := mustSyncRetryIdentity(t, binding, credential)
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	syncedAt := completed.Add(time.Second)
	for _, tc := range []struct {
		name    string
		changed db.FederationBinding
		cred    config.FederationCredential
	}{
		{"new token", binding, config.FederationCredential{HubURL: credential.HubURL, HubProjectID: 42, Token: "replacement"}},
		{"rebind to another hub URL", db.FederationBinding{ProjectID: 1, HubURL: "https://hub2.example", HubProjectID: 42, Enabled: true}, credential},
		{"another hub project", db.FederationBinding{ProjectID: 1, HubURL: binding.HubURL, HubProjectID: 43, Enabled: true}, credential},
		{"a sync succeeded elsewhere", db.FederationBinding{ProjectID: 1, HubURL: binding.HubURL, HubProjectID: 42, Enabled: true, LastSyncAt: &syncedAt}, credential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retries := newSyncRetries(noJitter)
			retries.record(1, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
			require.True(t, retries.blocked(1, identity, completed))
			require.False(t, retries.blocked(1, mustSyncRetryIdentity(t, tc.changed, tc.cred), completed))
			_, ok := retries.FederationSyncRetry(1)
			require.False(t, ok, "the changed binding starts a fresh schedule")
		})
	}
	t.Run("success", func(t *testing.T) {
		retries := newSyncRetries(noJitter)
		retries.record(1, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
		retries.record(1, identity, nil, 30*time.Second, completed.Add(time.Minute))
		_, ok := retries.FederationSyncRetry(1)
		require.False(t, ok)
		retries.record(1, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed.Add(time.Minute))
		status, _ := retries.FederationSyncRetry(1)
		require.Equal(t, 1, status.Failures)
		require.Equal(t, completed.Add(2*time.Minute), status.NextAttemptAt)
	})
	t.Run("removed binding", func(t *testing.T) {
		retries := newSyncRetries(noJitter)
		retries.record(1, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
		retries.record(2, identity, refusedSyncError(http.StatusForbidden), 30*time.Second, completed)
		retries.retain(map[int64]bool{2: true})
		_, ok := retries.FederationSyncRetry(1)
		require.False(t, ok)
		_, ok = retries.FederationSyncRetry(2)
		require.True(t, ok)
	})
}

func TestSyncRetryNilIsInert(t *testing.T) {
	var retries *SyncRetries
	retries.record(1, [32]byte{}, refusedSyncError(http.StatusForbidden), 30*time.Second, time.Now())
	require.False(t, retries.blocked(1, [32]byte{}, time.Now()))
	_, ok := retries.FederationSyncRetry(1)
	require.False(t, ok)
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header string
		want   time.Duration
	}{
		{"seconds", "120", 2 * time.Minute},
		{"date", now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second},
		{"past date", now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"absent", "", 0},
		{"malformed", "soon", 0},
		{"negative", "-5", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, parseRetryAfter(tc.header, now))
		})
	}
}

func TestHubStatusErrorCarriesRetryAfter(t *testing.T) {
	client := &Client{baseURL: "https://hub.example", client: &http.Client{Transport: pushOnlyTestTransport(func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Retry-After", "120")
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: header, Body: io.NopCloser(strings.NewReader("busy")), Request: req}, nil
	})}}
	_, err := client.PollProjectEvents(t.Context(), 42, 0, 1)
	var status *HubStatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, 2*time.Minute, status.RetryAfter)
}

func TestHeldRetrySurvivesEarlierSyncSuccess(t *testing.T) {
	retries := newSyncRetries(noJitter)
	binding := db.FederationBinding{Role: db.FederationRoleSpoke, Enabled: true, HubURL: "https://hub.example", HubProjectID: 42}
	credential := config.FederationCredential{HubURL: binding.HubURL, HubProjectID: 42, Token: "token"}
	started := retries.version(1)
	at := time.Now()
	identity, err := heldRetryIdentity(binding, credential)
	require.NoError(t, err)
	retries.recordSchedule(1, identity, identity, true, &HubStatusError{StatusCode: http.StatusServiceUnavailable, RetryAfter: 2 * time.Minute}, time.Second, at, nil, binding.UpdatedAt)
	retries.recordSchedule(1, [32]byte{}, [32]byte{}, false, nil, time.Second, at.Add(time.Second), &started, time.Time{})
	binding.UpdatedAt, binding.LastSyncAt = at, &at
	require.True(t, retries.blockedFor(t.Context(), 1, binding, credential, at.Add(time.Second), retries.version(1)))
	binding.UpdatedAt, binding.LastSyncAt = at.Add(2*time.Second), nil
	require.False(t, retries.blockedFor(t.Context(), 1, binding, credential, at.Add(2*time.Second), retries.version(1)), "a changed binding must retry at once")
}

func TestSyncRetryHubCooldownVersionFencesStaleClear(t *testing.T) {
	retries := newSyncRetries(noJitter)
	hubURL := "https://hub.example"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Healthy hub admits concurrent probes at version 0.
	release0, allowed0, _, p0 := retries.acquireHubProbe(hubURL, at, time.Minute)
	require.True(t, allowed0)
	require.Equal(t, uint64(0), p0.version)
	release0()

	// A 429 starts a cooldown at version > 0; clearing with stale version 0 must not erase it.
	retries.recordHubUnavailable(hubURL, p0.version, time.Minute, 30*time.Second, at)
	retries.clearHubUnavailable(hubURL, p0)
	require.True(t, retries.hubBlocked(hubURL, at.Add(30*time.Second)))

	// Once cooldown expires, one recovery probe runs at p1; a late concurrent 429
	// carrying a longer Retry-After bumps version so p1's success cannot erase the extended wait.
	release1, allowed1, _, p1 := retries.acquireHubProbe(hubURL, at.Add(time.Minute), time.Minute)
	require.True(t, allowed1)
	require.NotZero(t, p1.version)
	retries.recordHubUnavailable(hubURL, 0, 2*time.Minute, 30*time.Second, at.Add(time.Minute))
	retries.clearHubUnavailable(hubURL, p1)
	release1()
	require.True(t, retries.hubBlocked(hubURL, at.Add(2*time.Minute)), "in-flight probe must not clear an extended Retry-After")

	// Clearing with the matching recovery probe version lifts the cooldown.
	release2, allowed2, _, p2 := retries.acquireHubProbe(hubURL, at.Add(3*time.Minute), time.Minute)
	require.True(t, allowed2)
	require.Greater(t, p2.version, p1.version)
	retries.clearHubUnavailable(hubURL, p2)
	release2()
	require.False(t, retries.hubBlocked(hubURL, at.Add(3*time.Minute)))
}

func TestSyncRetryHubProbeAdmitsSingleRecoveryCaller(t *testing.T) {
	retries := newSyncRetries(noJitter)
	hubURL := "https://hub.example"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// While healthy, multiple callers are admitted concurrently.
	r1, ok1, _, _ := retries.acquireHubProbe(hubURL, at, time.Minute)
	r2, ok2, _, _ := retries.acquireHubProbe(hubURL, at, time.Minute)
	require.True(t, ok1)
	require.True(t, ok2)
	r1()
	r2()

	// During cooldown, callers are denied with retryAt set.
	retries.recordHubUnavailable(hubURL, 0, time.Minute, 30*time.Second, at)
	_, okDuring, retryAt, _ := retries.acquireHubProbe(hubURL, at.Add(10*time.Second), time.Minute)
	require.False(t, okDuring)
	require.Equal(t, at.Add(time.Minute), retryAt)

	// After cooldown expires, only one recovery probe is admitted at a time.
	after := at.Add(time.Minute)
	releaseFirst, okFirst, _, pFirst := retries.acquireHubProbe(hubURL, after, time.Minute)
	require.True(t, okFirst)

	_, okSecond, retryAtSecond, _ := retries.acquireHubProbe(hubURL, after, time.Minute)
	require.False(t, okSecond, "second concurrent recovery caller must wait for first probe")
	require.True(t, retryAtSecond.IsZero())
	_, blockedWhileProbing := retries.hubBlockedUntil(hubURL, after)
	require.True(t, blockedWhileProbing)

	// A late pre-cooldown 429 must not erase the active probe reservation.
	retries.recordHubUnavailable(hubURL, 0, 0, 30*time.Second, after.Add(-time.Minute))
	_, okAfterLateThrottle, _, _ := retries.acquireHubProbe(hubURL, after, time.Minute)
	require.False(t, okAfterLateThrottle, "late pre-cooldown throttle must preserve active probe reservation")

	// If a probe stalls past its TTL, a successor probe is admitted, and the
	// expired probe can neither unlock nor clear the successor's reservation.
	expiredAt := after.Add(time.Minute)
	releaseSuccessor, okSuccessor, _, pSuccessor := retries.acquireHubProbe(hubURL, expiredAt, time.Minute)
	require.True(t, okSuccessor, "expired probe reservation must admit a successor")
	require.Equal(t, pFirst.version, pSuccessor.version)
	require.NotEqual(t, pFirst.id, pSuccessor.id)
	retries.clearHubUnavailable(hubURL, pFirst)
	releaseFirst()
	_, okConcurrentWithSuccessor, _, _ := retries.acquireHubProbe(hubURL, expiredAt.Add(time.Second), time.Minute)
	require.False(t, okConcurrentWithSuccessor, "expired probe clear/release must not unlock successor reservation")

	// Releasing the active probe allows the next caller to probe.
	releaseSuccessor()
	releaseRetry, okRetry, _, pRetry := retries.acquireHubProbe(hubURL, expiredAt.Add(time.Second), time.Minute)
	require.True(t, okRetry)
	require.Equal(t, pFirst.version, pRetry.version)

	// Clearing after a clean recovery response restores concurrent admission.
	retries.clearHubUnavailable(hubURL, pRetry)
	releaseRetry()
	r3, ok3, _, _ := retries.acquireHubProbe(hubURL, expiredAt.Add(time.Second), time.Minute)
	r4, ok4, _, _ := retries.acquireHubProbe(hubURL, expiredAt.Add(time.Second), time.Minute)
	require.True(t, ok3)
	require.True(t, ok4)
	r3()
	r4()
}

func TestSyncRetryConcurrentFailuresDoNotCompoundHubDelay(t *testing.T) {
	retries := newSyncRetries(noJitter)
	hubURL := "https://hub.example"
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Six concurrent pre-cooldown requests all return 503 with started version 0.
	// Delay must remain at one interval (30s) rather than doubling to 5m.
	for range 6 {
		wait := retries.recordHubUnavailable(hubURL, 0, 0, 30*time.Second, at)
		require.Equal(t, 30*time.Second, wait)
	}
	// A longer Retry-After from a concurrent failure is still honored without doubling delay.
	wait := retries.recordHubUnavailable(hubURL, 0, 45*time.Second, 30*time.Second, at)
	require.Equal(t, 45*time.Second, wait)

	// Once cooldown expires, a failing recovery probe (matching version) doubles delay to 60s.
	after := at.Add(45 * time.Second)
	release, ok, _, probe := retries.acquireHubProbe(hubURL, after, time.Minute)
	require.True(t, ok)
	probeWait := retries.recordHubUnavailable(hubURL, probe.version, 0, 30*time.Second, after)
	release()
	require.Equal(t, time.Minute, probeWait)
}

func TestHubCapacityUnavailableExcludesSigningKeyFault(t *testing.T) {
	sigFault := &HubStatusError{
		StatusCode: http.StatusServiceUnavailable,
		Body:       `{"error":{"code":"signature_invalid","message":"federation signature rejected"}}`,
	}
	require.True(t, hubAskedToWait(sigFault), "misconfigured enrollment still backs off per binding")
	require.False(t, hubCapacityUnavailable(sigFault), "per-enrollment 503 signature_invalid must not trigger hub-wide cooldown")

	warming := &HubStatusError{
		StatusCode: http.StatusServiceUnavailable,
		Body:       `{"error":{"code":"signing_warming","message":"warming up"}}`,
	}
	require.True(t, hubCapacityUnavailable(warming))
	require.True(t, hubCapacityUnavailable(&HubStatusError{StatusCode: http.StatusTooManyRequests}))
	require.True(t, hubCapacityUnavailable(&HubStatusError{StatusCode: http.StatusServiceUnavailable}))
}
