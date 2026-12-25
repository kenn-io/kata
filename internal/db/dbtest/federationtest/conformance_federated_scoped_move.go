package federationtest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/uid"
)

// Contract: mixed hub ingest move batches and pulled move / foreign-envelope
// pages applied through feddb.MaterializeFederatedEvents preserve local issue IDs,
// comments, short-ID collision extension, post-move edits, and displacement resets.
func checkFederatedScopedMoveApply(t *testing.T, hub db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	source, err := hub.CreateProject(ctx, "scoped-move-source")
	require.NoError(t, err)
	target, err := hub.CreateProject(ctx, "scoped-move-target")
	require.NoError(t, err)
	winner, err := hub.CreateProject(ctx, "scoped-move-winner")
	require.NoError(t, err)
	for _, project := range []db.Project{source, target, winner} {
		_, err = hub.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
	}

	moved, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "moved issue", Author: "worker"})
	require.NoError(t, err)
	_, _, err = hub.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.ID, Author: "worker", Body: "carried over"})
	require.NoError(t, err)
	batchSibling, _, err := hub.CreateIssue(ctx, db.CreateIssueParams{ProjectID: target.ID, Title: "sibling before", Author: "worker"})
	require.NoError(t, err)

	// Force a 4-character short-ID collision in target so the move must extend
	// the moved issue's short ID on arrival.
	movedSuffix, err := shortid.Derive(moved.UID, shortid.MinLength)
	require.NoError(t, err)
	colliderUID := "01C0000000000000000000" + moved.UID[22:]
	origin, err := uid.New()
	require.NoError(t, err)
	baseClock := time.Now().Add(time.Hour).UnixMilli()
	colliderEv := dbtest.NewRemoteEvent(t, target, &colliderUID, "issue.created", "worker", origin, baseClock,
		dbtest.IssueDocument(t, colliderUID, jsontext.Value(`{"uid":"`+colliderUID+`","short_id":"`+movedSuffix+`","title":"collider","author":"worker","status":"open"}`)))
	_, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: target.ID, SpokeInstanceUID: origin, BoundActor: "worker",
		EventFeatures: feddb.SupportedEventFeatures,
		Events:        []db.FederationIngestEvent{{SourceEventID: 1, Event: colliderEv}},
	})
	require.NoError(t, err)

	// Ingest a mixed move + sibling update batch into target.
	movePayload, err := json.Marshal(map[string]any{
		"issue_uid": moved.UID, "from_project_uid": source.UID, "to_project_uid": target.UID,
		"from_short_id": moved.ShortID, "to_short_id": movedSuffix,
		"snapshot": map[string]string{"uid": moved.UID, "short_id": movedSuffix, "title": moved.Title, "author": "worker", "status": "open"},
	})
	require.NoError(t, err)
	moveEv := dbtest.NewRemoteEvent(t, target, &moved.UID, "issue.moved", "worker", origin, baseClock+10, movePayload)
	siblingPayload, err := json.Marshal(map[string]any{"issue_uid": batchSibling.UID, "title": "sibling after"})
	require.NoError(t, err)
	siblingEv := dbtest.NewRemoteEvent(t, target, &batchSibling.UID, "issue.updated", "worker", origin, baseClock+11, siblingPayload)

	res, err := hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: target.ID, SpokeInstanceUID: origin, BoundActor: "worker",
		EventFeatures: feddb.SupportedEventFeatures,
		Events: []db.FederationIngestEvent{
			{SourceEventID: 2, Event: moveEv},
			{SourceEventID: 3, Event: siblingEv},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, res.Accepted)

	gotMoved, err := hub.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, moved.ID, gotMoved.ID, "move must preserve local issue row ID")
	require.Equal(t, target.ID, gotMoved.ProjectID)
	require.Greater(t, len(gotMoved.ShortID), len(movedSuffix), "move must extend short ID past target collision")
	oldRef, err := hub.IssueByShortID(ctx, source.ID, moved.ShortID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, moved.UID, oldRef.UID)
	comments, err := hub.CommentsByIssue(ctx, gotMoved.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "carried over", comments[0].Body)
	gotSibling, err := hub.IssueByUID(ctx, batchSibling.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "sibling after", gotSibling.Title)

	// Follow-up edit on the previously moved issue in target must apply cleanly.
	editPayload, err := json.Marshal(map[string]any{"issue_uid": moved.UID, "title": "moved edited"})
	require.NoError(t, err)
	editEv := dbtest.NewRemoteEvent(t, target, &moved.UID, "issue.updated", "worker", origin, baseClock+20, editPayload)
	res, err = hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: target.ID, SpokeInstanceUID: origin, BoundActor: "worker",
		EventFeatures: feddb.SupportedEventFeatures,
		Events:        []db.FederationIngestEvent{{SourceEventID: 4, Event: editEv}},
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Accepted)
	gotMoved, err = hub.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "moved edited", gotMoved.Title)

	// Pull target's stream (carrying foreign-project source history alongside the
	// move) onto a cold spoke and apply through feddb.MaterializeFederatedEvents.
	spoke := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })
	locals := map[string]db.Project{}
	for _, project := range []db.Project{source, target, winner} {
		local, err := spoke.CreateProjectWithUID(ctx, "spoke-"+project.Name, project.UID)
		require.NoError(t, err)
		_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: local.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: project.ID, HubProjectUID: project.UID, Enabled: true, PushEnabled: true, Actor: "worker",
		})
		require.NoError(t, err)
		locals[project.UID] = local
	}

	read, err := hub.ReadFederation(ctx, db.FederationReadParams{ProjectID: target.ID, Limit: 200, Features: feddb.SupportedEventFeatures})
	require.NoError(t, err)
	pulled := make([]db.RemoteEvent, 0, len(read.Events))
	pulledUIDs := make([]string, 0, len(read.Events))
	for _, ev := range read.Events {
		pulled = append(pulled, dbtest.RemoteMoveEvent(ev))
		pulledUIDs = append(pulledUIDs, ev.UID)
	}
	_, err = spoke.InsertRemoteEvents(ctx, locals[target.UID].ID, pulled)
	require.NoError(t, err)
	beforeApply, err := spoke.MaxEventID(ctx)
	require.NoError(t, err)

	applyCtx, capture := feddb.WithFederationMoveResetCapture(ctx)
	applyCtx = feddb.WithFederationPulledEventUIDs(applyCtx, pulledUIDs)
	require.NoError(t, feddb.MaterializeFederatedEvents(applyCtx, spoke, locals[target.UID].ID, pulledUIDs))

	spokeMoved, err := spoke.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, locals[target.UID].ID, spokeMoved.ProjectID)
	require.Equal(t, "moved edited", spokeMoved.Title)
	spokeComments, err := spoke.CommentsByIssue(ctx, spokeMoved.ID)
	require.NoError(t, err)
	require.Len(t, spokeComments, 1)
	require.Equal(t, "carried over", spokeComments[0].Body)
	sourceReset, err := spoke.PurgeResetCheck(ctx, beforeApply, locals[source.UID].ID)
	require.NoError(t, err)
	require.Greater(t, sourceReset, beforeApply)
	require.Contains(t, capture.Resets, db.FederationProjectReset{ProjectID: locals[source.UID].ID, EventID: sourceReset})

	// A competing move pulled into winner and applied via MaterializeFederatedEvents
	// must displace target with a portable reset while keeping winner's feed clean.
	competingPayload, err := json.Marshal(map[string]any{
		"issue_uid": moved.UID, "from_project_uid": source.UID, "to_project_uid": winner.UID,
		"from_short_id": moved.ShortID, "to_short_id": movedSuffix,
		"snapshot": map[string]string{"uid": moved.UID, "short_id": movedSuffix, "title": "moved edited", "author": "worker", "status": "open"},
	})
	require.NoError(t, err)
	competingEv := dbtest.NewRemoteEvent(t, winner, &moved.UID, "issue.moved", "worker", origin, baseClock+30, competingPayload)
	_, err = spoke.InsertRemoteEvents(ctx, locals[winner.UID].ID, []db.RemoteEvent{competingEv})
	require.NoError(t, err)
	beforeCompete, err := spoke.MaxEventID(ctx)
	require.NoError(t, err)

	competeCtx, competeCapture := feddb.WithFederationMoveResetCapture(ctx)
	competeCtx = feddb.WithFederationPulledEventUIDs(competeCtx, []string{competingEv.EventUID})
	require.NoError(t, feddb.MaterializeFederatedEvents(competeCtx, spoke, locals[winner.UID].ID, []string{competingEv.EventUID}))

	spokeMoved, err = spoke.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, locals[winner.UID].ID, spokeMoved.ProjectID)
	displacedReset, err := spoke.PurgeResetCheck(ctx, beforeCompete, locals[target.UID].ID)
	require.NoError(t, err)
	require.Greater(t, displacedReset, beforeCompete)
	require.Contains(t, competeCapture.Resets, db.FederationProjectReset{ProjectID: locals[target.UID].ID, EventID: displacedReset})
	winnerFeed, err := spoke.ReadFederation(ctx, db.FederationReadParams{ProjectID: locals[winner.UID].ID, Limit: 100, Features: feddb.SupportedEventFeatures})
	require.NoError(t, err)
	require.Zero(t, winnerFeed.ResetAfterID, "winning-destination UI invalidation must preserve portable history")
	return nil
}
