package db

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFoldParentLinksMatchFullScan(t *testing.T) {
	indexed := FoldEvents(nil)
	reference := FoldEvents(nil)
	rng := rand.New(rand.NewSource(1349)) //nolint:gosec // G404: reproducible regression fixture.
	for i := range 2000 {
		child := fmt.Sprintf("child-%d", rng.Intn(80))
		parent := fmt.Sprintf("parent-%d", rng.Intn(8))
		typ := "parent"
		if i%7 == 0 {
			typ = "blocks"
		}
		present := i%5 != 0
		clock := FoldClock{HLCPhysicalMS: int64(rng.Intn(50)), EventUID: fmt.Sprint(i)}
		// The pre-index algorithm scanned all links to clear older parents.
		if typ == "parent" && present {
			for key, state := range reference.Links {
				if key.Type == "parent" && key.FromUID == child && key.ToUID != parent && state.Present && compareClock(state.Clock, clock) <= 0 {
					reference.Links[key] = FoldElementState{Present: false, Clock: clock, Author: state.Author}
				}
			}
		}
		reference.Links[FoldLinkKey{FromUID: child, ToUID: parent, Type: typ}] = FoldElementState{Present: present, Clock: clock, Author: "agent"}
		indexed.setLink(child, parent, typ, present, clock, "agent", "")
	}
	require.Equal(t, reference.Links, indexed.Links)
}

func BenchmarkFoldParentLinks(b *testing.B) {
	for _, count := range []int{2000, 20000} {
		b.Run(fmt.Sprintf("issues-%d", count), func(b *testing.B) {
			events := make([]FoldEvent, 0, count+700)
			for i := range count {
				e := testEvent("issue.created", int64(i+1), `{"title":"fixture","links":[{"type":"parent","to_issue_uid":"parent"}]}`)
				e.IssueUID = fmt.Sprintf("issue-%d", i)
				events = append(events, e)
			}
			for i := range 700 {
				e := testEvent("issue.links_changed", int64(count+i+1), `{"parent_set_uid":"new-parent"}`)
				e.IssueUID = fmt.Sprintf("issue-%d", i)
				events = append(events, e)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				FoldEvents(events)
			}
		})
	}
}
