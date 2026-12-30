//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package db

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Whole-value maximum is associative/commutative/idempotent and preserves the
// winner's attribution, including optional paused_at, across equal timestamps.
func TestCronPassoverFoldProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		base := time.Unix(hegel.Draw(ht, hegel.Integers[int64](-62135596799, 253402214399)), 0).UTC()
		values := make([]jsontext.Value, 3)
		for i := range values {
			at := base.Add(time.Duration(hegel.Draw(ht, hegel.Integers(0, 5))) * time.Second)
			actor := hegel.Draw(ht, hegel.SampledFrom([]string{"operator", "worker", "zz"}))
			var paused *time.Time
			if hegel.Draw(ht, hegel.Booleans()) {
				paused = &base
			}
			values[i] = passoverValue(ht, at, actor, paused)
		}
		fold := func(a, b jsontext.Value) jsontext.Value {
			v, e := FoldCronPassover(a, b)
			require.NoError(ht, e)
			return v
		}
		a, b, c := values[0], values[1], values[2]
		require.Equal(ht, fold(a, b), fold(b, a))
		require.Equal(ht, fold(fold(a, b), c), fold(a, fold(b, c)))
		require.Equal(ht, fold(a, a), fold(nil, a))
		// Independent ordered-maximum oracle, including complete attribution.
		expected := canonicalJSON(values[0])
		var first CronPassover
		require.NoError(ht, json.Unmarshal(values[0], &first))
		expectedTime := first.Through
		for _, raw := range values[1:] {
			var candidate CronPassover
			require.NoError(ht, json.Unmarshal(raw, &candidate))
			canonical := canonicalJSON(raw)
			if candidate.Through.After(expectedTime) || (candidate.Through.Equal(expectedTime) && bytes.Compare(canonical, expected) > 0) {
				expected, expectedTime = canonical, candidate.Through
			}
		}
		require.Equal(ht, expected, fold(fold(a, b), c))
	}, hegel.WithTestCases(1000))
}
