package sweep_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/testenv"
)

// A follow-up date reminds whoever holds the issue. It must not replace the
// request that still waits for an answer from somebody else.
func TestDueNotificationSweeperRemindsHolderAndKeepsTheOpenRequest(t *testing.T) {
	for _, tc := range []struct {
		name, holder string
		owner        *string
	}{{"unowned", "coordinator", nil}, {"owned", "waiting-owner", new("waiting-owner")}} {
		t.Run(tc.name, func(t *testing.T) {
			env := testenv.New(t)
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			const request = `{"from":"sender","message":"Please respond"}`
			asked := notification.MetadataKey("alex-outside")
			issue, _, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
				ProjectID: project.ID, Title: "Await external response", Author: "coordinator", Owner: tc.owner,
				Metadata: map[string]json.RawMessage{"scheduled_on": json.RawMessage(`"2099-11-10T09:30"`), asked: json.RawMessage(request)},
			})
			require.NoError(t, err)
			sweeper := sweep.NewDueNotificationSweeper(env.DB, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), nil), "UTC")
			slots := func(minute int) map[string]json.RawMessage {
				require.NoError(t, sweeper.RunOnce(t.Context(), time.Date(2099, 11, 10, 9, minute, 0, 0, time.UTC)))
				got, err := env.DB.IssueByID(t.Context(), issue.ID)
				require.NoError(t, err)
				var values map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(got.Metadata), &values))
				return values
			}

			assert.NotContains(t, slots(29), notification.MetadataKey(tc.holder))
			due := slots(30)
			assert.JSONEq(t, `{"from":"system","message":"Scheduled date reached: 2099-11-10T09:30"}`, string(due[notification.MetadataKey(tc.holder)]))
			assert.JSONEq(t, request, string(due[asked]))
		})
	}
}
