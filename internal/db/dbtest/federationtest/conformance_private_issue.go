package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// An issue that the user moves out of a disconnected shared project is private
// until they move it back.
func checkPrivateIssues(t *testing.T, store db.Storage) error {
	t.Run("hub stream cannot reach it", func(t *testing.T) { checkPrivateIssueIgnoresHub(t, store) })
	t.Run("its project cannot be shared", func(t *testing.T) { checkPrivateIssueBlocksSharing(t, store) })
	t.Run("returning publishes it", func(t *testing.T) { checkReturnedPrivateIssue(t, store) })
	t.Run("passes through other projects", func(t *testing.T) { checkPassedIssueStaysLocal(t, store) })
	t.Run("moved before marks existed", func(t *testing.T) { checkUnmarkedPrivateIssue(t, store) })
	t.Run("follows its shared project", func(t *testing.T) { checkPrivateIssueHome(t, store) })
	return nil
}

// privateIssue is an issue that moved from shared, now disconnected, to holder.
type privateIssue struct {
	shared, holder db.Project
	issue          db.Issue
	early          db.Event // Written in shared after disconnecting.
}

func newPrivateIssue(t *testing.T, store db.Storage, name string) privateIssue {
	t.Helper()
	ctx := t.Context()
	shared, err := store.CreateProject(ctx, "shared "+name)
	require.NoError(t, err)
	holder, err := store.CreateProject(ctx, "private "+name)
	require.NoError(t, err)
	bindRejoinSpokes(t, store, shared)
	issue := createHubIssue(t, store, shared)
	_, err = store.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)
	_, early, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "written before the move"})
	require.NoError(t, err)
	moveLocally(t, store, issue, shared, holder)
	return privateIssue{shared: shared, holder: holder, issue: editPrivately(t, store, issue.UID, "private text"), early: early}
}

// checkPassedIssueStaysLocal moves a private issue through projects whose hubs
// were never given it. Those projects can be shared, merged and rejoined as if
// it had never been there, and nothing about it waits for their hubs.
func checkPassedIssueStaysLocal(t *testing.T, store db.Storage) {
	ctx := t.Context()
	create := func(name string) db.Project {
		t.Helper()
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		return project
	}
	leave := func(project db.Project) {
		t.Helper()
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, project.ID)
		require.NoError(t, err)
	}
	share := func(project db.Project) {
		t.Helper()
		_, err := store.EnableProjectFederation(ctx, project.ID, "new-actor")
		require.NoError(t, err, project.Name)
	}

	// The project that held it was shared for a while, so its edits no longer
	// travel along.
	edited := newPrivateIssue(t, store, "edited on the way")
	_, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: edited.holder.ID, HubURL: "https://second.example", HubProjectID: 9, HubProjectUID: edited.holder.UID, HubEventFeatures: db.SupportedEventFeatures, Actor: "new-actor"})
	require.NoError(t, err)
	leave(edited.holder)
	between, end := create("edited between"), create("edited end")
	bindRejoinSpokes(t, store, between)
	leave(between)
	moveLocally(t, store, edited.issue, edited.holder, between)
	editPrivately(t, store, edited.issue.UID, "text for no hub")
	moveLocally(t, store, edited.issue, between, end)
	bindRejoinSpokes(t, store, between)
	pending, err := store.PendingFederationPushEvents(ctx, between.ID, store.InstanceUID(), 0, 100)
	require.NoError(t, err)
	for _, event := range pending {
		require.NotEqual(t, edited.issue.UID, db.EventIssueUID(event.IssueUID), event.Type)
	}

	// A merge keeps the moves in another project.
	merged := newPrivateIssue(t, store, "merged on the way")
	source, target, last := create("merged between"), create("merged target"), create("merged end")
	moveLocally(t, store, merged.issue, merged.holder, source)
	moveLocally(t, store, merged.issue, source, last)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: source.ID, TargetProjectID: target.ID, Actor: "new-actor"})
	require.NoError(t, err)
	share(target)
	share(last)

	// The issue passed through before any project was shared.
	first, early, home, final := create("early origin"), create("early between"), create("early home"), create("early end")
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: first.ID, Title: "Early", Author: "new-actor"})
	require.NoError(t, err)
	moveLocally(t, store, issue, first, early)
	moveLocally(t, store, issue, early, home)
	_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: home.ID, HubURL: "https://first.example", HubProjectID: 8, HubProjectUID: home.UID, HubEventFeatures: db.SupportedEventFeatures, Actor: "new-actor"})
	require.NoError(t, err)
	leave(home)
	moveLocally(t, store, issue, home, final)
	share(early)
	share(final)
}

func requireHeldElsewhere(t *testing.T, err error) {
	t.Helper()
	refusal, ok := errors.AsType[*db.PrivateIssuesError](err)
	require.True(t, ok && refusal.HeldElsewhere, "%v", err)
}

func editPrivately(t *testing.T, store db.Storage, issueUID, body string) db.Issue {
	t.Helper()
	issue, err := store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, _, err = store.EditIssue(t.Context(), db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "new-actor"})
	require.NoError(t, err)
	issue, err = store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	return issue
}

func moveLocally(t *testing.T, store db.Storage, issue db.Issue, from, to db.Project) db.MoveIssueProjectOut {
	t.Helper()
	current, err := store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: current.Revision, Actor: "new-actor", DryRun: true})
	require.NoError(t, err, "a preview agrees with the move")
	moved, err := store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: from.ID, ToProjectID: to.ID, IfMatchRev: current.Revision, Actor: "new-actor"})
	require.NoError(t, err)
	return moved
}

// hubSnapshot delivers the hub's copy of an issue, newer than every local edit.
func hubSnapshot(t *testing.T, store db.Storage, project db.Project, issue db.Issue) {
	t.Helper()
	origin, err := uid.New()
	require.NoError(t, err)
	issue.Body = "hub text"
	event := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.snapshot", "worker", origin, newestClock(t, store)+1, relocationSnapshotDocument(t, issue))
	_, err = store.InsertRemoteEvents(t.Context(), project.ID, []db.RemoteEvent{event})
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(t.Context(), project.ID))
}

func newestClock(t *testing.T, store db.Storage) int64 {
	t.Helper()
	last, err := store.MaxEventID(t.Context())
	require.NoError(t, err)
	events, err := store.EventsAfter(t.Context(), db.EventsAfterParams{AfterID: last - 1, Limit: 1})
	require.NoError(t, err)
	require.Len(t, events, 1)
	return events[0].HLCPhysicalMS
}

func pendingPush(t *testing.T, store db.Storage, project db.Project) []db.Event {
	t.Helper()
	binding, err := store.FederationBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	events, err := store.PendingFederationPushEvents(t.Context(), project.ID, store.InstanceUID(), binding.PushCursorEventID, 100)
	require.NoError(t, err)
	return events
}

func checkPrivateIssueIgnoresHub(t *testing.T, store db.Storage) {
	ctx := t.Context()
	p := newPrivateIssue(t, store, "stream")
	next, err := store.CreateProject(ctx, "second private stream")
	require.NoError(t, err)
	joined, err := store.CreateProject(ctx, "joined stream")
	require.NoError(t, err)
	moveLocally(t, store, p.issue, p.holder, next)
	other, otherCreated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.shared.ID, Title: "stays shared", Author: "new-actor"})
	require.NoError(t, err)
	before, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	bindRejoinSpokes(t, store, p.shared, joined)
	moved, err := store.LocallyMovedIssues(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Equal(t, []db.LocallyMovedIssue{{UID: before.UID, ShortID: before.ShortID, Title: before.Title, ProjectName: next.Name}}, moved)
	hidden, err := store.LocallyMovedIssues(db.WithAuthorizedProjects(ctx, []string{p.shared.UID}), p.shared.ID)
	require.NoError(t, err)
	require.Empty(t, hidden, "a caller without access to the other project is not told about it")
	require.Equal(t, []string{otherCreated.UID}, eventUIDs(pendingPush(t, store, p.shared)))
	acknowledged, err := store.IsFederationEventAcknowledged(ctx, p.shared.ID, p.early.UID)
	require.NoError(t, err)
	require.False(t, acknowledged)

	hubSnapshot(t, store, p.shared, p.issue)
	origin, err := uid.New()
	require.NoError(t, err)
	unjoinedUID, err := uid.New()
	require.NoError(t, err)
	for _, target := range []db.Project{joined, {UID: unjoinedUID, Name: "unjoined"}, p.shared} {
		from := p.shared.UID
		if target.UID == from {
			from = joined.UID
		}
		raw, err := json.Marshal(map[string]any{
			"issue_uid": before.UID, "from_project_uid": from, "from_short_id": p.issue.ShortID,
			"to_project_uid": target.UID, "to_short_id": p.issue.ShortID, "snapshot": relocationSnapshotDocument(t, p.issue),
		})
		require.NoError(t, err)
		_, err = store.InsertRemoteEvents(ctx, p.shared.ID, []db.RemoteEvent{
			dbtest.NewRemoteEvent(t, target, &before.UID, "issue.moved", "worker", origin, newestClock(t, store)+1, jsontext.Value(raw)),
		})
		require.NoError(t, err)
		require.NoError(t, store.MaterializeFederatedProject(ctx, p.shared.ID))
		require.NoError(t, store.MaterializeFederatedProject(ctx, joined.ID))
	}
	after, err := store.IssueByUID(ctx, before.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, before, after)
	still, err := store.IssueByUID(ctx, other.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.shared.ID, still.ProjectID)

	// The hub's ignored moves do not count as sharing, so the issue can return.
	last, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, p.shared.ID, last, nil))
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Equal(t, p.shared.ID, moveLocally(t, store, after, next, p.shared).Issue.ProjectID)
}

func checkPrivateIssueBlocksSharing(t *testing.T, store db.Storage) {
	ctx := t.Context()
	p := newPrivateIssue(t, store, "sharing")
	hubUID, err := uid.New()
	require.NoError(t, err)
	enable := func() error {
		_, err := store.EnableProjectFederation(ctx, p.holder.ID, "new-actor")
		return err
	}
	adopt := func() error {
		_, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: p.holder.ID, HubURL: "https://other-hub.example", HubProjectID: 9, HubProjectUID: hubUID, ReplayHorizonEventID: 1, Actor: "new-actor"})
		return err
	}
	join := func(project db.Project) error {
		_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://other-hub.example", HubProjectID: 9, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
		return err
	}
	preflight := func() error {
		_, err := store.LocallyMovedIssues(ctx, p.holder.ID)
		return err
	}
	refused := func(name string, err error, connected bool) {
		t.Helper()
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal, name)
		require.Equal(t, []string{p.shared.Name}, refusal.Homes)
		require.Equal(t, connected, refusal.HomeConnected)
		require.Len(t, refusal.Issues, 1)
		require.Equal(t, p.issue.UID, refusal.Issues[0].UID)
	}
	// A plain rejoin gives the hub no baseline to learn the issue from.
	refused("join", join(p.holder), false)
	refused("preflight", preflight(), false)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: p.holder.ID, TargetProjectID: p.shared.ID, Actor: "new-actor"})
	require.ErrorIs(t, err, db.ErrPrivateIssues, "a merge would leave the private edits unpublished")

	// Two hubs never share it at once.
	bindRejoinSpokes(t, store, p.shared)
	for name, attempt := range map[string]func() error{"hub": enable, "adopt": adopt, "preflight": preflight} {
		refused(name, attempt(), true)
	}
	refused("join", join(p.holder), true)
	_, err = store.FederationBindingByProject(ctx, p.holder.ID)
	require.ErrorIs(t, err, db.ErrNotFound)

	// After leaving the first hub for good, the user can share it with another,
	// which then moves it like any issue. The first hub stays shut out.
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)
	require.NoError(t, adopt())
	holder, err := store.ProjectByID(ctx, p.holder.ID)
	require.NoError(t, err)
	target, err := store.CreateProject(ctx, "second hub target")
	require.NoError(t, err)
	require.NoError(t, join(target))
	origin, err := uid.New()
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]any{
		"issue_uid": p.issue.UID, "from_project_uid": holder.UID, "from_short_id": p.issue.ShortID,
		"to_project_uid": target.UID, "to_short_id": p.issue.ShortID, "snapshot": relocationSnapshotDocument(t, p.issue),
	})
	require.NoError(t, err)
	_, err = store.InsertRemoteEvents(ctx, target.ID, []db.RemoteEvent{
		dbtest.NewRemoteEvent(t, target, &p.issue.UID, "issue.moved", "worker", origin, newestClock(t, store)+1, jsontext.Value(raw)),
	})
	require.NoError(t, err)
	require.NoError(t, store.MaterializeFederatedProject(ctx, target.ID))
	moved, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, target.ID, moved.ProjectID)
	_, err = store.LocallyMovedIssues(ctx, p.shared.ID)
	requireHeldElsewhere(t, err)

	// Leaving the second hub makes the issue private again.
	last, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	for _, project := range []db.Project{target, holder} {
		require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, last, nil))
	}
	for _, project := range []db.Project{target, holder} {
		_, err = store.LeaveFederationReplica(ctx, project.ID)
		require.NoError(t, err)
	}
	bindRejoinSpokes(t, store, p.shared)
	before, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	hubSnapshot(t, store, p.shared, p.issue)
	after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)
	for _, preview := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: after.ID, FromProjectID: target.ID, ToProjectID: p.shared.ID, IfMatchRev: after.Revision, Actor: "new-actor", DryRun: preview})
		require.ErrorIs(t, err, db.ErrPrivateIssueSharedElsewhere)
	}

	// Sharing a project that a private issue only passed through does not count.
	passed := newPrivateIssue(t, store, "passed through")
	end, err := store.CreateProject(ctx, "after passing through")
	require.NoError(t, err)
	moveLocally(t, store, passed.issue, passed.holder, end)
	for _, project := range []db.Project{passed.holder, end} {
		_, err = store.EnableProjectFederation(ctx, project.ID, "new-actor")
		require.NoError(t, err)
	}

	// Nor does it keep a disconnected project it passed through from returning.
	transit := newPrivateIssue(t, store, "transit home")
	between, err := store.CreateProject(ctx, "transit between")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, between)
	_, err = store.LeaveFederationReplica(ctx, between.ID)
	require.NoError(t, err)
	moveLocally(t, store, transit.issue, transit.holder, between)
	// A refused close leaves an audit record that never goes to a hub.
	_, err = store.InsertCloseThrottledEvent(ctx, transit.issue.ID, "new-actor", db.CloseThrottledPayload{Reason: db.CloseThrottleReasonDuplicateMessage})
	require.NoError(t, err)
	final, err := store.CreateProject(ctx, "transit end")
	require.NoError(t, err)
	moveLocally(t, store, transit.issue, between, final)
	_, err = store.EnableProjectFederation(ctx, final.ID, "new-actor")
	require.NoError(t, err)
	unrelated, err := store.LocallyMovedIssues(ctx, between.ID)
	require.NoError(t, err)
	require.Empty(t, unrelated)
	bindRejoinSpokes(t, store, between)
	_, err = store.LocallyMovedIssues(ctx, transit.shared.ID)
	requireHeldElsewhere(t, err)

	// A move between two connected projects tells the hub, so it does count.
	connectedA, err := store.CreateProject(ctx, "connected first")
	require.NoError(t, err)
	connectedB, err := store.CreateProject(ctx, "connected second")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, connectedA, connectedB)
	// The first project gets the issue only through a move.
	known := createHubIssue(t, store, connectedB)
	moveLocally(t, store, known, connectedB, connectedA)
	moveLocally(t, store, known, connectedA, connectedB)
	newest, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	for _, project := range []db.Project{connectedA, connectedB} {
		require.NoError(t, store.AcknowledgeFederationPush(ctx, project.ID, newest, nil))
	}
	_, err = store.LeaveFederationReplica(ctx, connectedB.ID)
	require.NoError(t, err)
	away, err := store.CreateProject(ctx, "after connected move")
	require.NoError(t, err)
	moveLocally(t, store, known, connectedB, away)
	listed, err := store.LocallyMovedIssues(ctx, connectedB.ID)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	_, err = store.EnableProjectFederation(ctx, away.ID, "new-actor")
	require.ErrorIs(t, err, db.ErrPrivateIssues, "the first project is still connected and its hub knows the issue")

	// Projects that were never shared do not mark the issues that leave them.
	first, err := store.CreateProject(ctx, "never shared")
	require.NoError(t, err)
	second, err := store.CreateProject(ctx, "shared for the first time")
	require.NoError(t, err)
	plain, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: first.ID, Title: "ordinary", Author: "new-actor"})
	require.NoError(t, err)
	moveLocally(t, store, plain, first, second)
	for _, project := range []db.Project{second, first} {
		_, err = store.EnableProjectFederation(ctx, project.ID, "new-actor")
		require.NoError(t, err)
	}
}

func checkReturnedPrivateIssue(t *testing.T, store db.Storage) {
	ctx := t.Context()
	p := newPrivateIssue(t, store, "return")
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.holder.ID, Title: "private peer", Author: "new-actor"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: p.issue.ID, ToIssueID: peer.ID, Type: "related", Author: "new-actor"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: p.issue.ID, FromShortID: p.issue.ShortID, FromUID: p.issue.UID, ToShortID: peer.ShortID, ToUID: peer.UID, Actor: "new-actor"})
	require.NoError(t, err)
	offline, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.shared.ID, Title: "created while away", Author: "new-actor"})
	require.NoError(t, err)
	away, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.shared.ID, Title: "stays private", Author: "new-actor"})
	require.NoError(t, err)
	for _, issue := range []db.Issue{offline, away} {
		moveLocally(t, store, issue, p.shared, p.holder)
	}
	// A reconnect in between advances the cursor past the withheld edits and
	// brings a hub copy that is newer than them.
	bindRejoinSpokes(t, store, p.shared)
	_, unrelated, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.shared.ID, Title: "unrelated", Author: "new-actor"})
	require.NoError(t, err)
	require.Equal(t, []string{unrelated.UID}, eventUIDs(pendingPush(t, store, p.shared)))
	require.NoError(t, store.AcknowledgeFederationPush(ctx, p.shared.ID, unrelated.ID, nil))
	renamed := p.issue
	renamed.Title = "renamed on the hub"
	hubSnapshot(t, store, p.shared, renamed)
	hubClock := newestClock(t, store)
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)

	moveLocally(t, store, p.issue, p.holder, p.shared)
	moveLocally(t, store, offline, p.holder, p.shared)
	bindRejoinSpokes(t, store, p.shared)
	var got []string
	for _, event := range pendingPush(t, store, p.shared) {
		got = append(got, event.Type+" "+*event.IssueUID)
		require.GreaterOrEqual(t, event.HLCPhysicalMS, hubClock, "an older clock would lose to the hub's copy")
	}
	require.Equal(t, []string{"issue.commented " + p.issue.UID, "issue.updated " + p.issue.UID, "issue.created " + offline.UID}, got,
		"only the returned issues are sent, without the return move or the link to a private issue")
	after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.shared.ID, after.ProjectID)
	require.Equal(t, "private text", after.Body)
	require.Equal(t, "renamed on the hub", after.Title, "a field the user left alone takes the hub's value")
	comments, err := store.CommentsByIssue(ctx, after.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	moved, err := store.LocallyMovedIssues(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Len(t, moved, 1)
	require.Equal(t, away.UID, moved[0].UID)

	// Edits made before a move and return without a reconnect are published too.
	quick := newPrivateIssue(t, store, "quick return")
	moveLocally(t, store, quick.issue, quick.holder, quick.shared)
	returnedAt := newestClock(t, store)
	bindRejoinSpokes(t, store, quick.shared)
	pending := pendingPush(t, store, quick.shared)
	require.Len(t, pending, 2)
	require.Equal(t, quick.early.UID, pending[0].UID)
	require.GreaterOrEqual(t, pending[1].HLCPhysicalMS, pending[0].HLCPhysicalMS)
	clock := func(event db.Event) db.FoldClock {
		return db.FoldClock{HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: int64(event.HLCCounter)}
	}
	require.Positive(t, db.CompareClock(clock(pending[0]), clock(quick.early)), "the edit is dated at the return")
	require.LessOrEqual(t, pending[1].HLCPhysicalMS, returnedAt)
	resets, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: quick.shared.ID, AfterID: pending[1].ID, Types: []string{db.ProjectScopeResetEventType}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, resets, 1, "open pages reload the rebuilt issue")

	// A hub that purged the issue in the meantime has nothing to apply edits to,
	// even when the issue left and returned before.
	gone := quick
	_, err = store.LeaveFederationReplica(ctx, gone.shared.ID)
	require.NoError(t, err)
	moveLocally(t, store, gone.issue, gone.shared, gone.holder)
	_, err = store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `DELETE FROM events WHERE project_id=$1 AND issue_uid=$2 AND type<>'issue.moved'`, gone.shared.ID, gone.issue.UID)
	require.NoError(t, err)
	current, err := store.IssueByUID(ctx, gone.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	for _, preview := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: current.ID, FromProjectID: gone.holder.ID, ToProjectID: gone.shared.ID, IfMatchRev: current.Revision, Actor: "new-actor", DryRun: preview})
		require.ErrorIs(t, err, db.ErrPrivateIssueGoneFromHub)
	}

	checkPrivateSubtree(t, store)
	checkPrivateEditsTravel(t, store)
}

// Unpublished edits stay with the issue. Losing the project it passed through,
// or replacing the history of the one it left, does not lose them.
func checkPrivateEditsTravel(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	for _, adopt := range []bool{false, true} {
		p := newPrivateIssue(t, store, fmt.Sprintf("travel adopt=%t", adopt))
		last, err := store.CreateProject(ctx, fmt.Sprintf("last holder adopt=%t", adopt))
		require.NoError(t, err)
		moveLocally(t, store, p.issue, p.holder, last)
		_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.holder.ID, Actor: "new-actor", Force: true})
		require.NoError(t, err)
		_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: p.holder.ID, Actor: "new-actor"})
		require.NoError(t, err)
		if adopt {
			_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: p.shared.ID, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: p.shared.UID, ReplayHorizonEventID: 1, Actor: "new-actor"})
			require.NoError(t, err)
			newest, err := store.MaxEventID(ctx)
			require.NoError(t, err)
			require.NoError(t, store.AcknowledgeFederationPush(ctx, p.shared.ID, newest, nil))
		} else {
			bindRejoinSpokes(t, store, p.shared)
		}
		hubSnapshot(t, store, p.shared, p.issue)
		_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
		require.NoError(t, err)
		moveLocally(t, store, p.issue, last, p.shared)
		bindRejoinSpokes(t, store, p.shared)
		var got []string
		for _, event := range pendingPush(t, store, p.shared) {
			got = append(got, event.Type)
			_, _, err := db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(event))
			require.NoError(t, err)
		}
		require.Equal(t, []string{"issue.commented", "issue.updated"}, got)
		require.NoError(t, store.MaterializeFederatedProject(ctx, p.shared.ID))
		after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "private text", after.Body)
		comments, err := store.CommentsByIssue(ctx, after.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
	}
}

// A parent and child from two shared projects keep their own homes.
func checkPrivateSubtree(t *testing.T, store db.Storage) {
	t.Helper()
	ctx := t.Context()
	create := func(name string) db.Project {
		project, err := store.CreateProject(ctx, name)
		require.NoError(t, err)
		return project
	}
	parentHome, childHome, holder := create("parent home"), create("child home"), create("subtree holder")
	bindRejoinSpokes(t, store, parentHome, childHome)
	parent, child := createHubIssue(t, store, parentHome), createHubIssue(t, store, childHome)
	for _, project := range []db.Project{parentHome, childHome} {
		_, err := store.LeaveFederationReplica(ctx, project.ID)
		require.NoError(t, err)
	}
	_, _, err := store.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "new-actor"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: child.ID, FromShortID: child.ShortID, FromUID: child.UID, ToShortID: parent.ShortID, ToUID: parent.UID, Actor: "new-actor"})
	require.NoError(t, err)
	require.Len(t, moveLocally(t, store, parent, parentHome, holder).Issues, 2)
	moveLocally(t, store, child, holder, childHome)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: childHome.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 2, HubProjectUID: childHome.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
	require.NoError(t, err, "the returned child is no longer private")
}

func checkUnmarkedPrivateIssue(t *testing.T, store db.Storage) {
	ctx := t.Context()
	// Older versions kept no mark and left early edits in the shared project.
	unmark := func(p privateIssue) {
		exec := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		_, err := exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.PrivateIssuePrefix+p.issue.UID)
		require.NoError(t, err)
		_, err = exec.ExecContext(ctx, `UPDATE events SET project_id=$1,project_name=$2,content_hash=$3 WHERE uid=$4`, p.shared.ID, p.shared.Name, p.early.ContentHash, p.early.UID)
		require.NoError(t, err)
	}
	p := newPrivateIssue(t, store, "unmarked")
	unmark(p)
	moved, err := store.LocallyMovedIssues(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Len(t, moved, 1, "preflight reports it before the reconnect marks it")
	bindRejoinSpokes(t, store, p.shared)
	require.Empty(t, pendingPush(t, store, p.shared))
	hubSnapshot(t, store, p.shared, p.issue)
	after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.issue, after)
	_, err = store.EnableProjectFederation(ctx, p.holder.ID, "new-actor")
	require.ErrorIs(t, err, db.ErrPrivateIssues)

	// The other project was already shared when marks arrived.
	taken := newPrivateIssue(t, store, "already shared")
	unmark(taken)
	_, err = store.EnableProjectFederation(ctx, taken.holder.ID, "new-actor")
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: taken.shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: taken.shared.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
	requireHeldElsewhere(t, err)
}

func checkPrivateIssueHome(t *testing.T, store db.Storage) {
	ctx := t.Context()
	// Adopting the shared project into another hub changes its UID.
	p := newPrivateIssue(t, store, "adopted home")
	hubUID, err := uid.New()
	require.NoError(t, err)
	adopted, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: p.shared.ID, HubURL: "https://other-hub.example", HubProjectID: 9, HubProjectUID: hubUID, ReplayHorizonEventID: 1, Actor: "new-actor"})
	require.NoError(t, err)
	hubSnapshot(t, store, adopted.Project, p.issue)
	moved, err := store.LocallyMovedIssues(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Len(t, moved, 1)
	after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.issue, after)
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)
	moveLocally(t, store, p.issue, p.holder, p.shared)
	_, err = store.EnableProjectFederation(ctx, p.holder.ID, "new-actor")
	require.NoError(t, err)

	// Merging the shared project into the private one brings them together.
	p = newPrivateIssue(t, store, "merged home")
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: p.shared.ID, TargetProjectID: p.holder.ID, Actor: "new-actor"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.holder.ID, "new-actor")
	require.NoError(t, err)

	// Purging the issue or its project removes the mark, so the hub's copy can
	// return and leave again without a stale home.
	p = newPrivateIssue(t, store, "purged")
	_, err = store.PurgeIssue(ctx, p.issue.ID, "new-actor", nil)
	require.NoError(t, err)
	moved, err = store.LocallyMovedIssues(ctx, p.shared.ID)
	require.NoError(t, err)
	require.Empty(t, moved)
	bindRejoinSpokes(t, store, p.shared)
	hubSnapshot(t, store, p.shared, p.issue)
	after, err = store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.shared.ID, after.ProjectID)
}
