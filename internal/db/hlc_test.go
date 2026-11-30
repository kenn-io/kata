package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestHLCNextAdvancesCounterWhenClockDoesNotMoveForward(t *testing.T) {
	now := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	first := NextEventHLCValue(EventHLCTimestamp{}, now)
	second := NextEventHLCValue(first, now.Add(-time.Second))

	assert.Equal(t, first.PhysicalMS, second.PhysicalMS)
	assert.Equal(t, first.Counter+1, second.Counter)
}

func TestHLCAdvanceMovesPastIncomingForeignTimestamp(t *testing.T) {
	now := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	local := EventHLCTimestamp{PhysicalMS: now.UnixMilli(), Counter: 2}
	incoming := EventHLCTimestamp{PhysicalMS: now.Add(time.Second).UnixMilli(), Counter: 4}

	got := AdvanceEventHLC(local, incoming, now)

	assert.Equal(t, incoming.PhysicalMS, got.PhysicalMS)
	assert.Equal(t, incoming.Counter+1, got.Counter)
}

func TestCompareEventHLC(t *testing.T) {
	cases := []struct {
		name string
		a, b EventHLCTimestamp
		want int
	}{
		{"equal", EventHLCTimestamp{10, 3}, EventHLCTimestamp{10, 3}, 0},
		{"physical before counter", EventHLCTimestamp{9, 99}, EventHLCTimestamp{10, 0}, -1},
		{"physical after counter", EventHLCTimestamp{10, 0}, EventHLCTimestamp{9, 99}, 1},
		{"counter before", EventHLCTimestamp{10, 2}, EventHLCTimestamp{10, 3}, -1},
		{"counter after", EventHLCTimestamp{10, 3}, EventHLCTimestamp{10, 2}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, CompareEventHLC(tc.a, tc.b)) })
	}
}

func TestFoldClockTieBreakers(t *testing.T) {
	base := FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "a", EventUID: "a"}
	assert.Less(t, compareClock(base, FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "b", EventUID: "a"}), 0)
	assert.Less(t, compareClock(base, FoldClock{HLCPhysicalMS: 10, HLCCounter: 2, OriginInstanceUID: "a", EventUID: "b"}), 0)
	assert.Greater(t, compareClock(base, FoldClock{HLCPhysicalMS: 9, HLCCounter: 99, OriginInstanceUID: "z", EventUID: "z"}), 0)
}
