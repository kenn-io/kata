package claimapi_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestClaimCloseReleaseBroadcastsAndEnqueuesGeneratedClaimAudit(t *testing.T) {
	ctx := t.Context()
	hooksSink := &daemontest.RecordingSink{}
	bcast := httpd.NewEventBroadcaster()
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:          d.Db,
		StartedAt:   d.Now,
		Broadcaster: bcast,
		Hooks:       hooksSink,
	})
	project, issue := daemontest.CreateClaimHubIssueInDB(t, d.Db)
	_, err := d.Db.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: d.Db.InstanceUID(),
			Holder:            "agent",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	resp, raw := daemontest.DoReq(t, ts, http.MethodPost, daemontest.IssuePathRef(project.ID, issue.ShortID, "actions/close"),
		map[string]any{"actor": "agent", "source": "tui"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	first := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "issue.closed broadcast")
	second := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim.released broadcast")
	require.NotNil(t, first.Event)
	require.NotNil(t, second.Event)
	assert.Equal(t, "issue.closed", first.Event.Type)
	assert.Equal(t, "claim.released", second.Event.Type)
	assert.Greater(t, second.Event.ID, first.Event.ID)

	captured := hooksSink.Snapshot()
	require.Len(t, captured, 2)
	assert.Equal(t, "issue.closed", captured[0].Type)
	assert.Equal(t, "claim.released", captured[1].Type)
	assert.Greater(t, captured[1].ID, captured[0].ID)
}

func TestIngestClaimViolationBroadcastsAndEnqueuesGeneratedClaimAudit(t *testing.T) {
	ctx := t.Context()
	hooksSink := &daemontest.RecordingSink{}
	bcast := httpd.NewEventBroadcaster()
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:          d.Db,
		StartedAt:   d.Now,
		Broadcaster: bcast,
		Hooks:       hooksSink,
	})
	project, issue := daemontest.CreateClaimHubIssueInDB(t, d.Db)
	enrollment := createClaimAuditDeliveryEnrollment(t, d.Db, project.ID)
	_, err := d.Db.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: daemontest.FederationTestSpokeUID,
			Holder:            "claim-holder",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	ev := daemontest.ClaimAuditDeliveryRemoteEvent(t, project, daemontest.FederationTestSpokeUID, issue.UID,
		"01HZNQ7VFPK1XGD8R5MABCD4ED", "issue.updated", "tester", 101)
	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	resp, raw := daemontest.DoReq(t, ts, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, 1, ev)), daemontest.Bearer(enrollment.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	first := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "ingested issue.updated broadcast")
	second := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim.violated broadcast")
	require.NotNil(t, first.Event)
	require.NotNil(t, second.Event)
	assert.Equal(t, ev.EventUID, first.Event.UID)
	assert.Equal(t, "issue.updated", first.Event.Type)
	assert.Equal(t, "claim.violated", second.Event.Type)
	assert.Greater(t, second.Event.ID, first.Event.ID)

	captured := hooksSink.Snapshot()
	require.Len(t, captured, 2)
	assert.Equal(t, "issue.updated", captured[0].Type)
	assert.Equal(t, "claim.violated", captured[1].Type)
	assert.Greater(t, captured[1].ID, captured[0].ID)
}

func TestIngestClaimCloseReleaseBroadcastsAndEnqueuesGeneratedClaimAudit(t *testing.T) {
	ctx := t.Context()
	hooksSink := &daemontest.RecordingSink{}
	bcast := httpd.NewEventBroadcaster()
	d := daemontest.OpenTestDB(t)
	ts := daemontest.StartTestServer(t, httpd.Config{
		DB:          d.Db,
		StartedAt:   d.Now,
		Broadcaster: bcast,
		Hooks:       hooksSink,
	})
	project, issue := daemontest.CreateClaimHubIssueInDB(t, d.Db)
	enrollment := createClaimAuditDeliveryEnrollment(t, d.Db, project.ID)
	_, err := d.Db.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: project.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: daemontest.FederationTestSpokeUID,
			Holder:            "tester",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	ev := daemontest.ClaimAuditDeliveryRemoteEvent(t, project, daemontest.FederationTestSpokeUID, issue.UID,
		"01HZNQ7VFPK1XGD8R5MABCD4EE", "issue.closed", "tester", time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC).UnixMilli())
	sub := bcast.Subscribe(httpd.SubFilter{ProjectID: project.ID})
	defer sub.Unsub()
	resp, raw := daemontest.DoReq(t, ts, http.MethodPost, daemontest.ProjectPath(project.ID)+"/federation/events:ingest",
		daemontest.FederationIngestBody(daemontest.FederationIngestEnvelope(t, 1, ev)), daemontest.Bearer(enrollment.Token))
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	first := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "ingested issue.closed broadcast")
	second := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "claim.released broadcast")
	require.NotNil(t, first.Event)
	require.NotNil(t, second.Event)
	assert.Equal(t, ev.EventUID, first.Event.UID)
	assert.Equal(t, "issue.closed", first.Event.Type)
	assert.Equal(t, "claim.released", second.Event.Type)
	assert.Greater(t, second.Event.ID, first.Event.ID)

	captured := hooksSink.Snapshot()
	require.Len(t, captured, 2)
	assert.Equal(t, "issue.closed", captured[0].Type)
	assert.Equal(t, "claim.released", captured[1].Type)
	assert.Greater(t, captured[1].ID, captured[0].ID)
}

func createClaimAuditDeliveryEnrollment(t *testing.T, store *sqlitestore.Store, projectID int64) db.CreatedFederationEnrollment {
	t.Helper()
	created, err := store.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token:            "claim-audit-delivery-token",
		SpokeInstanceUID: daemontest.FederationTestSpokeUID,
		ProjectID:        &projectID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	return created
}
