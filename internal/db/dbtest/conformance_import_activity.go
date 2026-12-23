package dbtest

import (
	"net/url"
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
	t.Run("legacy baseline", func(t *testing.T) { checkLegacyImportBaseline(t, store) })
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
	build := func(updated time.Time, title, body, identifier string, closed bool, realClose *time.Time) []db.ImportBatchParams {
		status, gitlabState, group, twentyStatus := "open", "opened", "started", "TODO"
		var done *string
		var completed *time.Time
		if closed {
			status, gitlabState, group, twentyStatus = "closed", "closed", "completed", "DONE"
			done, completed = new("done"), &updated
		}
		batches := []db.ImportBatchParams{
			gitlabsync.BuildImportBatch("gitlab:example", gitlabsync.Config{TitlePrefix: new(false)}, []gitlabsync.Issue{{ID: 123, IID: 2, Title: title, State: gitlabState, Description: &body, ClosedAt: realClose, CreatedAt: &at, UpdatedAt: &updated}}, nil, gitlabsync.ParentData{}, at),
			{Source: "beads", Actor: "importer", SourceOwnsContent: true, Items: []db.ImportItem{{ExternalID: id, Title: title, Author: "alice", Status: status, ClosedAt: completed, Body: body, CreatedAt: at, UpdatedAt: updated}}},
		}
		add := func(batch db.ImportBatchParams, err error) {
			require.NoError(t, err)
			batches = append(batches, batch)
		}
		add(linearsync.BuildImportBatch(linear.SourceKey(), linear, linearsync.Scope{WorkspaceID: workspace, TeamID: projectID, Name: "Example team"}, []linearsync.State{{ID: state, Type: group}}, []linearsync.Issue{{ID: id, TeamID: projectID, StateID: state, Identifier: "EX-1", Title: title, URL: "https://linear.app/example/issue/EX-1/" + url.PathEscape(title), Description: body, CreatedAt: at, UpdatedAt: updated}}))
		add(notionsync.BuildImportBatch("notion:"+workspace, notion, []notionsync.PageContent{{Page: notionsync.Page{ID: id, DataSourceID: workspace, StatusID: done, URL: "https://www.notion.so/example-page", CreatedAt: at, UpdatedAt: updated}, Markdown: body, Title: title}}))
		add(planesync.BuildImportBatch(plane.SourceKey(), plane, planesync.Project{ID: projectID, Identifier: identifier, Name: "Example project"}, []planesync.State{{ID: state, Group: group}}, []planesync.WorkItem{{ID: id, ProjectID: projectID, StateID: state, SequenceID: 1, Name: title, DescriptionHTML: body, CreatedAt: at, UpdatedAt: updated}}))
		add(todoistsync.BuildImportBatch(todoistsync.Config{APIOrigin: "https://api.todoist.com", AccountID: "1234567", ProjectID: "project123", HistorySince: "2026-09-01T00:00:00Z"}, []todoistsync.Task{{ID: "task123", ProjectID: "project123", Content: title, AddedAt: at, UpdatedAt: updated, Priority: 4, Description: body, Checked: closed, CompletedAt: completed}}))
		add(twentysync.BuildImportBatch(twenty.SourceKey(), twenty, twentysync.Schema{StatusOptions: []string{"TODO", "IN_PROGRESS", "DONE"}}, []twentysync.Task{{ID: id, Title: title, Status: &twentyStatus, Markdown: body, CreatedAt: at, UpdatedAt: updated}}))
		return batches
	}
	edited := build(at.Add(time.Minute), "Edited", "Description", "EX", true, nil)
	for i, batch := range build(at, "Task", "", "EX", false, nil) {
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
			batch = edited[i]
			batch.ProjectID = project.ID
			item = &batch.Items[0]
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
			if batch.Actor == "linear-sync" || batch.Actor == "plane-sync" || batch.Actor == "gitlab-sync" {
				local := "[GitLab #2] Edited"
				edit := db.EditIssueParams{IssueID: issueID, Actor: "editor", Body: new("Local body")}
				if batch.Actor == "gitlab-sync" {
					edit.Title = &local
				}
				_, _, _, err = store.EditIssue(ctx, edit)
				require.NoError(t, err)
				_, _, _, err = store.ReopenIssue(ctx, issueID, "editor")
				require.NoError(t, err)
				later := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
				title := "Edited"
				if batch.Actor == "linear-sync" {
					title = "Renamed"
				}
				batch = build(later, title, "Description", "NEW", true, nil)[i]
				batch.ProjectID = project.ID
				apply()
				issue, err = store.IssueByID(ctx, issueID)
				require.NoError(t, err)
				require.Equal(t, "open", issue.Status)
				require.Equal(t, "Local body", issue.Body)
				if batch.Actor == "gitlab-sync" {
					require.Equal(t, local, issue.Title)
					_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issueID, Actor: "editor", Title: new("Local")})
					require.NoError(t, err)
					closeAt := later.Add(time.Minute)
					batch = build(closeAt, local, "Description", "NEW", true, &closeAt)[i]
					batch.ProjectID = project.ID
					apply()
					issue, err = store.IssueByID(ctx, issueID)
					require.NoError(t, err)
					require.Equal(t, "closed", issue.Status)
					require.Equal(t, local, issue.Title)
				} else {
					require.Equal(t, batch.Items[0].Title, issue.Title)
				}
			}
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

func checkLegacyImportBaseline(t *testing.T, store db.Storage) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "legacy-baseline")
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: "legacy", Actor: "importer", Items: []db.ImportItem{{ExternalID: "1", Title: "Original", Status: "open", Author: "alice", CreatedAt: at, UpdatedAt: at}}}
	apply := func() {
		t.Helper()
		_, _, err := store.ImportBatch(ctx, batch)
		require.NoError(t, err)
	}
	apply()
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", "1")
	require.NoError(t, err)
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *mapping.IssueID, Actor: "editor", Title: new("Local")})
	require.NoError(t, err)
	batch.SourceOwnsContent = true
	apply()
	batch.Items[0].UpdatedAt = at.Add(time.Minute)
	batch.Items[0].Body = "New details"
	apply()
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "Local", issue.Title)
	require.Equal(t, "New details", issue.Body)
}
