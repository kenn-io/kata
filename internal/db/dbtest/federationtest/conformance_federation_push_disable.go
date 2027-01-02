package federationtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// A spoke stops pushing only after the hub accepted its local changes and the
// replica holds no claim work. Refusal changes nothing; success keeps cursors,
// tasks, and events so a later push enablement continues from the same place.
func checkFederationPushDisableWaitsForLocalWork(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "local work", Author: "bound-agent"})
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: hubUID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)

	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrFederationPushPending)
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled, "refusal keeps pushing the unaccepted change")

	accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))

	now := time.Now().UTC()
	otherInstance, err := uid.New()
	require.NoError(t, err)
	otherClaim, err := uid.New()
	require.NoError(t, err)
	require.NoError(t, store.UpsertClaimCache(ctx, db.IssueClaim{
		ClaimUID: otherClaim, ProjectID: project.ID, IssueUID: issue.UID,
		Holder: "bound-agent", HolderInstanceUID: otherInstance, ClientKind: "cli",
		ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1,
	}))
	ownClaim, err := uid.New()
	require.NoError(t, err)
	second, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claimed here", Author: "bound-agent"})
	require.NoError(t, err)
	accepted, err = store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))
	require.NoError(t, store.UpsertClaimCache(ctx, db.IssueClaim{
		ClaimUID: ownClaim, ProjectID: project.ID, IssueUID: second.UID,
		Holder: "bound-agent", HolderInstanceUID: store.InstanceUID(), ClientKind: "agent",
		ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1,
	}))
	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrFederationClaimsHeld, "a live claim held by this replica keeps push on")
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, second.UID, db.ClaimStatus{Held: false, HubNow: now.Add(time.Second)}))

	pending, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: project.ID, IssueRef: second.UID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: store.InstanceUID(), Holder: "bound-agent", ClientKind: "cli"},
		ClaimKind: "hard",
	})
	require.NoError(t, err)
	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrFederationClaimsHeld, "a claim request waiting for the hub keeps push on")
	require.NoError(t, store.RejectPendingClaim(ctx, pending.RequestUID, "withdrawn", now))

	before, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	disabled, err := store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.NoError(t, err, "another installation's claim does not belong to this one, even under the same actor")
	assert.False(t, disabled.PushEnabled)
	assert.Equal(t, before.PushCursorEventID, disabled.PushCursorEventID)
	assert.Equal(t, before.PullCursorEventID, disabled.PullCursorEventID)
	assert.Equal(t, before.Actor, disabled.Actor)
	assert.True(t, disabled.Enabled)
	again, err := store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.NoError(t, err)
	assert.False(t, again.PushEnabled)

	// A caller retries after a failed provider release with push already off.
	// The old credential still forwards claims, so a claim taken in between
	// must block that retry until it is released.
	lateClaim, err := uid.New()
	require.NoError(t, err)
	require.NoError(t, store.UpsertClaimCache(ctx, db.IssueClaim{
		ClaimUID: lateClaim, ProjectID: project.ID, IssueUID: issue.UID,
		Holder: "bound-agent", HolderInstanceUID: store.InstanceUID(), ClientKind: "cli",
		ClaimKind: "hard", AcquiredAt: now, UpdatedAt: now, Revision: 1,
	}))
	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrFederationClaimsHeld, "a claim taken after push stopped blocks the retry")
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{Held: false, HubNow: now.Add(2 * time.Second)}))
	again, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.NoError(t, err)
	assert.False(t, again.PushEnabled)
	for _, id := range []int64{issue.ID, second.ID} {
		_, err := store.IssueByID(ctx, id)
		require.NoError(t, err, "turning push off keeps local tasks")
	}
	return nil
}

// A spoke's bound actor changes only after work presented to the hub as the
// old actor is finished: accepted local changes while push is on and cron
// runs the old actor started. Refusal keeps the old actor.
func checkFederationBoundActorReplacementWaitsForWork(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	job, _ := dbtest.NativeFederationDefinitionsAs(t, store, project, "first-actor")
	runUID, err := uid.New()
	require.NoError(t, err)
	started, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "first-actor", Status: "running", Summary: cron.Summary{Version: 1}})
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: hubUID, Actor: "first-actor"})
	require.NoError(t, err)
	accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	_, err = store.EnableFederationPush(ctx, project.ID, max(accepted, adopted.Binding.PushCursorEventID))
	require.NoError(t, err)

	_, err = store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), "first-actor", "second-actor")
	require.ErrorIs(t, err, db.ErrFederationRunsActive, "a running run must keep the actor that started it")
	finished, err := store.ObserveCronRun(ctx, db.ObserveCronRun{ProjectID: project.ID, UID: runUID, JobUID: &job.UID, DefinitionEventUID: &job.DefinitionEventUID, Actor: "first-actor", Status: "succeeded", Summary: cron.Summary{Version: 1}, ExpectedRevision: started.Run.Revision})
	require.NoError(t, err)
	require.Equal(t, "succeeded", finished.Run.Status)

	_, err = store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), "first-actor", "second-actor")
	require.ErrorIs(t, err, db.ErrFederationPushPending, "the finished run is not yet accepted by the hub")
	accepted, err = store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))

	_, err = store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), "other-actor", "second-actor")
	require.ErrorIs(t, err, db.ErrFederationBoundActorChanged)
	before, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, "first-actor", before.Actor)

	replaced, err := store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), "first-actor", "second-actor")
	require.NoError(t, err)
	assert.Equal(t, "second-actor", replaced.Actor)
	assert.True(t, replaced.PushEnabled)
	assert.Equal(t, before.PushCursorEventID, replaced.PushCursorEventID)
	again, err := store.ReplaceFederationBoundActorWhenSettled(ctx, project.ID, store.InstanceUID(), "first-actor", "second-actor")
	require.NoError(t, err)
	assert.Equal(t, "second-actor", again.Actor)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "after the change", Author: "someone"})
	require.NoError(t, err)
	assert.Equal(t, "second-actor", issue.Author, "later local changes carry the new bound actor")

	// A read-only binding never pushes its local events, so they do not wait.
	readOnly, err := store.CreateProject(ctx, "read-only-project")
	require.NoError(t, err)
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: readOnly.ID, Title: "before attach", Author: "someone"})
	require.NoError(t, err)
	readOnlyHub, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: readOnly.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 43, HubProjectUID: readOnlyHub,
		ReplayHorizonEventID: 1, Actor: "first-actor", Enabled: true,
	})
	require.NoError(t, err)
	upgraded, err := store.ReplaceFederationBoundActorWhenSettled(ctx, readOnly.ID, store.InstanceUID(), "first-actor", "second-actor")
	require.NoError(t, err)
	assert.Equal(t, "second-actor", upgraded.Actor)
	assert.False(t, upgraded.PushEnabled)
	return nil
}

// Turning push off makes a spoke read-only, which cannot own an active
// external root binding. The refusal keeps pushing and keeps the binding.
func checkFederationPushDisableRefusesExternalRoot(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "bound root", Author: "bound-agent"})
	require.NoError(t, err)
	root, _, err := store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: project.ID, IssueID: issue.ID, ConnectorInstance: "notes", ExternalRootKey: "root-key",
		ExternalAccountKey: "account-key", Actor: "bound-agent", ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	hubUID, err := uid.New()
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: hubUID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)
	accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))

	_, err = store.DisableFederationPushWhenSettled(ctx, project.ID, store.InstanceUID())
	require.ErrorIs(t, err, db.ErrExternalRootFederationConflict)
	binding, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.True(t, binding.PushEnabled, "refusal keeps the replica collaborating")
	kept, err := store.ExternalRootBindingByID(ctx, root.ID)
	require.NoError(t, err)
	assert.True(t, kept.Active, "refusal keeps the external root binding")
	return nil
}

// A spoke that stops pushing keeps the changes the hub has not accepted. They
// wait for the next push enablement, and a hub reset must not delete them.
func checkFederationPushStopKeepsUnsentWork(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	sent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "already sent", Author: "bound-agent"})
	require.NoError(t, err)
	pushing, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)
	accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))
	pushing.PushCursorEventID = accepted
	_, comment, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: sent.ID, Author: "bound-agent", Body: "unsent comment"})
	require.NoError(t, err)

	stopped := pushing
	stopped.PushEnabled = false
	stopped, err = store.UpsertFederationBinding(ctx, stopped)
	require.NoError(t, err)
	assert.False(t, stopped.PushEnabled)
	// Repeating the join while push is off must not forget the unsent work.
	stopped, err = store.UpsertFederationBinding(ctx, stopped)
	require.NoError(t, err)
	waiting, _, err := store.PendingFederationPushStats(ctx, project.ID, store.InstanceUID(), 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), waiting, "only the unsent comment waits, not the accepted task")
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "while off", Author: "bound-agent"})
	require.ErrorIs(t, err, db.ErrFederatedReadOnly)

	maxLocal, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	resumed, err := store.EnableFederationPush(ctx, project.ID, maxLocal)
	require.NoError(t, err)
	pending, err := store.PendingFederationPushEvents(ctx, project.ID, store.InstanceUID(), resumed.PushCursorEventID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, comment.UID, pending[0].UID)
	return nil
}

// After a hub purge the spoke deletes its copy and downloads the project again.
// An unsent new task would be lost, so it holds that back. An unsent edit does
// not, even on the purged task, and every other task comes back with its own
// unsent edits.
func checkFederationPushOffReset(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	purged, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "purged on the hub", Author: "bound-agent"})
	require.NoError(t, err)
	other, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "unrelated", Author: "bound-agent"})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)
	accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))
	for _, issue := range []db.Issue{purged, other} {
		_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "bound-agent", Body: "unsent comment"})
		require.NoError(t, err)
	}
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: other.ID, ToIssueID: purged.ID, Type: "blocks", Author: "bound-agent"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: other.ID, FromShortID: other.ShortID, FromUID: other.UID, ToShortID: purged.ShortID, ToUID: purged.UID, Actor: "bound-agent"})
	require.NoError(t, err)
	// The hub accepted this one although earlier edits still wait, so its own
	// state replaces the local copy.
	_, acceptedLater, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "bound-agent", Body: "accepted comment"})
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, project.ID, []string{acceptedLater.UID}))
	stop := func() {
		t.Helper()
		binding, err := store.FederationBindingByProject(ctx, project.ID)
		require.NoError(t, err)
		binding.PushEnabled = false
		_, err = store.UpsertFederationBinding(ctx, binding)
		require.NoError(t, err)
	}
	stop()

	require.NoError(t, store.CheckHeldFederationReset(ctx, project.ID))
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 20, 19))
	hub, err := uid.New()
	require.NoError(t, err)
	now := time.Now().UnixMilli()
	baseline := []db.RemoteEvent{
		dbtest.NewRemoteEvent(t, project, nil, "project.federation_enabled", "hub-agent", hub, now, []byte(`{}`)),
		dbtest.NewRemoteEvent(t, project, &other.UID, "issue.snapshot", "hub-agent", hub, now+1, relocationSnapshotDocument(t, other)),
	}
	_, err = store.InsertRemoteEvents(ctx, project.ID, baseline)
	require.NoError(t, err)
	require.NoError(t, db.MaterializeFederatedEvents(ctx, store, project.ID, []string{baseline[0].EventUID, baseline[1].EventUID}))
	back, err := store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(ctx, back.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1, "the unrelated task keeps only its unsent comment")
	assert.Equal(t, "unsent comment", comments[0].Body)
	_, err = store.IssueByUID(ctx, purged.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
	waiting, _, err := store.PendingFederationPushStats(ctx, project.ID, store.InstanceUID(), 0)
	require.NoError(t, err)
	assert.Equal(t, int64(3), waiting, "both comments and the link still wait")

	// After the reset the hub sends back this spoke's own task that it accepted
	// after the purge. The copy gets an event ID past the held cursor.
	returned := db.Issue{}
	returned.UID, err = uid.New()
	require.NoError(t, err)
	returned.Title, returned.ShortID, returned.Author, returned.Status = "sent after the purge", "re7d", "bound-agent", "open"
	own := dbtest.NewRemoteEvent(t, project, &returned.UID, "issue.snapshot", "bound-agent", store.InstanceUID(), now+2, relocationSnapshotDocument(t, returned))
	inserted, err := store.InsertRemoteEvents(ctx, project.ID, []db.RemoteEvent{own})
	require.NoError(t, err)
	require.Equal(t, []bool{true}, inserted)
	waiting, _, err = store.PendingFederationPushStats(ctx, project.ID, store.InstanceUID(), 0)
	require.NoError(t, err)
	assert.Equal(t, int64(3), waiting, "the task came from the hub, so it does not wait")
	require.NoError(t, store.CheckHeldFederationReset(ctx, project.ID))

	_, err = store.EnableFederationPush(ctx, project.ID, 0)
	require.NoError(t, err)
	unsent, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "never sent", Author: "bound-agent"})
	require.NoError(t, err)
	// The hub can refuse the task and still accept later work.
	_, later, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: back.ID, Author: "bound-agent", Body: "accepted later"})
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPushEvents(ctx, project.ID, []string{later.UID}))
	stop()
	// A single-project unsent creation survives reset, so it does not block it.
	require.NoError(t, store.CheckHeldFederationReset(ctx, project.ID))
	require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 30, 29))
	kept, err := store.IssueByUID(ctx, unsent.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "never sent", kept.Title)

	// A held move into the project would be deleted by reset, so it still blocks.
	_, err = store.EnableFederationPush(ctx, project.ID, 0)
	require.NoError(t, err)
	sourceProject, err := store.CreateProject(ctx, "spoke-move-source")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: sourceProject.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 43, HubProjectUID: sourceProject.UID,
		ReplayHorizonEventID: 1, PushEnabled: true, Actor: "bound-agent", Enabled: true,
	})
	require.NoError(t, err)
	movedIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: sourceProject.ID, Title: "moved in while held", Author: "bound-agent"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: movedIssue.ID, FromProjectID: sourceProject.ID, ToProjectID: project.ID,
		IfMatchRev: movedIssue.Revision, Actor: "bound-agent",
	})
	require.NoError(t, err)
	stop()
	require.ErrorIs(t, store.CheckHeldFederationReset(ctx, project.ID), db.ErrFederationResetBlockedByPendingPush)
	require.ErrorIs(t, store.ResetFederatedProject(ctx, project.ID, 40, 39), db.ErrFederationResetBlockedByPendingPush)
	stillMoved, err := store.IssueByUID(ctx, movedIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, project.ID, stillMoved.ProjectID)
	return nil
}

// A token refresh writes what it read earlier. A sync that moved the progress
// and a join that stopped push in between must both win.
func checkFederationRefreshKeepsProgress(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	stale := db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 9, PullCursorEventID: 8, PushEnabled: true,
		Actor: "bound-agent", Enabled: true,
	}
	_, err = store.RefreshFederationBinding(ctx, stale, false)
	require.ErrorIs(t, err, db.ErrNotFound, "a refresh must not attach a project that left")
	moved := stale
	moved.ReplayHorizonEventID, moved.PullCursorEventID, moved.PushCursorEventID = 20, 30, 12
	_, err = store.UpsertFederationBinding(ctx, moved)
	require.NoError(t, err)

	stale.AllowInsecure = true
	refreshed, err := store.RefreshFederationBinding(ctx, stale, false)
	require.NoError(t, err)
	assert.True(t, refreshed.AllowInsecure)
	assert.True(t, refreshed.PushEnabled)
	assert.Equal(t, []int64{20, 30, 12}, []int64{refreshed.ReplayHorizonEventID, refreshed.PullCursorEventID, refreshed.PushCursorEventID})

	stopped, err := store.RefreshFederationBinding(ctx, stale, true)
	require.NoError(t, err)
	assert.False(t, stopped.PushEnabled)
	_, err = store.RefreshFederationBinding(ctx, stale, false)
	require.NoError(t, err)
	stored, err := store.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.False(t, stored.PushEnabled, "push stays off")
	assert.Equal(t, int64(12), stored.PushCursorEventID)
	return nil
}

// A destination that still owes a move needs its source project to push. The
// source keeps pushing, or every later push of the destination would fail.
func checkFederationPushStopRefusesOwedMove(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	var projects [2]db.Project
	var bindings [2]db.FederationBinding
	for i, name := range []string{"source-project", "destination-project"} {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		projects[i] = project
		bindings[i], err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: project.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: int64(42 + i), HubProjectUID: project.UID,
			ReplayHorizonEventID: 1, PushEnabled: true, Actor: "bound-agent", Enabled: true,
		})
		require.NoError(t, err)
	}
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "moved", Author: "bound-agent"})
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: projects[0].ID, ToProjectID: projects[1].ID, IfMatchRev: issue.Revision, Actor: "bound-agent"})
	require.NoError(t, err)

	bindings[0].PushEnabled = false
	_, err = store.UpsertFederationBinding(ctx, bindings[0])
	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
	source, err := store.FederationBindingByProject(ctx, projects[0].ID)
	require.NoError(t, err)
	assert.True(t, source.PushEnabled)

	for _, project := range projects {
		accepted, err := store.MaxLocalOriginEventID(ctx, project.ID)
		require.NoError(t, err)
		require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, accepted))
	}
	source, err = store.UpsertFederationBinding(ctx, bindings[0])
	require.NoError(t, err)
	assert.False(t, source.PushEnabled)
	return nil
}
