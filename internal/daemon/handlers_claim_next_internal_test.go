package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestClaimNextFingerprint(t *testing.T) {
	got := claimNextFingerprint(db.ClaimNextReadyParams{
		Actor: "alice", Principal: db.ClaimPrincipal{Holder: "worker"}, TTL: 5 * time.Minute,
		Filter: db.ReadyIssuesFilter{Labels: []string{"Queue", "api", "API"}, ExcludeLabels: []string{"paused", "Later"}},
	}, "")
	require.Equal(t, "95d54fa80c0c82c50633ad3ae8a9eec789ef12e252f4fb3df8f783b01300f17a", got)
}
