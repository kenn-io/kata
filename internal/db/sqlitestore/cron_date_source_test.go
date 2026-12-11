package sqlitestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// Bundle planning shares this rule with job writes, so the write keeps its
// message, error class, and notify exemption.
func TestCronJobIssueTargetMustMatchDateSource(t *testing.T) {
	ctx := t.Context()
	store := openTestDB(t)
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	dateSource, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Date source", Author: "worker"})
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Other issue", Author: "worker"})
	require.NoError(t, err)
	definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "issue-scheduled", IssueUID: dateSource.UID}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "existing", UID: other.UID}, Overlap: "forbid", Catchup: "skip"}
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Review", Definition: definition, Actor: "worker"})
	require.ErrorIs(t, err, cron.ErrInvalid)
	require.EqualError(t, err, "invalid cron document: issue target differs from date source")

	definition.Action = cron.Action{Kind: "notify", Recipient: "worker", Message: "Review"}
	_, _, err = store.PutCronJob(ctx, db.PutCronJob{ProjectID: project.ID, Name: "Remind", Definition: definition, Actor: "worker"})
	require.NoError(t, err, "a notification may name a different issue")
}
