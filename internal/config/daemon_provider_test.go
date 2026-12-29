package config

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonProviderSingleFlightAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		unblock := make(chan struct{})
		source := &daemonProvider{run: func(context.Context) ([]byte, error) {
			n := calls.Add(1)
			<-unblock
			return fmt.Appendf(nil, `{"version":1,"token":"example-%d","expires_at":%q}`, n, time.Now().Add(time.Minute).Format(time.RFC3339)), nil
		}}
		results := make(chan string, 8)
		for range cap(results) {
			go func() {
				lease, err := source.acquire(t.Context())
				if err != nil {
					results <- err.Error()
					return
				}
				results <- lease.token
			}()
		}
		synctest.Wait()
		assert.Equal(t, int32(1), calls.Load())
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := source.acquire(canceled)
		require.ErrorIs(t, err, context.Canceled)
		close(unblock)
		for range cap(results) {
			require.Equal(t, "example-1", <-results)
		}
		lease, err := source.acquire(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "example-1", lease.token)
		time.Sleep(time.Minute)
		lease, err = source.acquire(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "example-2", lease.token)
	})
}

func TestDaemonProviderInitiatorCanCancelIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		source := &daemonProvider{run: func(ctx context.Context) ([]byte, error) {
			calls.Add(1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return []byte(`{"version":1,"token":"shared"}`), nil
			}
		}}
		first, cancel := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		go func() {
			_, err := source.acquire(first)
			firstDone <- err
		}()
		synctest.Wait() // The first caller started the helper.
		secondDone := make(chan error, 1)
		go func() {
			lease, err := source.acquire(t.Context())
			if err == nil {
				assert.Equal(t, "shared", lease.token)
			}
			secondDone <- err
		}()
		synctest.Wait() // Both callers are waiting for the same refresh.
		cancel()
		synctest.Wait()
		select {
		case err := <-firstDone:
			assert.ErrorIs(t, err, context.Canceled)
		default:
			t.Error("canceled caller is still waiting for the helper")
		}
		close(release)
		require.NoError(t, <-secondDone)
		assert.Equal(t, int32(1), calls.Load())
	})
}

func TestDaemonProviderRenewsBeforeExpiry(t *testing.T) {
	for _, tc := range []struct{ ttl, renewAfter time.Duration }{
		{10 * time.Second, 9 * time.Second},
		{time.Hour, time.Hour - 30*time.Second},
	} {
		t.Run(tc.ttl.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &daemonProvider{run: func(context.Context) ([]byte, error) {
					return fmt.Appendf(nil, `{"version":1,"token":"example","expires_at":%q}`, time.Now().Add(tc.ttl).Format(time.RFC3339Nano)), nil
				}}
				initial, err := source.acquire(t.Context())
				require.NoError(t, err)
				time.Sleep(tc.renewAfter - time.Nanosecond)
				cached, err := source.acquire(t.Context())
				require.NoError(t, err)
				require.Same(t, initial, cached)
				time.Sleep(time.Nanosecond)
				renewed, err := source.acquire(t.Context())
				require.NoError(t, err)
				require.NotSame(t, initial, renewed)
			})
		})
	}
}

func TestDaemonProviderEndpointInput(t *testing.T) {
	if os.Getenv("KATA_TEST_PROVIDER_INPUT") != "" {
		input, err := io.ReadAll(os.Stdin)
		if err != nil || string(input) != `{"version":1,"endpoint":"https://kata.example.test:8443"}`+"\n" {
			os.Exit(1)
		}
		fmt.Print(`{"version":1,"token":"example"}`)
		os.Exit(0)
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("KATA_TEST_PROVIDER_INPUT", "1")
	entry := CatalogDaemonConfig{
		URL:                "https://kata.example.test:8443",
		CredentialProvider: []string{exe, "-test.run=^TestDaemonProviderEndpointInput$"},
	}
	require.NoError(t, entry.prepareTransport())
	lease, err := entry.Transport.provider.acquire(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "example", lease.token)
}

func TestDaemonProviderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		source := &daemonProvider{run: func(ctx context.Context) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		_, err := source.acquire(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, time.Minute, time.Since(start))
	})
}

func TestDaemonProviderExpiresOnEitherClock(t *testing.T) {
	now := time.Now()
	lease := daemonLease{expiresAt: now.Round(0).Add(time.Hour), deadline: now}
	assert.False(t, lease.valid(now))
	lease = daemonLease{expiresAt: now.Round(0), deadline: now.Add(time.Hour)}
	assert.False(t, lease.valid(now))
}

type daemonRequestFunc func(*http.Request) (*http.Response, error)

func (f daemonRequestFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDaemonProviderUnauthorizedOnlyInvalidatesSentLease(t *testing.T) {
	var runs, requests atomic.Int32
	source := &daemonProvider{run: func(context.Context) ([]byte, error) {
		runs.Add(1)
		// Even if the helper returns the same string, the new lease is independent.
		return []byte(`{"version":1,"token":"example"}`), nil
	}}
	ready, release := make(chan struct{}), make(chan struct{})
	base := daemonRequestFunc(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "Bearer example", r.Header.Get("Authorization"))
		switch requests.Add(1) {
		case 1:
			close(ready)
			<-release
		case 2:
		default:
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 401, Body: http.NoBody}, nil
	})
	const endpoint = "https://kata.example.test"
	var policy BearerPolicy
	policy.provider = source
	request := func() int {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, nil)
		if !assert.NoError(t, err) {
			return 0
		}
		resp, err := policy.Transport(base, "", endpoint).RoundTrip(r)
		if !assert.NoError(t, err) {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	done := make(chan int, 1)
	go func() { done <- request() }()
	<-ready
	assert.Equal(t, 401, request())
	assert.Equal(t, 200, request())
	assert.Equal(t, int32(2), runs.Load())
	close(release)
	assert.Equal(t, 401, <-done)
	assert.Equal(t, 200, request())
	assert.Equal(t, int32(2), runs.Load())
	assert.Equal(t, int32(4), requests.Load())
}

func TestDaemonProviderRejectsInvalidOutput(t *testing.T) {
	for _, data := range []string{
		`{"version":1,"token":""}`, `{"version":1,"token":"secret\nvalue"}`,
		`{"version":2,"token":"secret"}`, `{"version":1,"token":"secret","extra":true}`,
		`{"version":1,"token":"secret","expires_at":"2001-01-01T00:00:00Z"}`,
		`{"version":1,"token":"secret","expires_at":null}`,
		`{"version":1,"token":"secret","expires_at":"tomorrow"}`,
		`{"version":1,"token":"secret"}{}`, `{"version":1,"token":"secret","token":"second"}`,
	} {
		source := &daemonProvider{run: func(context.Context) ([]byte, error) { return []byte(data), nil }}
		_, err := source.acquire(t.Context())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	}
}

func TestDaemonProviderProcessErrors(t *testing.T) {
	if mode := os.Getenv("KATA_TEST_PROVIDER_ERROR"); mode != "" {
		_, _ = fmt.Fprint(os.Stderr, "example-sensitive")
		fmt.Print(`{"version":1,"token":"example-sensitive"}`)
		if mode == "oversized" {
			fmt.Print(strings.Repeat(" ", 16<<10))
			os.Exit(0)
		}
		os.Exit(1)
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, mode := range []string{"oversized", "failed"} {
		t.Setenv("KATA_TEST_PROVIDER_ERROR", mode)
		_, err := runDaemonProvider(t.Context(), []string{exe, "-test.run=^TestDaemonProviderProcessErrors$"}, "https://kata.example.test")
		require.Error(t, err)
		assert.NotErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), "example-sensitive")
	}
}
