package tuiclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/telemetry"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/version"
)

type recordingTelemetry struct {
	mu       sync.Mutex
	captured []map[string]any
	events   []string
	opened   chan struct{}
	ended    chan map[string]any
	release  <-chan struct{}
	finished chan struct{}
}

func (*recordingTelemetry) EventAllowed(event string) bool {
	return event == "error_shown" || event == "search_empty" || event == "app_opened" || event == "session_ended" || event == "screen_viewed"
}
func (*recordingTelemetry) Enabled() bool { return true }
func (r *recordingTelemetry) Capture(event string, properties map[string]any) error {
	if event == "app_opened" && r.opened != nil {
		close(r.opened)
	}
	if event == "session_ended" && r.ended != nil {
		r.ended <- properties
		<-r.release
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.captured = append(r.captured, properties)
	r.events = append(r.events, event)
	if event == "session_ended" && r.finished != nil {
		close(r.finished)
	}
	return nil
}

func TestTaggedGoInstallDoesNotSendTUIUsage(t *testing.T) {
	oldVersion, oldCommit := version.Version, version.Commit
	version.Version, version.Commit = "v0.23.0", "unknown"
	t.Cleanup(func() { version.Version, version.Commit = oldVersion, oldCommit })
	t.Setenv("TELEMETRY_ENABLED", "1")
	t.Setenv("KATA_HOME", t.TempDir())
	var requests atomic.Int32
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		return &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"status":"queued"}`)), Request: r}, nil
	})}
	c := NewClient("http://127.0.0.1:27123", hc)
	require.NoError(t, c.ReportAppOpened(t.Context()))
	assert.Nil(t, issueActionSurface(t.Context()))
	assert.Zero(t, requests.Load())
	version.Commit = "1234567"
	require.NoError(t, c.ReportAppOpened(t.Context()))
	assert.EqualValues(t, 1, requests.Load())
}

func TestReportAppOpenedReachesDaemonCapture(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	recorder := &recordingTelemetry{finished: make(chan struct{})}
	env := testenv.New(t, func(cfg *httpd.Config) { cfg.Telemetry = recorder })

	c := NewClient(env.URL, env.HTTP)
	require.NoError(t, c.ReportAppOpened(t.Context()))
	c.ReportSessionEnded(2 * time.Minute)
	select {
	case <-recorder.finished:
	case <-t.Context().Done():
		t.Fatal("session_ended delivery did not finish")
	}

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	assert.Equal(t, []string{"app_opened", "session_ended"}, recorder.events)
	assert.Equal(t, []map[string]any{{"surface": "tui"}, {"surface": "tui", "duration_bucket": "1_to_5m"}}, recorder.captured)
}

func TestReportSessionEndedBoundsDelivery(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		hc := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}
		c := NewClient("http://127.0.0.1:7777", hc)
		started := time.Now()
		c.ReportSessionEnded(time.Minute)
		assert.Equal(t, 50*time.Millisecond, time.Since(started))
		time.Sleep(time.Second)
		synctest.Wait()
	})
}

func (r *recordingTelemetry) SanitizeProperties(event string, properties map[string]any) (map[string]any, error) {
	if !r.EventAllowed(event) {
		return nil, telemetry.ErrUnsupportedEvent
	}
	return properties, nil
}

// Accepted daily claims survive a restart on the same daemon.
func TestTelemetryDailyScreens(t *testing.T) {
	for _, event := range []string{"screen_viewed", "app_opened"} {
		t.Run(event, func(t *testing.T) {
			t.Setenv("KATA_HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				var requests int
				hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests++
					return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(`{"status":"queued"}`)), Header: make(http.Header), Request: r}, nil
				})}
				report := func(c *Client, screen string) {
					if event == "app_opened" {
						require.NoError(t, c.ReportAppOpened(t.Context()))
					} else {
						require.NoError(t, c.ReportScreenViewed(t.Context(), screen))
					}
				}
				c := NewClient("http://daemon.example", hc)
				report(c, "issues")
				if event == "screen_viewed" {
					report(c, "help")
				}
				report(NewClient(c.BaseURL, hc), "issues")
				if event == "screen_viewed" {
					require.Equal(t, 2, requests, "Issues, Help, restart, Issues reports two screens")
				} else {
					require.Equal(t, 1, requests)
				}
				time.Sleep(24 * time.Hour)
				report(c, "issues")
				report(NewClient(c.BaseURL, hc), "issues")
				if event == "screen_viewed" {
					require.Equal(t, 3, requests)
				} else {
					require.Equal(t, 2, requests)
				}
			})
		})
	}
}

func TestTelemetryDisabledSerializesConcurrentReports(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		first, release := make(chan struct{}), make(chan struct{})
		c := NewClient("http://daemon.example", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if requests.Add(1) == 1 {
				close(first)
			}
			<-release
			return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(`{"status":"disabled"}`)), Header: make(http.Header), Request: r}, nil
		})})
		var wg sync.WaitGroup
		wg.Go(func() { assert.NoError(t, c.ReportAppOpened(t.Context())) })
		<-first
		wg.Go(func() { assert.NoError(t, c.ReportScreenViewed(t.Context(), "issues")) })
		synctest.Wait()
		assert.Equal(t, int32(1), requests.Load())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.ReportScreenViewed(ctx, "issues"), context.Canceled)
		close(release)
		wg.Wait()
		synctest.Wait()
		require.Equal(t, int32(1), requests.Load())
		time.Sleep(24 * time.Hour)
		require.NoError(t, c.ReportScreenViewed(t.Context(), "help"))
		require.Equal(t, int32(2), requests.Load())
	})
}

func TestTelemetryRejectsInvalidReceipts(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	for _, receipt := range []string{`{}`, `{"status":"unexpected"}`} {
		t.Run(receipt, func(t *testing.T) {
			c := NewClient("http://daemon.example", &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(receipt)), Header: make(http.Header), Request: r}, nil
			})})
			require.Error(t, c.ReportScreenViewed(t.Context(), "issues"))
		})
	}
}
