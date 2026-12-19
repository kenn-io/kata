package daemon

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestClaimNextFingerprintWithoutLabels(t *testing.T) {
	p := db.ClaimNextReadyParams{
		Actor: "alice", Principal: db.ClaimPrincipal{Holder: "alice"}, TTL: 5 * time.Minute,
	}
	for _, labels := range [][]string{nil, {}} {
		p.Filter.Labels, p.Filter.ExcludeLabels = labels, labels
		got, err := claimNextFingerprint("project", p, nil)
		require.NoError(t, err)
		require.Equal(t, "a000b163a3048c1baaee0dbbd1066ad97c3cb3d1bb8ed99603024534fb0624d0", got)
	}
}

func TestClaimNextFingerprint(t *testing.T) {
	p := db.ClaimNextReadyParams{
		Actor: "alice", Principal: db.ClaimPrincipal{Holder: "worker", HolderInstanceUID: "instance"}, TTL: 5 * time.Minute,
		Filter: db.ReadyIssuesFilter{Labels: []string{"Queue", "api", "API"}, ExcludeLabels: []string{"paused", "Later"}},
	}
	got, err := claimNextFingerprint("project", p, nil)
	require.NoError(t, err)
	require.Equal(t, "03c6ac47b9fb00d5a88275f786b588f33e4c0ccbd38075b7591cd0a1b721da1b", got)
	other, err := claimNextFingerprint("other", p, nil)
	require.NoError(t, err)
	require.NotEqual(t, got, other)
	p.Principal.HolderInstanceUID = "other"
	other, err = claimNextFingerprint("project", p, nil)
	require.NoError(t, err)
	require.NotEqual(t, got, other)
	p.Actor = "\xff"
	invalid, err := claimNextFingerprint("project", p, nil)
	require.Error(t, err)
	require.Empty(t, invalid)
}
