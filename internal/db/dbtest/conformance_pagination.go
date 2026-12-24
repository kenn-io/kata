package dbtest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/pagination"
)

// Creation keysets must survive ordinary edits, including timestamp ties.
func checkListPagination(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := make([]db.ImportItem, 6)
	for i := range items {
		items[i] = db.ImportItem{ExternalID: fmt.Sprint(i), Title: fmt.Sprintf("matching issue %d", i), Author: "example-agent", Status: "open", CreatedAt: base, UpdatedAt: base, Labels: []string{"tracked"}}
		if i > 0 {
			items[i].Priority = new(int64(i - 1))
		}
	}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ID, Source: "fixture", Actor: "example-agent", Items: items})
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "foreign", Author: "example-agent"})
	require.NoError(t, err)
	original, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: p.ID, OldestFirst: true})
	require.NoError(t, err)
	require.Len(t, original, 6)
	for _, global := range []bool{false, true} {
		for _, oldest := range []bool{false, true} {
			wantIDs := []int64{original[0].ID, original[1].ID, original[2].ID, original[3].ID, original[4].ID, original[5].ID}
			if !oldest {
				wantIDs = []int64{original[5].ID, original[4].ID, original[3].ID, original[2].ID, original[1].ID, original[0].ID}
			}
			var after *pagination.Position
			seen := map[int64]bool{}
			for pageIndex := range 7 {
				var page []db.Issue
				if global {
					page, err = store.ListAllIssues(ctx, db.ListAllIssuesParams{AllowedProjectIDs: []int64{p.ID}, OldestFirst: oldest, CreatedFirst: true, After: after, Limit: 1})
				} else {
					page, err = store.ListIssues(ctx, db.ListIssuesParams{ProjectID: p.ID, OldestFirst: oldest, CreatedFirst: true, After: after, Limit: 1})
				}
				require.NoError(t, err)
				if len(page) == 0 {
					break
				}
				require.Len(t, page, 1)
				require.Less(t, pageIndex, len(wantIDs))
				require.Equal(t, wantIDs[pageIndex], page[0].ID)
				require.False(t, seen[page[0].ID])
				seen[page[0].ID] = true
				after = &pagination.Position{CreatedAt: page[0].CreatedAt, ID: page[0].ID}
				if pageIndex < 5 {
					// Editing the last unseen row must not move it ahead of the next page.
					_, _, changed, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: wantIDs[5], Body: new(fmt.Sprintf("updated body %d", pageIndex)), Actor: "example-agent"})
					require.NoError(t, err)
					require.True(t, changed)
				}
			}
			require.Len(t, seen, 6)
		}
	}
	var partitions int64
	for priority := -1; priority < 5; priority++ {
		p1 := db.ListIssuesParams{ProjectID: p.ID, PriorityUnset: priority < 0}
		p2 := db.ListAllIssuesParams{AllowedProjectIDs: []int64{p.ID}, PriorityUnset: priority < 0}
		if priority >= 0 {
			p1.Priority = new(int64(priority))
			p2.Priority = new(int64(priority))
		}
		a, err := store.CountIssues(ctx, p1)
		require.NoError(t, err)
		require.Equal(t, int64(1), a)
		b, err := store.CountAllIssues(ctx, p2)
		require.NoError(t, err)
		require.Equal(t, a, b)
		rows, err := store.ListIssues(ctx, p1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		partitions += a
	}
	count, err := store.CountIssues(ctx, db.ListIssuesParams{ProjectID: p.ID, Limit: 1, After: &pagination.Position{CreatedAt: base.Add(time.Hour), ID: 999}})
	require.NoError(t, err)
	require.Equal(t, partitions, count)
	count, err = store.CountIssues(ctx, db.ListIssuesParams{ProjectID: p.ID, MaxPriority: new(int64(4))})
	require.NoError(t, err)
	require.Equal(t, int64(5), count)
	count, err = store.CountAllIssues(ctx, db.ListAllIssuesParams{AllowedProjectIDs: []int64{}, Labels: []string{"tracked"}})
	require.NoError(t, err)
	require.Zero(t, count)
	count, err = store.CountIssues(ctx, db.ListIssuesParams{ProjectID: p.ID, AllowedIssueIDs: []int64{original[0].ID}, Labels: []string{"tracked"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	return nil
}

func checkSearchPagination(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	items := make([]db.ImportItem, 205)
	for i := range items {
		items[i] = db.ImportItem{ExternalID: fmt.Sprint(i), Title: "pagination needle", Author: "example-agent", Status: "open", CreatedAt: base, UpdatedAt: base}
	}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: p.ID, Source: "fixture", Actor: "example-agent", Items: items})
	require.NoError(t, err)
	for _, anyMatch := range []bool{false, true} {
		params := db.SearchFTSParams{ProjectID: p.ID, Query: "needle", StableOrder: true, Limit: 201}
		search := store.SearchFTS
		if anyMatch {
			search = store.SearchFTSAny
		}
		first, err := search(ctx, params)
		require.NoError(t, err)
		require.Len(t, first, 201)
		params.After = &pagination.Position{CreatedAt: first[200].Issue.CreatedAt, ID: first[200].Issue.ID}
		second, err := search(ctx, params)
		require.NoError(t, err)
		require.Len(t, second, 4)
		seen := map[int64]bool{}
		for _, hit := range append(first, second...) {
			require.False(t, seen[hit.Issue.ID])
			seen[hit.Issue.ID] = true
		}
		require.Len(t, seen, 205)
	}

	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	archived, err := store.CreateProject(ctx, "archived-project")
	require.NoError(t, err)
	for i, id := range []int64{archived.ID, p.ID, other.ID, p.ID} {
		at := base.Add(time.Duration(i) * time.Minute)
		_, _, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: id, Source: "history", Actor: "tester", Items: []db.ImportItem{
			{ExternalID: fmt.Sprint(i), Title: fmt.Sprintf("history %d", i), Author: "tester", Status: "open", CreatedAt: at, UpdatedAt: at},
		}})
		require.NoError(t, err)
	}
	for _, id := range []int64{archived.ID, p.ID, other.ID} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: id, Title: "修复登录页面崩溃", Author: "tester"})
		require.NoError(t, err)
		_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "tester", "bluebird 修复网络故障", nil)
		require.NoError(t, err)
	}
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archived.ID, Actor: "tester", Force: true})
	require.NoError(t, err)
	for _, query := range []string{"bluebird", "登录页面", "网络故障"} {
		hits, err := store.SearchFTS(ctx, db.SearchFTSParams{Query: query, StableOrder: true, Limit: 10, IncludeDeleted: true})
		require.NoError(t, err)
		require.Len(t, hits, 2, query)
		require.ElementsMatch(t, []int64{p.ID, other.ID}, []int64{hits[0].Issue.ProjectID, hits[1].Issue.ProjectID})
	}
	params := db.SearchFTSParams{Query: "history", StableOrder: true, Limit: 2, IncludeDeleted: true}
	params.AllowedProjectIDs = []int64{archived.ID}
	archivedHits, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Empty(t, archivedHits)
	params.AllowedProjectIDs = nil
	first, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, "history 1", first[0].Issue.Title)
	require.Equal(t, "history 2", first[1].Issue.Title)
	params.After = &pagination.Position{CreatedAt: first[1].Issue.CreatedAt, ID: first[1].Issue.ID}
	second, err := store.SearchFTS(ctx, params)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, "history 3", second[0].Issue.Title)
	return nil
}

// The page key must use the timestamp actually stored by each backend, even
// when two distinct creation instants fall inside one millisecond.
func checkCreationPaginationPrecision(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	base := time.Date(2026, 1, 1, 23, 59, 59, 999000000, time.UTC)
	items := make([]db.ImportItem, 3)
	for i := range items {
		stamp := base.Add(time.Duration(3-i) * time.Microsecond)
		if i == 0 {
			stamp = base.Add(time.Second)
		}
		items[i] = db.ImportItem{ExternalID: fmt.Sprint(i), Title: "precision needle", Author: "example-agent", Status: "open", CreatedAt: stamp, UpdatedAt: stamp}
	}
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: "fixture", Actor: "example-agent", Items: items})
	require.NoError(t, err)
	want, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, err)
	slices.SortFunc(want, func(a, b db.Issue) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	for _, global := range []bool{false, true} {
		var after *pagination.Position
		for _, expected := range want {
			params := db.ListIssuesParams{ProjectID: project.ID, OldestFirst: true, Limit: 1, After: after}
			got, err := store.ListIssues(ctx, params)
			if global {
				got, err = store.ListAllIssues(ctx, db.ListAllIssuesParams{ProjectID: project.ID, OldestFirst: true, Limit: 1, After: after})
			}
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, expected.ID, got[0].ID)
			after = &pagination.Position{CreatedAt: got[0].CreatedAt, ID: got[0].ID}
		}
	}
	var after *pagination.Position
	for _, expected := range want {
		got, err := store.SearchFTS(ctx, db.SearchFTSParams{ProjectID: project.ID, Query: "needle", StableOrder: true, Limit: 1, After: after})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, expected.ID, got[0].Issue.ID)
		after = &pagination.Position{CreatedAt: got[0].Issue.CreatedAt, ID: got[0].Issue.ID}
	}
	return nil
}

func checkListExactTitle(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	create := func(projectID int64, title string) db.Issue {
		issue, err := createFixtureIssue(ctx, store, projectID, title, "tester", nil)
		require.NoError(t, err)
		return issue
	}
	first := create(project.ID, "Inventory crash!")
	second := create(project.ID, "Inventory crash!")
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: second.ID, Body: new("apples"), Actor: "tester"})
	require.NoError(t, err)
	create(other.ID, "Inventory crash!")
	for _, title := range []string{"inventory crash!", "Inventory crash?", "Inventory  crash!", "Inventory crash! suffix"} {
		create(project.ID, title)
	}
	deleted := create(project.ID, "Inventory crash!")
	_, _, _, err = store.SoftDeleteIssue(ctx, deleted.ID, "tester", "")
	require.NoError(t, err)
	params := db.ListIssuesParams{ProjectID: project.ID, ExactTitle: "Inventory crash!", CreatedFirst: true, Limit: 20}
	rows, err := store.ListIssues(ctx, params)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, second.UID, rows[0].UID)
	require.Equal(t, first.UID, rows[1].UID)
	params.ShortestBodyFirst = true
	rows, err = store.ListIssues(ctx, params)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, first.UID, rows[0].UID)
	return nil
}
