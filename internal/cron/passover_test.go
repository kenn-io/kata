package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A cutoff advances only Through, never the interval anchor; advancing clears
// a frozen latest scan. A nonadvancing cutoff preserves the complete progress.
func TestApplyPassover(t *testing.T) {
	anchor, through := at(t, "2026-01-01T00:00:00Z"), at(t, "2026-01-01T06:00:00Z")
	p := RecurringProgress{Version: 1, Anchor: anchor, Through: through, Scan: &RecurringScan{DefinitionEventUID: definitionUID, Cursor: through.Add(time.Hour), Until: through.Add(2 * time.Hour)}}
	for _, cutoff := range []time.Time{anchor.Add(-time.Hour), anchor, through} {
		got, e := ApplyPassover(p, cutoff)
		require.NoError(t, e)
		require.Equal(t, p, got)
	}
	got, e := ApplyPassover(p, through.Add(time.Second))
	require.NoError(t, e)
	require.Equal(t, RecurringProgress{Version: 1, Anchor: anchor, Through: through.Add(time.Second)}, got)
	require.NotNil(t, p.Scan, "input remains unchanged")

	for _, cutoff := range []time.Time{{}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("offset", 3600))} {
		_, e := ApplyPassover(p, cutoff)
		require.ErrorIs(t, e, ErrInvalid)
	}
	p.Version = 0
	_, e = ApplyPassover(p, at(t, "2026-01-02T00:00:00Z"))
	require.ErrorIs(t, e, ErrInvalid)
}
