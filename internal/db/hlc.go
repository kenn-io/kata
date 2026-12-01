package db

import (
	"cmp"
	"fmt"
	"time"
)

// EventHLCTimestamp is a hybrid logical clock value split into
// SQLite-sortable parts. Both backends share the same HLC arithmetic.
type EventHLCTimestamp struct {
	PhysicalMS int64
	Counter    int64
}

// CompareEventHLC orders timestamps by physical time and then counter.
func CompareEventHLC(a, b EventHLCTimestamp) int {
	return cmp.Or(cmp.Compare(a.PhysicalMS, b.PhysicalMS), cmp.Compare(a.Counter, b.Counter))
}

// NextEventHLCValue returns the next local timestamp after last, using now
// when wall time has advanced and the logical counter when it has not.
func NextEventHLCValue(last EventHLCTimestamp, now time.Time) EventHLCTimestamp {
	n := now.UTC().UnixMilli()
	if n > last.PhysicalMS {
		return EventHLCTimestamp{PhysicalMS: n, Counter: 0}
	}
	return EventHLCTimestamp{PhysicalMS: last.PhysicalMS, Counter: last.Counter + 1}
}

// AdvanceEventHLC returns a local timestamp that is after both local and incoming.
func AdvanceEventHLC(local, incoming EventHLCTimestamp, now time.Time) EventHLCTimestamp {
	n := now.UTC().UnixMilli()
	maxPhysical := max(n, max(local.PhysicalMS, incoming.PhysicalMS))
	switch {
	case maxPhysical == local.PhysicalMS && maxPhysical == incoming.PhysicalMS:
		return EventHLCTimestamp{PhysicalMS: maxPhysical, Counter: max(local.Counter, incoming.Counter) + 1}
	case maxPhysical == local.PhysicalMS:
		return EventHLCTimestamp{PhysicalMS: maxPhysical, Counter: local.Counter + 1}
	case maxPhysical == incoming.PhysicalMS:
		return EventHLCTimestamp{PhysicalMS: maxPhysical, Counter: incoming.Counter + 1}
	default:
		return EventHLCTimestamp{PhysicalMS: maxPhysical, Counter: 0}
	}
}

// MaxFederationEventClockAhead limits clock skew on direct spoke pushes.
const MaxFederationEventClockAhead = 10 * time.Minute

// ValidateFederationEventClocks refuses a batch containing a future clock.
func ValidateFederationEventClocks(events []FederationIngestEvent, now time.Time) error {
	for _, item := range events {
		event := item.Event
		if event.HLCPhysicalMS > now.Add(MaxFederationEventClockAhead).UnixMilli() {
			clock := time.UnixMilli(event.HLCPhysicalMS).UTC()
			return fmt.Errorf("%w: event %s clock %s is %s ahead of the hub's clock; the limit is %s", ErrFederationIngestValidation, event.EventUID, clock.Format(time.RFC3339Nano), clock.Sub(now), MaxFederationEventClockAhead)
		}
	}
	return nil
}
