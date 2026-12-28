package tuiclient

import (
	"time"
)

// snapshotFixedNow is the wall-clock the snapshot tests freeze
// renderNow to so the "Nh ago" column stays deterministic across runs.
// Chosen to be deep in the future so any "X ago" deltas computed
// against fixture timestamps are stable. Tests that depend on the
// "ago" math compute fixture timestamps relative to this constant.
var snapshotFixedNow = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
