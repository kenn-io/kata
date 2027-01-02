//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package tui

import (
	"fmt"
	"math"
	"testing"

	"hegel.dev/go/hegel"
)

func TestDetailLiveRefreshSettlesEveryCompletionOrderProperty(t *testing.T) {
	for _, readErrors := range []bool{false, true} {
		for orderIndex, order := range detailCompletionOrders(4) {
			t.Run(fmt.Sprintf("%t/%d", readErrors, orderIndex), func(t *testing.T) {
				hegel.Test(t, func(ht *hegel.T) {
					events := hegel.Integers[uint8](0, math.MaxUint8)
					if hegel.Draw(ht, hegel.Booleans()) { // Bursts at the coalescing boundaries.
						events = hegel.SampledFrom([]uint8{0, 1, 31, 32, 33, 255})
					}
					var counts [4]uint8
					for i := range counts {
						counts[i] = hegel.Draw(ht, events)
					}
					checkDetailLiveRefreshSettles(ht, readErrors, order, counts)
				})
			})
		}
	}
}
