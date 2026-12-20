package uuidutil_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/twentysync"
	"go.kenn.io/kata/internal/uuidutil"
)

func TestProviderUUIDNormalization(t *testing.T) {
	for _, provider := range []struct {
		name  string
		parse func(string) (string, error)
	}{{"linear", db.CanonicalLinearID}, {"plane", planesync.CanonicalID}, {"twenty", twentysync.CanonicalID}} {
		t.Run(provider.name, func(t *testing.T) {
			for _, value := range []string{"ABCDEFABCDEF4ABC8DEFABCDEFABCDEF", "ABCDEFAB-CDEF-4ABC-8DEF-ABCDEFABCDEF"} {
				got, err := provider.parse(value)
				require.NoError(t, err)
				require.Equal(t, "abcdefab-cdef-4abc-8def-abcdefabcdef", got)
			}
			for _, value := range []string{"", " abcdefab-cdef-4abc-8def-abcdefabcdef", "{abcdefab-cdef-4abc-8def-abcdefabcdef}", "abcdefab-cdef-4abc-8def-abcdefabcdeg"} {
				_, err := provider.parse(value)
				require.EqualError(t, err, provider.name+" identity must be a UUID")
			}
		})
	}
}

func TestCanonicalStrictShapes(t *testing.T) {
	const want = "abcdefab-cdef-4abc-8def-abcdefabcdef"
	for _, value := range []string{"ABCDEFABCDEF4ABC8DEFABCDEFABCDEF", "ABCDEFAB-CDEF-4ABC-8DEF-ABCDEFABCDEF"} {
		got, ok := uuidutil.Canonical(value)
		require.True(t, ok)
		require.Equal(t, want, got)
	}
	for _, value := range []string{"{abcdefab-cdef-4abc-8def-abcdefabcdef}", "urn:uuid:" + want, "abcdefab-cdef-4abc8defabcdefabcd", "abcdefab_cdef-4abc-8def-abcdefabcdef"} {
		got, ok := uuidutil.Canonical(value)
		require.False(t, ok, value)
		require.Empty(t, got)
	}
}
