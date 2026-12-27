package feddb

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A bound-actor ingest batch is mostly ordinary issue traffic. The cron
// access callback takes the authorization lock, so only the event types that
// need a grant decision may reach it.
func TestFederationBoundActorCronAccessRunsOnlyForCronEvents(t *testing.T) {
	errStop := errors.New("stop after cron access")
	cases := []struct {
		name    string
		kind    string
		payload string
		cron    bool
	}{
		{name: "issue created", kind: "issue.created", payload: `{"author":"alice","title":"t"}`},
		{name: "issue commented", kind: "issue.commented", payload: `{"author":"alice","body":"b"}`},
		{name: "run observed", kind: "cron.run.observed", cron: true},
		{name: "run snapshot", kind: "cron.run.snapshot", cron: true},
		{name: "job updated", kind: "cron.job.updated", cron: true},
		{name: "job snapshot", kind: "cron.job.snapshot", cron: true},
		{name: "workflow created", kind: "cron.workflow.created", cron: true},
		{name: "workflow deleted", kind: "cron.workflow.deleted", cron: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := ValidateFederationBoundActorPayload(t.Context(), db.RemoteEvent{
				EventUID: "00000000000000000000000001",
				Type:     tc.kind,
				Payload:  []byte(tc.payload),
			}, FederationBoundActorCheck{
				BoundActor: "alice",
				CronAccess: func(context.Context, db.RemoteEvent) error {
					calls++
					return errStop
				},
			})
			if tc.cron {
				require.ErrorIs(t, err, errStop)
				require.Equal(t, 1, calls)
				return
			}
			require.NoError(t, err)
			require.Zero(t, calls, "a non-cron event must not reach the access callback")
		})
	}
}
