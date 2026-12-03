package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestPendingClaimExpired(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ttl := int64(300)
	for _, tc := range []struct {
		name    string
		kind    string
		age     time.Duration
		expired bool
	}{
		{"hard at limit", "hard", 24 * time.Hour, false},
		{"hard beyond limit", "hard", 24*time.Hour + time.Second, true},
		{"timed before limit", "timed", 4 * time.Minute, false},
		{"timed at limit", "timed", 5 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := PendingClaimRequest{ClaimKind: tc.kind, TTLSeconds: &ttl, RequestedAt: now.Add(-tc.age)}
			assert.Equal(t, tc.expired, PendingClaimExpired(pending, now))
		})
	}
}

func TestClaimReceivedAgeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		ttl     time.Duration
		seconds int64
		expired bool
	}{
		{"timed", 5 * time.Minute, 299, false},
		{"timed", 5 * time.Minute, 300, true},
		{"hard", 0, 86400, false},
		{"hard", 0, 86401, true},
		{"timed", time.Minute, 0, false},
		{"hard", 0, 1 << 62, true},
	} {
		ttl := int64(tc.ttl / time.Second)
		request := PendingClaimRequest{ClaimKind: tc.kind, TTLSeconds: &ttl, RequestedAt: time.Now().Add(-ClaimReceivedAge(tc.seconds))}
		assert.Equal(t, tc.expired, PendingClaimExpired(request, request.RequestedAt.Add(ClaimReceivedAge(tc.seconds))))
	}
}

func TestClaimAgeAccumulatesPerHop(t *testing.T) {
	age := 2 * time.Minute
	for range 2 {
		age = ClaimReceivedAge(ClaimAgeSeconds(age))
	}
	assert.Equal(t, 120*time.Second, age)
	assert.EqualValues(t, 299, ClaimAgeSeconds(299*time.Second+900*time.Millisecond))
}

func TestSameClaimGateHolderPreservesLegacyClientKindCompatibility(t *testing.T) {
	claim := IssueClaim{Holder: "worker", HolderInstanceUID: "instance", ClientKind: "old-cli"}
	for _, clientKind := range []string{"new-cli", "host:v1", "spoke-host:v1:caller-controlled"} {
		principal := ClaimPrincipal{Holder: "worker", HolderInstanceUID: "instance", ClientKind: clientKind}
		assert.True(t, SameClaimGateHolder(claim, principal))
	}
}

func TestSameClaimGateHolderIncludesMountedSubjectIdentity(t *testing.T) {
	claim := IssueClaim{Holder: "spoke", HolderInstanceUID: "instance", ClientKind: "spoke-host:v1:first"}
	owner := ClaimPrincipal{Holder: "spoke", HolderInstanceUID: "instance", ClientKind: "spoke-host:v1:first", AuthenticatedHost: true}
	other := ClaimPrincipal{Holder: "spoke", HolderInstanceUID: "instance", ClientKind: "spoke-host:v1:second", AuthenticatedHost: true}

	assert.True(t, SameClaimGateHolder(claim, owner))
	assert.False(t, SameClaimGateHolder(claim, other))
}
