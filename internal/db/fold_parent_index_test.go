package db

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

// Parent keys, including tombstones, remain indexed by child so replacement
// never needs to scan unrelated links.
func TestFoldParentIndexTracksEveryParentKey(t *testing.T) {
	p := FoldEvents(nil)
	p.setLink("child", "old", "parent", false, FoldClock{}, "a", "")
	p.setLink("child", "new", "parent", true, FoldClock{HLCPhysicalMS: 1}, "a", "")
	p.setLink("child", "other", "blocks", true, FoldClock{}, "a", "")
	require.Equal(t, map[string]struct{}{"old": {}, "new": {}}, p.parentsByChild["child"])
}

func TestFoldParentLinksMatchFullScan(t *testing.T) {
	indexed := FoldEvents(nil)
	reference := FoldEvents(nil)
	rng := rand.New(rand.NewSource(1349))
	for i := 0; i < 2000; i++ {
		child := fmt.Sprintf("child-%d", rng.Intn(80))
		parent := fmt.Sprintf("parent-%d", rng.Intn(8))
		typ := "parent"
		if i%7 == 0 {
			typ = "blocks"
		}
		present := i%5 != 0
		clock := FoldClock{HLCPhysicalMS: int64(rng.Intn(50)), EventUID: fmt.Sprint(i)}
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

func TestFoldParentLinksFromSnapshotsAndRewrites(t *testing.T) {
	created := testEvent("issue.created", 1, `{"links":[{"type":"parent","to_issue_uid":"child","incoming":true}]}`)
	created.IssueUID = "parent-a"
	child := testEvent("issue.created", 2, `{"title":"child"}`)
	child.IssueUID = "child"
	move := testEvent("issue.moved", 2, `{"to_project_uid":"project-1","snapshot":{"links":[{"type":"parent","to_issue_uid":"parent-b"}]}}`)
	move.IssueUID = "other-child"
	rewrite := testEvent("project.author_rewritten", 3, `{"from":"agent","to":"renamed"}`)
	replace := testEvent("issue.links_changed", 4, `{"parent_set_uid":"parent-c"}`)
	replace.IssueUID = "child"
	unlink := testEvent("issue.links_changed", 5, `{"parent_removed_uid":"parent-c"}`)
	unlink.IssueUID = "child"
	got := FoldEvents([]FoldEvent{unlink, replace, rewrite, move, child, created, created})
	old := got.Links[FoldLinkKey{FromUID: "child", ToUID: "parent-a", Type: "parent"}]
	require.False(t, old.Present)
	require.Equal(t, "renamed", old.Author)
	require.False(t, got.Links[FoldLinkKey{FromUID: "child", ToUID: "parent-c", Type: "parent"}].Present)
	require.True(t, got.Links[FoldLinkKey{FromUID: "other-child", ToUID: "parent-b", Type: "parent"}].Present)
}

func BenchmarkFoldParentLinks(b *testing.B) {
	for _, count := range []int{2000, 20000} {
		b.Run(fmt.Sprintf("issues-%d", count), func(b *testing.B) {
			events := make([]FoldEvent, 0, count+700)
			for i := 0; i < count; i++ {
				e := testEvent("issue.created", int64(i+1), `{"title":"fixture","links":[{"type":"parent","to_issue_uid":"parent"}]}`)
				e.IssueUID = fmt.Sprintf("issue-%d", i)
				events = append(events, e)
			}
			for i := 0; i < 700; i++ {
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
