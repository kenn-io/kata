package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// An issue that the user moves out of a disconnected shared project stays
// private; moving back into a left shared project is refused.
func checkPrivateIssues(t *testing.T, store db.Storage) error {
	t.Run("hub stream cannot reach it", func(t *testing.T) { checkPrivateIssueIgnoresHub(t, store) })
	t.Run("its project cannot be shared", func(t *testing.T) { checkPrivateIssueBlocksSharing(t, store) })
	t.Run("moving back is refused", func(t *testing.T) { checkReturnedPrivateIssueRefused(t, store) })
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

	// Moving back into a left shared project is refused, so leaving is final.
	last, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, p.shared.ID, last, nil))
	_, err = store.LeaveFederationReplica(ctx, p.shared.ID)
	require.NoError(t, err)
	for _, preview := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: after.ID, FromProjectID: next.ID, ToProjectID: p.shared.ID, IfMatchRev: after.Revision, Actor: "new-actor", DryRun: preview})
		require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject)
	}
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
	require.ErrorIs(t, err, db.ErrProjectMergeLeftFederationTarget, "merging into a left shared project is refused")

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
		require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject)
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

func checkReturnedPrivateIssueRefused(t *testing.T, store db.Storage) {
	ctx := t.Context()
	p := newPrivateIssue(t, store, "return")
	offline, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.shared.ID, Title: "created while away", Author: "new-actor"})
	require.NoError(t, err)
	moveLocally(t, store, offline, p.shared, p.holder)

	// Moving back into the left shared project is refused on both preview and
	// commit, leaving private edits untouched and unpublished.
	for _, issue := range []db.Issue{p.issue, offline} {
		cur, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		for _, preview := range []bool{true, false} {
			_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: cur.ID, FromProjectID: p.holder.ID, ToProjectID: p.shared.ID,
				IfMatchRev: cur.Revision, Actor: "new-actor", DryRun: preview,
			})
			require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject)
		}
	}
	bindRejoinSpokes(t, store, p.shared)
	require.Empty(t, pendingPush(t, store, p.shared))
	after, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, p.holder.ID, after.ProjectID)
	require.Equal(t, "private text", after.Body)

	// Moving between private projects carries unpublished edits even if an
	// intermediate project is purged.
	next, err := store.CreateProject(ctx, "next holder")
	require.NoError(t, err)
	moveLocally(t, store, after, p.holder, next)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.holder.ID, Actor: "new-actor", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: p.holder.ID, Actor: "new-actor"})
	require.NoError(t, err)
	kept, err := store.IssueByUID(ctx, p.issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, next.ID, kept.ProjectID)
	require.Equal(t, "private text", kept.Body)
	comments, err := store.CommentsByIssue(ctx, kept.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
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

	// Unmarked moves from a left shared project are refused before sharing;
	// if the holder was already shared before marks arrived, reconnecting the
	// old home is still refused.
	taken := newPrivateIssue(t, store, "already shared")
	unmark(taken)
	_, err = store.EnableProjectFederation(ctx, taken.holder.ID, "new-actor")
	var unclear *db.PrivateIssuesError
	require.ErrorAs(t, err, &unclear)
	require.NotNil(t, unclear)
	require.True(t, unclear.UnclearMove)
	already := newPrivateIssue(t, store, "already shared before unmark")
	_, err = store.EnableProjectFederation(ctx, already.holder.ID, "new-actor")
	require.NoError(t, err)
	unmark(already)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: already.shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: 1, HubProjectUID: already.shared.UID, Actor: "new-actor", Enabled: true, PushEnabled: true})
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
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: after.ID, FromProjectID: p.holder.ID, ToProjectID: p.shared.ID, IfMatchRev: after.Revision, Actor: "new-actor"})
	require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject)

	// Merging a left shared project into the private holder combines shared
	// history with the unacknowledged local move, so sharing refuses until the
	// moved task leaves or is purged.
	p = newPrivateIssue(t, store, "merged home")
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{SourceProjectID: p.shared.ID, TargetProjectID: p.holder.ID, Actor: "new-actor"})
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, p.holder.ID, "new-actor")
	require.ErrorIs(t, err, db.ErrPrivateIssues)
	_, err = store.PurgeIssue(ctx, p.issue.ID, "new-actor", nil)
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
