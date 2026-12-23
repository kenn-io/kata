package clitest

import (
	"context"
	"net/http"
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
