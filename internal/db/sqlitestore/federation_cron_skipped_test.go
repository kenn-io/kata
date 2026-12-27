package sqlitestore

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
)

func cronPullStatusRun(t testing.TB, p db.Project, workflow db.RemoteEvent, uid, status string, revision int64, clock int64) db.RemoteEvent {
	t.Helper()
	at := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	ended := at.Add(time.Second)
	payload, err := json.Marshal(db.NewCronRunObservation(db.CronRun{
		UID: uid, WorkflowUID: new("01ARZ3NDEKTSV4RRFFQ69G5FAA"), WorkflowDefinitionEventUID: &workflow.EventUID,
		Actor: "tester", Status: status, Summary: cron.Summary{Version: 1}, Revision: revision,
		CreatedAt: at, UpdatedAt: ended, EndedAt: &ended,
	}, p.UID))
	require.NoError(t, err)
	return incrementalRemoteEvent(t, p, "", "cron.run.observed", string(payload), clock)
}

// A run observed as skipped stays skipped, and a run observed as anything else
// never becomes skipped: a later federated observation that changes the
// status is refused at admission and the stored run is left as it was.
func TestCronPullRefusesSkippedStatusChange(t *testing.T) {
	const runUID = "01ARZ3NDEKTSV4RRFFQ69G5FBB"
	for _, tc := range []struct {
		name, first, later string
	}{
		{"skipped then succeeded", "skipped", "succeeded"},
		{"succeeded then skipped", "succeeded", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, p, _ := incrementalTestStore(t)
			ctx := t.Context()
			workflow := cronPullWorkflow(t, p, "workflow", 9_000_001_000_000)
			original := cronPullStatusRun(t, p, workflow, runUID, tc.first, 1, 9_000_001_000_001)
			_, err := d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{workflow, original})
			require.NoError(t, err)
			require.NoError(t, d.MaterializeFederatedProject(ctx, p.ID))
			before, err := (crondb.CronSQL{Query: d}).Run(ctx, p.ID, runUID)
			require.NoError(t, err)
			require.Equal(t, tc.first, before.Status)

			changed := cronPullStatusRun(t, p, workflow, runUID, tc.later, 2, 9_000_001_000_002)
			_, err = d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{changed})
			require.ErrorIs(t, err, db.ErrFederationIngestValidation)
			require.ErrorContains(t, err, "skipped run status changed")
			after, err := (crondb.CronSQL{Query: d}).Run(ctx, p.ID, runUID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Admission refuses a status change against stored history, so materializing
// a projection that would flip a stored skipped run is the only way to reach
// the final check in the writer; it must refuse as well and leave the row.
func TestCronMaterializeRefusesSkippedStatusChange(t *testing.T) {
	const runUID = "01ARZ3NDEKTSV4RRFFQ69G5FBB"
	for _, tc := range []struct{ name, first, later string }{
		{"skipped then succeeded", "skipped", "succeeded"},
		{"succeeded then skipped", "succeeded", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, p, _ := incrementalTestStore(t)
			ctx := t.Context()
			workflow := cronPullWorkflow(t, p, "workflow", 9_000_001_000_000)
			original := cronPullStatusRun(t, p, workflow, runUID, tc.first, 1, 9_000_001_000_001)
			_, err := d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{workflow, original})
			require.NoError(t, err)
			require.NoError(t, d.MaterializeFederatedProject(ctx, p.ID))
			before, err := (crondb.CronSQL{Query: d}).Run(ctx, p.ID, runUID)
			require.NoError(t, err)

			changed := cronPullStatusRun(t, p, workflow, runUID, tc.later, 2, 9_000_001_000_002)
			fold := db.FoldEvents([]db.FoldEvent{{UID: changed.EventUID, ProjectUID: p.UID, OriginInstanceUID: changed.OriginInstanceUID, Type: changed.Type, HLCPhysicalMS: changed.HLCPhysicalMS, HLCCounter: changed.HLCCounter, Payload: changed.Payload}})
			tx, err := d.BeginTx(ctx, nil)
			require.NoError(t, err)
			err = crondb.MaterializeCronDefinitions(ctx, tx, p.ID, p.UID, fold, crondb.NewCronReplayValidator(tx, false))
			require.ErrorIs(t, err, db.ErrFederationIngestValidation)
			require.ErrorContains(t, err, "skipped run status changed")
			require.NoError(t, tx.Rollback())
			after, err := (crondb.CronSQL{Query: d}).Run(ctx, p.ID, runUID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Two observations of one run that disagree about skipped arrive in a single
// page: replay refuses the page rather than picking one.
func TestCronPullRefusesSkippedStatusChangeWithinPage(t *testing.T) {
	const runUID = "01ARZ3NDEKTSV4RRFFQ69G5FBB"
	for _, order := range [][2]string{{"skipped", "succeeded"}, {"succeeded", "skipped"}} {
		t.Run(order[0]+" then "+order[1], func(t *testing.T) {
			d, p, _ := incrementalTestStore(t)
			ctx := t.Context()
			workflow := cronPullWorkflow(t, p, "workflow", 9_000_001_000_000)
			first := cronPullStatusRun(t, p, workflow, runUID, order[0], 1, 9_000_001_000_001)
			second := cronPullStatusRun(t, p, workflow, runUID, order[1], 2, 9_000_001_000_002)
			_, err := d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{workflow, first, second})
			require.ErrorIs(t, err, db.ErrFederationIngestValidation)
			require.ErrorContains(t, err, "skipped run status changed")
			var stored int
			require.NoError(t, d.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE uid IN (?, ?, ?)`,
				workflow.EventUID, first.EventUID, second.EventUID).Scan(&stored))
			require.Zero(t, stored, "a refused page stores none of its events")
		})
	}
}

// History stored before the rule can already disagree about skipped. A new
// observation that matches only the latest stored status is still refused.
func TestCronPullRefusesSkippedStatusChangeInStoredHistory(t *testing.T) {
	const runUID = "01ARZ3NDEKTSV4RRFFQ69G5FBB"
	d, p, _ := incrementalTestStore(t)
	ctx := t.Context()
	workflow := cronPullWorkflow(t, p, "workflow", 9_000_001_000_000)
	first := cronPullStatusRun(t, p, workflow, runUID, "skipped", 1, 9_000_001_000_001)
	second := cronPullStatusRun(t, p, workflow, runUID, "skipped", 2, 9_000_001_000_002)
	_, err := d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{workflow, first, second})
	require.NoError(t, err)
	res, err := d.ExecContext(ctx, `UPDATE events SET payload=replace(payload,'"status":"skipped"','"status":"succeeded"') WHERE uid=?`, second.EventUID)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the stored history must now disagree")

	third := cronPullStatusRun(t, p, workflow, runUID, "succeeded", 3, 9_000_001_000_003)
	_, err = d.InsertRemoteEvents(ctx, p.ID, []db.RemoteEvent{third})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "skipped run status changed")
}
