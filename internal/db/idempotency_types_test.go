package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaimNextReadyKeyDigest(t *testing.T) {
	got := ClaimNextReadyKeyDigest("01ARZ3NDEKTSV4RRFFQ69G5FAV", "retry-key")
	require.Equal(t, "83f4d10448343b424a820a05468e7d20cb15e18ff103c01b65384574a81a0e9e", got)
}
