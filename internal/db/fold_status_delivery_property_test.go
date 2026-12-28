//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package db_test

import (
	"cmp"
	"encoding/json/jsontext"
	"math"
	"testing"

	"hegel.dev/go/hegel"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// The independent oracle is lexicographic writer order. Generation deliberately
// includes tied prefixes, so all four clock components and equality are reached.
func TestReconcileFoldStatusIntentWriterFence(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		previousClock := db.FoldClock{HLCPhysicalMS: hegel.Draw(ht, hegel.Integers[int64](0, math.MaxInt64)), HLCCounter: hegel.Draw(ht, hegel.Integers[int64](0, math.MaxInt64)), OriginInstanceUID: "origin-" + hegel.Draw(ht, hegel.Text()), EventUID: "event-" + hegel.Draw(ht, hegel.Text())}
		incomingClock := db.FoldClock{HLCPhysicalMS: hegel.Draw(ht, hegel.Integers[int64](0, math.MaxInt64)), HLCCounter: hegel.Draw(ht, hegel.Integers[int64](0, math.MaxInt64)), OriginInstanceUID: "origin-" + hegel.Draw(ht, hegel.Text()), EventUID: "event-" + hegel.Draw(ht, hegel.Text())}
		if hegel.Draw(ht, hegel.Booleans()) {
			incomingClock.HLCPhysicalMS = previousClock.HLCPhysicalMS
		}
		if hegel.Draw(ht, hegel.Booleans()) {
			incomingClock.HLCCounter = previousClock.HLCCounter
		}
		if hegel.Draw(ht, hegel.Booleans()) {
			incomingClock.OriginInstanceUID = previousClock.OriginInstanceUID
		}
		if hegel.Draw(ht, hegel.Booleans()) {
			incomingClock.EventUID = previousClock.EventUID
		}
		order := []int{cmp.Compare(incomingClock.HLCPhysicalMS, previousClock.HLCPhysicalMS), cmp.Compare(incomingClock.HLCCounter, previousClock.HLCCounter), cmp.Compare(incomingClock.OriginInstanceUID, previousClock.OriginInstanceUID), cmp.Compare(incomingClock.EventUID, previousClock.EventUID)}
		newer := false
		for _, component := range order {
			if component != 0 {
				newer = component > 0
				break
			}
		}
		previous := db.FoldIssue{UID: "task", Status: "closed", StatusClock: previousClock}
		current := db.FoldIssue{UID: "task", Status: "closed"}
		want := "pending-close"
		if newer {
			current.Status = "open"
			current.StatusIntentUID = incomingClock.EventUID
			want = incomingClock.EventUID
		}
		incoming := db.FoldEvent{UID: incomingClock.EventUID, OriginInstanceUID: incomingClock.OriginInstanceUID, IssueUID: "task", Type: "issue.reopened", HLCPhysicalMS: incomingClock.HLCPhysicalMS, HLCCounter: incomingClock.HLCCounter, Payload: jsontext.Value(`{}`)}
		require.Equal(ht, want, db.ReconcileFoldStatusIntent(previous, current, "pending-close", []db.FoldEvent{incoming}))
	})
}
