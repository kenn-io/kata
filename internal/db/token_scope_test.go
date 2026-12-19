package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestActiveAPITokenGrantExpiresAtBoundary(t *testing.T) {
	expiresAt := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	token := APIToken{ID: 1, Actor: "worker", ExpiresAt: &expiresAt, Scope: &APITokenScope{Kind: APITokenScopeIssueSubtree, ProjectUID: "project", RootIssueUID: "root"}}
	require.True(t, ActiveAPITokenGrantMatches(token, token, expiresAt.Add(-time.Nanosecond)))
	require.False(t, ActiveAPITokenGrantMatches(token, token, expiresAt))
}

func TestActiveAPITokenGrantMatchesUnscopedNonExpiringToken(t *testing.T) {
	token := APIToken{ID: 1, Actor: "member"}
	require.True(t, ActiveAPITokenGrantMatches(token, token, time.Now().UTC()))
}

// Contract: token.created events written before the access level replay as
// write, and an unknown level is refused rather than replayed.
func TestDecodeReplayTokenCreatedAccess(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for payload, want := range map[string]APITokenAccess{
		`{"token_id":1,"token_hash":"` + hash + `","target_actor":"automation"}`:                  APITokenAccessWrite,
		`{"token_id":1,"token_hash":"` + hash + `","target_actor":"viewer","access":"read"}`:      APITokenAccessRead,
		`{"token_id":1,"token_hash":"` + hash + `","target_actor":"automation","access":"write"}`: APITokenAccessWrite,
	} {
		record, err := DecodeReplayTokenCreated([]byte(payload))
		require.NoError(t, err, payload)
		require.Equal(t, want, record.Access, payload)
	}
	_, err := DecodeReplayTokenCreated([]byte(`{"token_id":1,"token_hash":"` + hash + `","target_actor":"viewer","access":"admin"}`))
	require.ErrorContains(t, err, `unknown token access "admin"`)
}

func TestAPITokenDigest(t *testing.T) {
	// Write tokens keep the plain sha256 that releases before read-only tokens
	// look up; read tokens store a digest no plain sha256 lookup can reach.
	const plain = "2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b"
	const read = "39f3993aaf693abe57d4cc8182f3fb2361dcf7fc52bfe00ef76bc410d443351e"
	require.Equal(t, plain, APITokenDigest("secret", APITokenAccessWrite))
	require.Equal(t, plain, APITokenDigest("secret", ""))
	require.Equal(t, read, APITokenDigest("secret", APITokenAccessRead))
	w, r := APITokenLookupDigests("secret")
	require.Equal(t, plain, w)
	require.Equal(t, read, r)
}
