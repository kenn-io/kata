package endtoend

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cli/realdaemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/testenv"
)

type recurrenceRow struct {
	recurrenceclient.View
	TemplateTitle    string   `json:"template_title"`
	TemplateBody     string   `json:"template_body"`
	TemplateOwner    *string  `json:"template_owner"`
	TemplatePriority *int64   `json:"template_priority"`
	TemplateLabels   []string `json:"template_labels"`
}

func listRecurrencesViaHTTP(t *testing.T, env *testenv.Env, pid int64) []recurrenceRow {
	t.Helper()
	body := clitest.GetJSON[struct {
		Recurrences []recurrenceRow `json:"recurrences"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/recurrences")
	return body.Recurrences
}

func TestScheduleRepeatStartsRecurrenceFromTheIssue(t *testing.T) {
	clitest.IsolateCallerZone(t)
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "Water the plants", "body": "front room first",
		"owner": "alice", "priority": 2, "labels": []string{"home"},
	})
	ref := created.Issue.ShortID

	out := realdaemon.RunCLI(t, env, dir, "schedule", ref, "2026-11-02", "--repeat", "FREQ=WEEKLY", "--timezone", "Europe/Paris")
	assert.Contains(t, out, "scheduled_on: 2026-11-02")
	assert.Contains(t, out, "timezone: Europe/Paris")

	recs := listRecurrencesViaHTTP(t, env, pid)
	require.Len(t, recs, 1)
	assert.Equal(t, "FREQ=WEEKLY", recs[0].RRule)
	assert.Equal(t, "2026-11-02", recs[0].DTStart)
	assert.Equal(t, "Europe/Paris", recs[0].Timezone)
	assert.Equal(t, "Water the plants", recs[0].TemplateTitle)
	assert.Equal(t, "front room first", recs[0].TemplateBody)
	require.NotNil(t, recs[0].TemplatePriority)
	assert.EqualValues(t, 2, *recs[0].TemplatePriority)
	assert.Equal(t, []string{"home"}, recs[0].TemplateLabels)
	assert.Nil(t, recs[0].TemplateOwner, "the owner must not carry to later occurrences")

	issue := fetchMetaIssueViaHTTP(t, env, pid, ref)
	require.JSONEq(t, `{"scheduled_on":"2026-11-02","timezone":"Europe/Paris"}`, string(issue.Issue.Metadata))
}

func TestScheduleRepeatResetsChecklistOnNextTask(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	items := []map[string]any{
		{"id": "01HZNQ7VFPK1XGD8R5MABCD4EX", "text": "Build", "done": true},
		{"id": "01HZNQ7VFPK1XGD8R5MABCD4EY", "text": "Publish", "done": false},
	}
	created := clitest.PostJSON[struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}](t, env.URL+"/api/v1/projects/"+clitest.Itoa(pid)+"/issues", map[string]any{
		"actor": "tester", "title": "Weekly release",
		"metadata": map[string]any{"checklist": items, "custom": "work"},
	})
	first := created.Issue.ShortID
	realdaemon.RunCLI(t, env, dir, "schedule", first, "2027-01-04", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	realdaemon.RunCLI(t, env, dir, "close", first, "--done", "-m", "Published the weekly release and recorded the outcome.", "--reviewed", "docs/release.md")

	recs, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.NotNil(t, recs[0].LastMaterializedUID)
	next, err := env.DB.IssueByUID(t.Context(), *recs[0].LastMaterializedUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.NotEqual(t, first, next.ShortID)
	metadata := func(ref string) map[string]any {
		t.Helper()
		var m map[string]any
		require.NoError(t, json.Unmarshal(fetchMetaIssueViaHTTP(t, env, pid, ref).Issue.Metadata, &m))
		return m
	}
	assert.Equal(t, []any{items[0], items[1]}, metadata(first)["checklist"])
	items[0]["done"] = false
	got := metadata(next.ShortID)
	assert.Equal(t, []any{items[0], items[1]}, got["checklist"])
	assert.NotContains(t, got, "custom")
}

func TestShowNamesTheRestoreWhenTheLatestTaskWasDeleted(t *testing.T) {
	env, dir, pid := realdaemon.SetupCLIWorkspace(t)
	// A bare ref would resolve in the current folder's project, not the series'.
	other := clitest.InitBoundWorkspace(t, env.URL, "https://github.com/wesm/other.git")
	first := realdaemon.CreateIssue(t, env, pid, "Weekly review")
	realdaemon.RunCLI(t, env, dir, "schedule", first, "2027-01-04", "--repeat", "FREQ=WEEKLY", "--timezone", "UTC")
	closeDone := func(ref string) {
		t.Helper()
		realdaemon.RunCLI(t, env, dir, "close", ref, "--done", "-m", "Finished this week's review and recorded the outcome.", "--reviewed", "docs/weekly-review.md")
	}
	latest := func() string {
		t.Helper()
		recs, err := env.DB.ListRecurrencesByProject(t.Context(), pid)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		issue, err := env.DB.IssueByUID(t.Context(), *recs[0].LastMaterializedUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		return issue.ShortID
	}
	nextDate := func() any {
		t.Helper()
		var body struct {
			Recurrence map[string]any `json:"recurrence"`
		}
		require.NoError(t, json.Unmarshal([]byte(realdaemon.RunCLI(t, env, other, "--json", "show", "kata#"+first)), &body))
		require.Contains(t, body.Recurrence, "next_occurrence_key")
		return body.Recurrence["next_occurrence_key"]
	}
	closeDone(first)
	second := latest()
	require.NotEqual(t, first, second)
	assert.Equal(t, "2027-01-18", nextDate())

	realdaemon.RunCLI(t, env, dir, "delete", second, "--force", "--confirm", "DELETE kata#"+second)
	for _, mode := range []string{"--format=human", "--agent"} {
		show := realdaemon.RunCLI(t, env, other, mode, "show", "kata#"+first)
		assert.Contains(t, show, "stopped: the latest task was deleted")
		assert.Regexp(t, "restore[^`]*kata#"+second+"'?`", show)
		assert.NotContains(t, show, "next 2027-01-18")
	}
	assert.Nil(t, nextDate())

	realdaemon.RunCLI(t, env, other, "restore", "kata#"+second)
	assert.Equal(t, "2027-01-18", nextDate())
	closeDone(second)
	third := latest()
	require.NotEqual(t, second, third, "the restored task continues the series")

	realdaemon.RunCLI(t, env, dir, "purge", third, "--force", "--confirm", "PURGE kata#"+third)
	assert.NotContains(t, realdaemon.RunCLI(t, env, dir, "show", first), "kata restore", "a purged task cannot be restored")
}
