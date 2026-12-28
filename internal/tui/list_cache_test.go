package tui

import (
	"testing"

	"go.kenn.io/kata/internal/tui/tuiclient"
)

func TestVisibleRowsAcrossNavigationAndEdits(t *testing.T) {
	a, b := testIssue("a"), testIssue("b")
	lm := listModel{}.applyFetched(initialFetchMsg{issues: []tuiclient.Issue{a, b}})
	rows := lm.visibleRows()
	lm.cursor++
	if &lm.visibleRows()[0] != &rows[0] {
		t.Error("moving the cursor rebuilt the queue")
	}
	lm.filter.Labels = []string{"urgent"}
	if len(lm.visibleRows()) != 0 {
		t.Fatal("label filter still shows unlabelled issues")
	}
	lm.filter.Labels = nil
	lm = lm.droppingIssues(a.UID, []string{a.UID})
	if got := lm.visibleRows(); len(got) != 1 || got[0].issue.UID != b.UID {
		t.Fatal("deleted issue still in queue")
	}
	b.DeadlineOnDate = "2030-01-01"
	lm = lm.withCurrentIssue(b)
	if lm.visibleRows()[0].issue.DeadlineOnDate != b.DeadlineOnDate {
		t.Fatal("queue still shows old deadline")
	}
}

func TestVisibleRowsReflectRefetchedTitle(t *testing.T) {
	issue := testIssue("a")
	lm := listModel{}.applyFetched(initialFetchMsg{issues: []tuiclient.Issue{issue}})
	issue.Title = "Updated title"
	lm = lm.applyFetched(refetchedMsg{issues: []tuiclient.Issue{issue}})
	if got := lm.visibleRows()[0].issue.Title; got != issue.Title {
		t.Fatalf("title after refetch = %q, want %q", got, issue.Title)
	}
}

func TestVisibleRowsFollowExpansionSortAndView(t *testing.T) {
	parent := testIssue("aaa1", withCounts(2, 2))
	first := testIssue("bbb2", withParent("aaa1"))
	urgent := testIssue("ccc3", withParent("aaa1"))
	urgent.Priority = new(int64(0))
	lm := listModel{}.applyFetched(initialFetchMsg{issues: []tuiclient.Issue{parent, first, urgent}})
	assertQueueShortIDs(t, lm.visibleRows(), []string{"aaa1"})

	lm = lm.setExpanded(true)
	assertQueueShortIDs(t, lm.visibleRows(), []string{"aaa1", "bbb2", "ccc3"})
	lm.childSort = childSortPriority
	assertQueueShortIDs(t, lm.visibleRows(), []string{"aaa1", "ccc3", "bbb2"})
	lm = lm.setExpanded(false)
	assertQueueShortIDs(t, lm.visibleRows(), []string{"aaa1"})
	lm.viewMode = issueListViewFlat
	assertQueueShortIDs(t, lm.visibleRows(), []string{"aaa1", "bbb2", "ccc3"})
}
