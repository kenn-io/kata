package db

import (
	"fmt"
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

func TestValidateFederationEventClocks(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		ahead   time.Duration
		refused bool
	}{
		{"past", -time.Minute, false},
		{"nine minutes", 9 * time.Minute, false},
		{"at limit", 10 * time.Minute, false},
		{"past limit", 10*time.Minute + time.Millisecond, true},
		{"eleven minutes", 11 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []FederationIngestEvent{{Event: RemoteEvent{EventUID: "event-a", HLCPhysicalMS: now.Add(tc.ahead).UnixMilli()}}}
			err := ValidateFederationEventClock(events[0].Event, now)
			if tc.refused {
				assert.ErrorIs(t, err, ErrFederationIngestValidation)
				assert.ErrorContains(t, err, "event-a")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateFederationEventClockFarFuture(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	event := FederationIngestEvent{Event: RemoteEvent{EventUID: "event-a", HLCPhysicalMS: future.UnixMilli()}}
	err := ValidateFederationEventClock(event.Event, now)
	assert.ErrorContains(t, err, fmt.Sprintf("%dd", (future.UnixMilli()-now.UnixMilli())/(24*60*60*1000)))
}
