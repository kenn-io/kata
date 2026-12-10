package dbtest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkCommentReadGraph(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	source, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "worker", Title: "Reply issue"})
	require.NoError(t, err)
	target, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Author: "worker", Title: "Finding issue"})
	require.NoError(t, err)
	finding, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "finder", Body: "Finding"})
	require.NoError(t, err)
	reply, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "worker", Body: "Answer", ReplyToUID: finding.UID, ReplyKind: "reply"})
	require.NoError(t, err)
	query := db.CommentGraphQuery{ProjectID: p.ID}
	graph, err := store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 2)
	query.AllowedIssueIDs = []int64{source.ID}
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)
	require.Empty(t, graph.Comments[0].Comment.ReplyToUID, "hidden target must be redacted before projection")
	// 70,000 exceeds both SQLite's and Postgres's bind-parameter caps.
	large := []int64{source.ID}
	for i := range int64(69_999) {
		large = append(large, 1_000_000+i) // distinct IDs with no issue row
	}
	query.AllowedIssueIDs = large
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)
	for _, reference := range []*db.CommentGraphReference{
		{UID: reply.UID},
		{Suffix: strings.ToLower(reply.UID[len(reply.UID)-6:]), IssueID: source.ID},
	} {
		graph, err = store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: p.ID, AllowedIssueIDs: large, Reference: reference})
		require.NoError(t, err)
		require.Len(t, graph.Comments, 1)
		require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)
	}
	graph, err = store.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: p.ID, AllowedIssueIDs: large, SelectedIssueID: source.ID})
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Equal(t, reply.UID, graph.Comments[0].Comment.UID)
	require.Empty(t, graph.Comments[0].Comment.ReplyToUID)
	require.Contains(t, graph.CommentUIDsByProject[p.ID], reply.UID)
	query.AllowedIssueIDs = []int64{}
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Empty(t, graph.Comments)
	query.AllowedIssueIDs = nil
	ui, ok := store.(db.UIStore)
	require.True(t, ok)
	snapshot, err := ui.ReadUISnapshot(ctx, db.UISnapshotQuery{ProjectUID: p.UID, SelectedIssueUID: source.UID})
	require.NoError(t, err)
	require.Len(t, snapshot.CommentGraph.Comments, 2, "snapshot retains graph rows under its captured cursor")
	snapshot, err = ui.ReadUISnapshot(ctx, db.UISnapshotQuery{ProjectUID: p.UID, SelectedIssueUID: source.UID, AllowedIssueIDs: large})
	require.NoError(t, err)
	require.Equal(t, "available", snapshot.SelectedState)
	require.Len(t, snapshot.CommentGraph.Comments, 1)
	require.Equal(t, reply.UID, snapshot.CommentGraph.Comments[0].Comment.UID)
	require.Empty(t, snapshot.CommentGraph.Comments[0].Comment.ReplyToUID)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	current, err := store.IssueByID(ctx, target.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: target.ID, FromProjectID: p.ID, ToProjectID: other.ID, IfMatchRev: current.Revision, Actor: "worker"})
	require.NoError(t, err)
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Len(t, graph.Comments, 1)
	require.Equal(t, "moved", graph.Targets[finding.UID].Status)
	require.Equal(t, target.UID, graph.Targets[finding.UID].Record.IssueUID)
	require.Contains(t, graph.CommentUIDsByProject[other.ID], finding.UID)
	_, err = store.PurgeIssue(ctx, target.ID, "worker", nil)
	require.NoError(t, err)
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Equal(t, "removed", graph.Targets[finding.UID].Status)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: source.ID, Author: "worker", Body: "Pending answer", ReplyToUID: "01AAAAAAAAAAAAAAAAAAAAAAAA", ReplyKind: "reply"})
	require.NoError(t, err)
	graph, err = store.ReadCommentGraph(ctx, query)
	require.NoError(t, err)
	require.Equal(t, "pending", graph.Targets["01AAAAAAAAAAAAAAAAAAAAAAAA"].Status)
	return nil
}
