//go:build linux

package client

import (
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// silentAddress returns a loopback address that drops every new SYN, the way
// an offline private-network peer does: a listener with a zero-length accept
// queue that one completed connection already fills. Linux drops SYNs to a
// full accept queue instead of refusing them.
func silentAddress(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Close(fd) })
	require.NoError(t, syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	require.NoError(t, syscall.Listen(fd, 0))
	sa, err := syscall.Getsockname(fd)
	require.NoError(t, err)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(sa.(*syscall.SockaddrInet4).Port))
	filler, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = filler.Close() })
	return addr
}

// A remote client given the default CLI budget must give up on an address
// that never answers while its request budget still has room for the next
// resolved address.
func TestRemoteClientDialGivesUpOnSilentAddressWithinRequestBudget(t *testing.T) {
	t.Parallel()
	addr := silentAddress(t)
	c, err := NewHTTPClientForTarget(t.Context(), "https://hub.example", TargetAuth{}, Opts{Timeout: DefaultHTTPTimeout})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/api/v1/ping", nil)
	require.NoError(t, err)

	resp, err := c.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}

	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr, "request should fail in the dial, not at the client deadline")
	assert.Equal(t, "dial", opErr.Op)
	assert.True(t, opErr.Timeout(), "dial error should be a timeout: %v", opErr)
}
