package dbtest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/sqlcount"
)

// BenchmarkUISnapshotGraph measures a snapshot that shows the graph of one
// issue: 500 densely linked issues in a store of 1,000. store must count
// statements run under a sqlcount.Counter context; the benchmark reports them
// as stmts/op. afterSeed runs once the issues and links exist, so that a
// backend can collect table statistics.
func BenchmarkUISnapshotGraph(b *testing.B, store db.Storage, afterSeed func()) {
	const issueCount, graphIssues, family = 1000, 500, 10
	ctx := b.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(b, err)
	body := strings.Repeat("example body text ", 114) // about 2 KB
	issues := make([]db.Issue, issueCount)
	for i := range issues {
		issues[i], _, err = store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: fmt.Sprintf("Issue %d", i), Body: body, Author: "tester",
		})
		require.NoError(b, err)
	}
	link := func(from, to int, kind string) {
		_, err := store.CreateLink(ctx, db.CreateLinkParams{
			FromIssueID: issues[from].ID, ToIssueID: issues[to].ID, Type: kind, Author: "tester",
		})
		require.NoError(b, err)
	}
	// Nine issues of each family are children of the tenth, four pairs block
	// each other, and each issue is related to its counterpart in the next
	// family of the same graph.
	for i := range issues {
		member := i % family
		if member != 0 {
			link(i, i-member, "parent")
		}
		if i%graphIssues+family < graphIssues {
			link(i, i+family, "related")
		}
		if member%2 == 1 && member != family-1 {
			link(i, i+1, "blocks")
		}
	}
	afterSeed()

	var counter sqlcount.Counter
	countCtx := counter.Context(ctx)
	read := func() {
		snapshot, err := store.(db.UIStore).ReadUISnapshot(countCtx, db.UISnapshotQuery{
			View: "all-open", SelectedIssueUID: issues[0].UID, IncludeGraph: true, Limit: 1,
		})
		if err != nil || len(snapshot.GraphIssues) != graphIssues {
			b.Fatalf("snapshot graph: %d issues, error %v", len(snapshot.GraphIssues), err)
		}
	}
	// The first read may also load caches.
	read()
	counter.Reset()
	for b.Loop() {
		read()
	}
	b.ReportMetric(float64(counter.Count())/float64(b.N), "stmts/op")
}
