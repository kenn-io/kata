package externaltest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/githubsync"
)

func checkGitHubLocalActivity(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "github-activity")
	require.NoError(t, err)
	base := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	at := base
	remote := githubsync.Issue{ID: 1, Number: 1, Title: "Initial", State: "open", CreatedAt: &base, UpdatedAt: &at}
	var config githubsync.Config
	pull := func() (db.ImportBatchResult, db.Issue) {
		batch := githubsync.BuildImportBatchWithConfig("github:example", config, []githubsync.Issue{remote}, nil, githubsync.ParentData{}, at)
		batch.ProjectID = project.ID
		result, _, err := store.ImportBatch(ctx, batch)
		require.NoError(t, err)
		mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", batch.Items[0].ExternalID)
		require.NoError(t, err)
		issue, err := store.IssueByID(ctx, *mapping.IssueID)
		require.NoError(t, err)
		return result, issue
	}
	_, issue := pull()
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "agent", "Completed locally", nil)
	require.NoError(t, err)
	_, _, _, err = store.ReopenIssue(ctx, issue.ID, "agent")
	require.NoError(t, err)
	at = base.Add(time.Minute)
	remote.State, remote.ClosedAt = "closed", new(at)
	_, issue = pull()
	require.Equal(t, "open", issue.Status)
	require.Nil(t, issue.ClosedAt)
	require.Nil(t, issue.ClosedReason)
	remote.ID, remote.Number, remote.State, remote.ClosedAt = 2, 2, "open", nil
	remote.Labels = []githubsync.Label{{Name: "bug"}, {Name: "docs"}}
	_, issue = pull()
	_, err = store.RemoveLabelAndEvent(ctx, issue.ID, db.LabelEventParams{EventType: "issue.unlabeled", Label: "bug", Actor: "agent"})
	require.NoError(t, err)
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issue.ID, Actor: "agent", Title: new("Local title")})
	require.NoError(t, err)
	config.TitlePrefix = new(false)
	pull()
	at = at.Add(time.Second)
	remote.Labels = []githubsync.Label{{Name: "bug"}, {Name: "ready"}}
	_, issue = pull()
	require.Equal(t, "Local title", issue.Title)
	kept, err := store.LabelsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, kept, 2, "the locally removed bug label stays removed")
	require.Equal(t, "github", kept[0].Label)
	require.Equal(t, "ready", kept[1].Label)
	// A second edit in the same GitHub second still arrives.
	remote.Body, remote.State, remote.ClosedAt = "Same second", "closed", new(at)
	_, issue = pull()
	require.Contains(t, issue.Body, "Same second")
	require.Equal(t, "closed", issue.Status)
	require.Equal(t, "Local title", issue.Title)
	config.TitlePrefix = nil
	remote.ID, remote.Number, remote.State, remote.ClosedAt = 3, 3, "open", nil
	remote.Labels, remote.Body = nil, ""
	_, issue = pull()
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Body: "local note", Author: "agent"})
	require.NoError(t, err)
	_, err = store.AddLabel(ctx, issue.ID, "local", "agent")
	require.NoError(t, err)
	local, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	at = base.Add(time.Hour)
	remote.ClosedAt = new(at)
	remote.Title, remote.Body, remote.State = "Edited", "New instructions", "closed"
	_, issue = pull()
	require.Contains(t, issue.Title, "Edited")
	require.Contains(t, issue.Body, "New instructions")
	require.Equal(t, "closed", issue.Status)
	require.True(t, issue.UpdatedAt.Equal(local.UpdatedAt))
	labels, err := store.LabelsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, labels, 1)
	require.Equal(t, "local", labels[0].Label)
	comments, err := store.CommentsByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "local note", comments[0].Body)
	folded, err := dbtest.FoldProjectIssues(ctx, store, project.ID)
	require.NoError(t, err)
	require.Equal(t, issue.Title, folded.Issues[issue.UID].Title)
	require.Equal(t, issue.Status, folded.Issues[issue.UID].Status)
	result, _ := pull()
	require.Equal(t, 1, result.Unchanged)
	remote.State, remote.ClosedAt = "open", nil
	at = at.Add(time.Minute)
	_, issue = pull()
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issue.ID, Actor: "agent", Title: new("Local title"), SetPriority: new(int64(1))})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "agent", "Finished locally", nil)
	require.NoError(t, err)
	at = at.Add(time.Minute)
	remote.Body = "Revised instructions"
	_, issue = pull()
	require.Contains(t, issue.Body, remote.Body)
	require.Equal(t, "Local title", issue.Title)
	require.Equal(t, "closed", issue.Status)
	require.Equal(t, new(int64(1)), issue.Priority)
	at = time.Now().UTC().Add(time.Minute)
	_, issue = pull()
	require.Equal(t, "closed", issue.Status)
	require.Equal(t, "Local title", issue.Title)
	remote.Title = "Changed upstream"
	remote.State = "closed"
	remote.ClosedAt = new(at)
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Contains(t, issue.Title, remote.Title)
	remote.State, remote.ClosedAt = "open", nil
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Equal(t, "open", issue.Status)

	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: issue.ID, Actor: "agent", TTL: time.Hour})
	require.NoError(t, err)
	claimed, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Equal(t, new("agent"), issue.Owner)
	require.Equal(t, claimed.AssignmentExpiresOn, issue.AssignmentExpiresOn)
	remote.Assignees = []githubsync.User{{Login: "agent"}}
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Equal(t, new("agent"), issue.Owner)
	require.Nil(t, issue.AssignmentExpiresOn)
	require.Greater(t, issue.Revision, claimed.Revision)
	folded, err = dbtest.FoldProjectIssues(ctx, store, project.ID)
	require.NoError(t, err)
	require.Nil(t, folded.Issues[issue.UID].AssignmentExpiresOn)
	remote.Assignees = []githubsync.User{{Login: "other"}}
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Equal(t, new("other"), issue.Owner)
	remote.Assignees = nil
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Nil(t, issue.Owner)

	// A mapping from before assignee tracking has no baseline.
	remote.ID++
	remote.Number++
	legacy := githubsync.BuildImportBatch("github:example", []githubsync.Issue{remote}, nil, at)
	legacy.ProjectID = project.ID
	legacy.SourceOwnsContent = false
	_, _, err = store.ImportBatch(ctx, legacy)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, legacy.Source, "issue", legacy.Items[0].ExternalID)
	require.NoError(t, err)
	require.Nil(t, mapping.SourceSnapshot)
	_, err = store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: *mapping.IssueID, Actor: "agent", TTL: time.Hour})
	require.NoError(t, err)
	_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: *mapping.IssueID, Actor: "agent", Body: new("Local body")})
	require.NoError(t, err)
	at = at.Add(time.Minute)
	_, issue = pull()
	require.Equal(t, new("agent"), issue.Owner)
	require.NotNil(t, issue.AssignmentExpiresOn)
	require.Contains(t, issue.Body, remote.Body)
	return nil
}
