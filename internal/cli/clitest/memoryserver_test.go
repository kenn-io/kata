package clitest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests read what a handler recorded as soon as Close returns.
func TestMemoryServerCloseWaitsForHandlers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var finished atomic.Bool
		s := NewMemoryServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			time.Sleep(time.Minute)
			finished.Store(true)
		}))
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL, nil)
		require.NoError(t, err)
		go func() { <-started; cancel() }()
		_, err = s.Client().Do(req) //nolint:bodyclose // The request fails, so there is no body.
		require.ErrorIs(t, err, context.Canceled)
		s.Close()
		assert.True(t, finished.Load())
	})
}

// A request can reach its goroutine just before Close and start only after it.
func TestMemoryServerRunsNoHandlerAfterClose(t *testing.T) {
	var ran atomic.Bool
	s := NewMemoryServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran.Store(true) }))
	s.Close()
	s.server.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	assert.False(t, ran.Load())
}

// A test can start the server first and run only the command with a fake clock.
func TestMemoryServerAnswersARequestWithAFakeClock(t *testing.T) {
	s := NewMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusAccepted)
	}))
	synctest.Test(t, func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL, nil)
		require.NoError(t, err)
		resp, err := s.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	})
}
