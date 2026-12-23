package issuecmd

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestDaemonClientPreTransmissionFailure(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)

	for _, canceled := range []bool{false, true} {
		name := "certificate rejection"
		if canceled {
			name = "canceled request"
		}
		t.Run(name, func(t *testing.T) {
			hc, err := cli.MarkDaemonHTTPClient(server.URL, &http.Client{})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if canceled {
				cancel()
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, nil)
			require.NoError(t, err)
			_, err = hc.Do(req) //nolint:gosec // loopback fixture only
			require.Error(t, err)
			if canceled {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				var certificateErr *tls.CertificateVerificationError
				require.ErrorAs(t, err, &certificateErr)
			}
			assert.Zero(t, requests.Load())

			for _, commandErr := range []error{err, createRequestError(err, false)} {
				classified := cli.ErrorFor(commandErr, true)
				assert.Equal(t, "daemon_unavailable", classified.Code)
				assert.NotContains(t, classified.Message, "mutation result may be unknown")
				assert.NotContains(t, classified.Message, "create outcome unknown")
				if canceled {
					assert.Contains(t, classified.Message, "canceled")
				} else {
					assert.Contains(t, classified.Message, "certificate")
				}
			}
		})
	}
}

func TestDaemonDialTimeoutDoesNotClaimCreateOutcomeUnknown(t *testing.T) {
	hc, err := cli.MarkDaemonHTTPClient("https://daemon.example", &http.Client{
		Transport: clitest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{IsTimeout: true}}
		}),
	})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://daemon.example/issues", nil)
	require.NoError(t, err)
	_, err = hc.Do(req) //nolint:gosec // fixture transport does not make network requests
	require.Error(t, err)
	classified := cli.ErrorFor(createRequestError(err, false), true)
	assert.Equal(t, "daemon_unavailable", classified.Code)
	assert.Equal(t, cli.ExitDaemonUnavail, classified.ExitCode)
	assert.NotContains(t, classified.Message, "outcome unknown")
	assert.NotContains(t, classified.Message, "mutation result may be unknown")
}
