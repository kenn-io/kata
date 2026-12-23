package dbtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/gitlabsync"
	"go.kenn.io/kata/internal/linearsync"
	"go.kenn.io/kata/internal/notionsync"
	"go.kenn.io/kata/internal/planesync"
	"go.kenn.io/kata/internal/todoistsync"
	"go.kenn.io/kata/internal/twentysync"
)

func checkImportLocalActivity(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	const workspace = "11111111-1111-4111-8111-111111111111"
	const projectID = "22222222-2222-4222-8222-222222222222"
	const id = "33333333-3333-4333-8333-333333333333"
	const state = "44444444-4444-4444-8444-444444444444"
	linear := linearsync.Config{WorkspaceID: workspace, TeamID: projectID}
	notion := notionsync.Config{DataSourceID: workspace, DatabaseID: projectID, TitlePropertyID: "title", StatusPropertyID: "status", AssigneePropertyID: "people", DoneStatusIDs: []string{"done"}}
	plane := planesync.Config{APIOrigin: "https://api.plane.so", WebOrigin: "https://app.plane.so", Workspace: "example-workspace", ProjectID: projectID}
	twenty := twentysync.Config{APIOrigin: "https://twenty.example", WebOrigin: "https://ui.example", WorkspaceID: workspace}
	batches := []db.ImportBatchParams{
		gitlabsync.BuildImportBatch("gitlab:example", gitlabsync.Config{}, []gitlabsync.Issue{{ID: 123, IID: 1, Title: "Task", State: "opened", CreatedAt: &at, UpdatedAt: &at}}, nil, gitlabsync.ParentData{}, at),
		{Source: "beads", Actor: "importer", SourceOwnsContent: true, Items: []db.ImportItem{{ExternalID: id, Title: "Task", Author: "alice", Status: "open", CreatedAt: at, UpdatedAt: at}}},
	}
	add := func(batch db.ImportBatchParams, err error) {
		require.NoError(t, err)
		batches = append(batches, batch)
	}
	add(linearsync.BuildImportBatch(linear.SourceKey(), linear, linearsync.Scope{WorkspaceID: workspace, TeamID: projectID, Name: "Example team"}, []linearsync.State{{ID: state, Type: "started"}}, []linearsync.Issue{{ID: id, TeamID: projectID, StateID: state, Identifier: "EX-1", Title: "Task", URL: "https://linear.app/example/issue/EX-1/task", CreatedAt: at, UpdatedAt: at}}))
	add(notionsync.BuildImportBatch("notion:"+workspace, notion, []notionsync.PageContent{{Page: notionsync.Page{ID: id, DataSourceID: workspace, URL: "https://www.notion.so/example-page", CreatedAt: at, UpdatedAt: at}, Title: "Task"}}))
	add(planesync.BuildImportBatch(plane.SourceKey(), plane, planesync.Project{ID: projectID, Identifier: "EX", Name: "Example project"}, []planesync.State{{ID: state, Group: "started"}}, []planesync.WorkItem{{ID: id, ProjectID: projectID, StateID: state, SequenceID: 1, Name: "Task", CreatedAt: at, UpdatedAt: at}}))
	add(todoistsync.BuildImportBatch(todoistsync.Config{APIOrigin: "https://api.todoist.com", AccountID: "1234567", ProjectID: "project123", HistorySince: "2026-09-01T00:00:00Z"}, []todoistsync.Task{{ID: "task123", ProjectID: "project123", Content: "Task", AddedAt: at, UpdatedAt: at, Priority: 4}}))
	add(twentysync.BuildImportBatch(twenty.SourceKey(), twenty, twentysync.Schema{StatusOptions: []string{"TODO", "IN_PROGRESS", "DONE"}}, []twentysync.Task{{ID: id, Title: "Task", Status: new("TODO"), CreatedAt: at, UpdatedAt: at}}))
	for _, batch := range batches {
		t.Run(batch.Actor, func(t *testing.T) {
			project, err := store.CreateProject(ctx, "activity-"+batch.Actor)
			require.NoError(t, err)
			batch.ProjectID = project.ID
			item := &batch.Items[0]
			apply := func() db.ImportBatchResult {
				t.Helper()
				result, _, err := store.ImportBatch(ctx, batch)
				require.NoError(t, err)
				return result
			}
			require.Equal(t, 1, apply().Created)
			mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", item.ExternalID)
			require.NoError(t, err)
			issueID := *mapping.IssueID
			_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issueID, Author: "editor", Body: "Local note"})
			require.NoError(t, err)
			_, err = store.AddLabel(ctx, issueID, "local", "editor")
			require.NoError(t, err)
			_, err = store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issueID, Actor: "editor", SetPriority: new(int64(3))})
			require.NoError(t, err)
			closed := at.Add(time.Minute)
			item.Title, item.Body = "Edited title", "Edited body"
			item.UpdatedAt, item.ClosedAt, item.Status = closed, &closed, "closed"
			require.Equal(t, 1, apply().Updated)
			issue, err := store.IssueByID(ctx, issueID)
			require.NoError(t, err)
			require.Equal(t, item.Title, issue.Title)
			require.Equal(t, item.Body, issue.Body)
			require.Equal(t, "closed", issue.Status)
			require.Equal(t, new(int64(3)), issue.Priority)
			labels, err := store.LabelsByIssue(ctx, issueID)
			require.NoError(t, err)
			require.Contains(t, importLabelNames(labels), "local")
			comments, err := store.CommentsByIssue(ctx, issueID)
			require.NoError(t, err)
			require.Len(t, comments, 1)
			require.Equal(t, "Local note", comments[0].Body)
			require.Equal(t, 1, apply().Unchanged)
			if batch.Source == "beads" {
				item.Priority = new(int64(1))
				require.Equal(t, 1, apply().Updated)
				issue, err = store.IssueByID(ctx, issueID)
				require.NoError(t, err)
				require.Equal(t, item.Priority, issue.Priority)
			}
		})
	}
	return nil
}
