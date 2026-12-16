package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestClaimNextFingerprint(t *testing.T) {
	p := db.ClaimNextReadyParams{
		Actor: "alice", Principal: db.ClaimPrincipal{Holder: "worker", HolderInstanceUID: "instance"}, TTL: 5 * time.Minute,
		Filter: db.ReadyIssuesFilter{Labels: []string{"Queue", "api", "API"}, ExcludeLabels: []string{"paused", "Later"}},
	}
	got := claimNextFingerprint("project", p)
	require.NotEqual(t, got, claimNextFingerprint("other", p))
	p.Principal.HolderInstanceUID = "other"
	require.NotEqual(t, got, claimNextFingerprint("project", p))
}
