package tuiclient

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/pkg/client/generated"
)

const (
	nextJobUID    = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	nextParentUID = "01ARZ3NDEKTSV4RRFFQ69G5FB9"
)

func TestCronClientReportsClosedParent(t *testing.T) {
	for _, deletedParent := range []bool{false, true} {
		t.Run(map[bool]string{false: "closed", true: "deleted"}[deletedParent], func(t *testing.T) {
			env := testenv.New(t)
			c := NewClient(env.URL, env.HTTP)
			ctx := t.Context()
			project, err := c.EnsureProject(ctx, "cron-progress-example", "worker")
			require.NoError(t, err)
			parent, err := c.CreateIssue(ctx, project.ID, CreateIssueBody{Title: "Recurring parent", Actor: "worker"})
			require.NoError(t, err)
			client, err := c.GeneratedClient()
			require.NoError(t, err)
			created, err := client.CreateCronJobWithResponse(ctx, &generated.CreateCronJobRequestOptions{
				PathParams: &generated.CreateCronJobPath{ProjectID: project.ID},
				Body: &generated.CreateCronJobBody{
					Actor: new("worker"), Name: "Review service",
					Definition: generated.CronJobDefinition{
						Version: 1, Kind: "job", Enabled: true,
						Trigger: generated.Trigger{Kind: "interval", IntervalSeconds: new(int64(3600))},
						Action:  generated.Action{Kind: "notify", Recipient: new("current-owner-or-author")},
						Issue:   &generated.IssuePolicy{Kind: "per-run", ParentUID: &parent.Issue.UID, Title: new("Review")},
						Overlap: "allow", Catchup: "all",
					},
				},
			})
			require.NoError(t, err)
			require.Equal(t, 201, created.HTTPResponse.StatusCode, string(created.Body))
			list, err := c.ListCronJobs(ctx, project.ID, false)
			require.NoError(t, err)
			jobs := list.Jobs
			require.Len(t, jobs, 1)

			state, err := c.ReadCronParent(ctx, project.ID, parent.Issue.UID)
			require.NoError(t, err)
			require.True(t, state.Open)
			require.Contains(t, state.Progress, jobs[0].UID)
			got := state.Progress[jobs[0].UID]
			require.Equal(t, 1, got.Version)
			require.False(t, got.Anchor.IsZero())
			require.NoError(t, got.Validate())

			if deletedParent {
				deleted, err := client.DeleteIssueWithResponse(ctx, &generated.DeleteIssueRequestOptions{
					PathParams: &generated.DeleteIssuePath{ProjectID: project.ID, Ref: parent.Issue.UID},
					Body:       &generated.DeleteIssueBody{Actor: "worker"},
					Header:     &generated.DeleteIssueHeaders{XKataConfirm: new("DELETE " + project.Name + "#" + parent.Issue.ShortID)},
				})
				require.NoError(t, err)
				require.Equal(t, 200, deleted.HTTPResponse.StatusCode, string(deleted.Body))
			} else {
				_, err = c.Close(ctx, project.ID, parent.Issue.UID, "worker")
				require.NoError(t, err)
			}

			state, err = c.ReadCronParent(ctx, project.ID, parent.Issue.UID)
			require.NoError(t, err)
			require.False(t, state.Open)
		})
	}
}

func TestCronProgressSkipsOneCorruptEntry(t *testing.T) {
	got := cronProgressFromMetadata(map[string]jsontext.Value{
		"cron.progress." + nextJobUID: jsontext.Value(`{"version":1,"anchor":"2026-06-01T00:00:00Z","through":"2026-06-01T00:00:00Z"}`),
		"cron.progress.BROKEN":        jsontext.Value(`{"version":"one"}`),
		"cron.progress.UNKNOWN":       jsontext.Value(`{"version":1,"anchor":"2026-06-01T00:00:00Z","through":"2026-06-01T00:00:00Z","future":true}`),
		"cron.progress.NEWER":         jsontext.Value(`{"version":2,"anchor":"2026-06-01T00:00:00Z","through":"2026-06-01T00:00:00Z"}`),
		"cron.occurrence":             jsontext.Value(`"ignored"`),
	})
	require.Len(t, got, 1, "a corrupt checkpoint hides only its own job")
	require.Contains(t, got, nextJobUID)
	require.Equal(t, 1, got[nextJobUID].Version)
}
