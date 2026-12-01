package daemon_test

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/federation"
)

type federationOutcomeReporter struct{ reason any }

func (*federationOutcomeReporter) EventAllowed(string) bool { return true }
func (*federationOutcomeReporter) Enabled() bool            { return true }
func (*federationOutcomeReporter) SanitizeProperties(_ string, p map[string]any) (map[string]any, error) {
	return p, nil
}
func (r *federationOutcomeReporter) Capture(_ string, p map[string]any) error {
	r.reason = p["reason"]
	return nil
}

func TestFederationTransportFailureReason(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, "network"},
		{context.DeadlineExceeded, "timeout"},
	} {
		reporter := &federationOutcomeReporter{}
		daemon.NewSyncOutcomeObserver(reporter)("federation", 1, &federation.HubStatusError{Err: tc.err})
		require.Equal(t, tc.reason, reporter.reason)
	}
}
