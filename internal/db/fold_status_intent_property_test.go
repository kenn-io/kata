//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package db

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

type foldStatusTransition struct {
	explicit, closed, snapshot bool
	uidSuffix, originSuffix    string
	counter                    int64
}

func TestFoldStatusIntentMatchesTraceForGeneratedPermutations(t *testing.T) {
	transitions := hegel.Composite(func(tc hegel.TestCase) foldStatusTransition {
		return foldStatusTransition{
			explicit:     hegel.Draw(tc, hegel.Booleans()),
			closed:       hegel.Draw(tc, hegel.Booleans()),
			snapshot:     hegel.Draw(tc, hegel.Booleans()),
			uidSuffix:    hegel.Draw(tc, hegel.Text()),
			originSuffix: hegel.Draw(tc, hegel.Text()),
			counter:      hegel.Draw(tc, hegel.Integers[int64](0, math.MaxInt64)),
		}
	})
	hegel.Test(t, func(ht *hegel.T) {
		sharedTick := hegel.Draw(ht, hegel.Integers[int64](ImportedCloseClockLimit, math.MaxInt64))
		tiedPhysical := hegel.Draw(ht, hegel.Booleans())
		events := []FoldEvent{testEvent("issue.created", 0, `{"uid":"issue-1","status":"open"}`)}
		expectedState, expectedIntent := "open", ""
		// Lists alone favors short histories, so draw the length.
		count := hegel.Draw(ht, hegel.Integers(1, 40))
		for index, transition := range hegel.Draw(ht, hegel.Lists(transitions).MinSize(count).MaxSize(count)) {
			i := index + 1
			explicit, closed := transition.explicit, transition.closed
			state := "open"
			if closed {
				state = "closed"
			}
			var event FoldEvent
			if explicit {
				kind := "issue.reopened"
				if closed {
					kind = "issue.closed"
				}
				event = testEvent(kind, int64(i), `{}`)
			} else {
				kind := "issue.updated"
				if transition.snapshot {
					kind = "issue.snapshot"
				}
				event = testEvent(kind, int64(i), fmt.Sprintf(`{"uid":"issue-1","status":%q}`, state))
				if state != expectedState {
					expectedIntent = ""
				}
			}
			event.UID = fmt.Sprintf("intent-%d-%s", i, transition.uidSuffix)
			event.OriginInstanceUID = "example-origin-" + transition.originSuffix
			if tiedPhysical {
				event.HLCPhysicalMS = sharedTick
				event.HLCCounter = int64(i)
			} else {
				event.HLCCounter = transition.counter
			}
			if explicit {
				expectedIntent = event.UID
			}
			expectedState = state
			events = append(events, event)
		}
		// Any arrival permutation must produce the chronological model's state and
		// intent. All permutations are reachable, not only a reversal of the fixture.
		for i := len(events) - 1; i > 0; i-- {
			// Drawing zero keeps the order, so failures shrink to the fewest swaps.
			j := i - hegel.Draw(ht, hegel.Integers(0, i))
			events[i], events[j] = events[j], events[i]
		}
		got := FoldEvents(events).Issues["issue-1"]
		require.Equal(ht, expectedState, got.Status)
		require.Equal(ht, expectedIntent, got.StatusIntentUID)
	})
}
