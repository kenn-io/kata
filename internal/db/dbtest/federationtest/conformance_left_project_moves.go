package federationtest

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func checkLeftProjectMoveAndPreJoinRules(t *testing.T, store db.Storage) error {
	t.Run("refuses moves and merges into left project", func(t *testing.T) {
		checkRefusesMoveAndMergeIntoLeftProject(t, store)
	})
	t.Run("full path proof for ordinary local moves", func(t *testing.T) {
		checkFullPathProofForOrdinaryLocalMoves(t, store)
	})
	t.Run("single-project export gap refuses later share", func(t *testing.T) {
		checkSingleProjectExportGapRefusesShare(t, store)
	})
	t.Run("remediation hints work end to end", func(t *testing.T) {
		checkRemediationHintsEndToEnd(t, store)
	})
	return nil
}

func checkRefusesMoveAndMergeIntoLeftProject(t *testing.T, store db.Storage) {
	ctx := t.Context()
	shared, err := store.CreateProject(ctx, "left-shared")
	require.NoError(t, err)
	otherShared, err := store.CreateProject(ctx, "left-shared-two")
	require.NoError(t, err)
	local, err := store.CreateProject(ctx, "pure-local")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, shared, otherShared)
	sharedIssue := createHubIssue(t, store, shared)
	otherSharedIssue := createHubIssue(t, store, otherShared)
	for _, p := range []db.Project{shared, otherShared} {
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}
	localIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "local task", Author: "new-actor"})
	require.NoError(t, err)

	// Moving local -> left and left -> left are refused on dry-run and commit.
	for _, tc := range []struct {
		name     string
		issue    db.Issue
		from, to db.Project
	}{
		{"local to left", localIssue, local, shared},
		{"left to left", otherSharedIssue, otherShared, shared},
	} {
		for _, dry := range []bool{true, false} {
			_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
				IssueID: tc.issue.ID, FromProjectID: tc.from.ID, ToProjectID: tc.to.ID,
				IfMatchRev: tc.issue.Revision, Actor: "new-actor", DryRun: dry,
			})
			require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject, tc.name)
			require.ErrorIs(t, err, db.ErrFederatedMoveUnsupported, tc.name)
			require.ErrorIs(t, err, db.ErrFederatedReadOnly, tc.name)
		}
	}

	// Moving out of a left project into a purely local project still works
	// (#2746), and moving back into the left project is refused (final).
	movedOut := moveLocally(t, store, sharedIssue, shared, local)
	require.Equal(t, local.ID, movedOut.Issue.ProjectID)
	edited := editPrivately(t, store, sharedIssue.UID, "private after move out")
	for _, dry := range []bool{true, false} {
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: edited.ID, FromProjectID: local.ID, ToProjectID: shared.ID,
			IfMatchRev: edited.Revision, Actor: "new-actor", DryRun: dry,
		})
		require.ErrorIs(t, err, db.ErrFederatedMoveIntoLeftProject)
	}
	bindRejoinSpokes(t, store, shared)
	require.Empty(t, pendingPush(t, store, shared), "moving out and reconnecting sends no private text")
	_, err = store.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)

	// Moving between two active same-hub bindings while still a member works.
	activeA, err := store.CreateProject(ctx, "active-hub-a")
	require.NoError(t, err)
	activeB, err := store.CreateProject(ctx, "active-hub-b")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, activeA, activeB)
	activeIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: activeA.ID, Title: "same hub move", Author: "new-actor"})
	require.NoError(t, err)
	movedActive, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: activeIssue.ID, FromProjectID: activeA.ID, ToProjectID: activeB.ID,
		IfMatchRev: activeIssue.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	require.Equal(t, activeB.ID, movedActive.Issue.ProjectID)

	// Merging any project into a left shared project is refused.
	for _, source := range []db.Project{local, otherShared} {
		_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
			SourceProjectID: source.ID, TargetProjectID: shared.ID, Actor: "new-actor",
		})
		require.ErrorIs(t, err, db.ErrProjectMergeLeftFederationTarget)
		require.ErrorIs(t, err, db.ErrProjectMergeFederationBinding)
	}

	// Merging two purely local projects still succeeds.
	localMergeSrc, err := store.CreateProject(ctx, "local-merge-src")
	require.NoError(t, err)
	localMergeDst, err := store.CreateProject(ctx, "local-merge-dst")
	require.NoError(t, err)
	_, err = store.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: localMergeSrc.ID, TargetProjectID: localMergeDst.ID, Actor: "new-actor",
	})
	require.NoError(t, err)
}

func checkFullPathProofForOrdinaryLocalMoves(t *testing.T, store db.Storage) {
	ctx := t.Context()
	exec := store.(sqlExecer)

	// Multi-hop local move L1 -> L2 -> L3: EnableProjectFederation and
	// AdoptProjectIntoFederation accept it, while a plain join
	// (UpsertFederationBinding) refuses because raw snapshotless moves cannot
	// sync without an adoption baseline.
	for _, viaAdopt := range []bool{false, true} {
		suffix := "enable"
		if viaAdopt {
			suffix = "adopt"
		}
		l1, err := store.CreateProject(ctx, "chain-l1-"+suffix)
		require.NoError(t, err)
		l2, err := store.CreateProject(ctx, "chain-l2-"+suffix)
		require.NoError(t, err)
		l3, err := store.CreateProject(ctx, "chain-l3-"+suffix)
		require.NoError(t, err)
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: l1.ID, Title: "multi hop", Author: "new-actor"})
		require.NoError(t, err)
		moveLocally(t, store, issue, l1, l2)
		moveLocally(t, store, issue, l2, l3)

		// Plain join without baseline must refuse.
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: l3.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
			HubProjectID: 10, HubProjectUID: l3.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
		})
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.NotNil(t, refusal)
		require.True(t, refusal.UnclearMove)

		// Archived source projects still count as proof.
		_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: l1.ID, Actor: "new-actor", Force: true})
		require.NoError(t, err)

		if viaAdopt {
			hubUID, err := uid.New()
			require.NoError(t, err)
			_, err = store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
				ProjectID: l3.ID, HubURL: "https://hub.example", HubProjectID: 11,
				HubProjectUID: hubUID, ReplayHorizonEventID: 1, Actor: "new-actor",
			})
			require.NoError(t, err)
		} else {
			_, err = store.EnableProjectFederation(ctx, l3.ID, "new-actor")
			require.NoError(t, err)
		}
	}

	// Former instance UIDs (--new-instance restore) count as local origin via
	// former_instance_uid.<old>, while an unknown origin is refused.
	formerSrc, err := store.CreateProject(ctx, "former-origin-src")
	require.NoError(t, err)
	formerDst, err := store.CreateProject(ctx, "former-origin-dst")
	require.NoError(t, err)
	formerIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: formerSrc.ID, Title: "former instance", Author: "new-actor"})
	require.NoError(t, err)
	moveLocally(t, store, formerIssue, formerSrc, formerDst)
	oldOrigin, err := uid.New()
	require.NoError(t, err)
	_, err = exec.ExecContext(ctx, `UPDATE events SET origin_instance_uid=$1 WHERE issue_uid=$2`, oldOrigin, formerIssue.UID)
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, formerDst.ID, "new-actor")
	require.ErrorIs(t, err, db.ErrPrivateIssues, "unknown origin without former_instance_uid meta is refused")
	_, err = exec.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,'1')`, db.FormerInstanceUIDMetaPrefix+oldOrigin)
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, formerDst.ID, "new-actor")
	require.NoError(t, err, "recorded former_instance_uid proves local origin")

	// Purging the source project creates a gap in the path, so sharing refuses.
	purgedSrc, err := store.CreateProject(ctx, "purged-src")
	require.NoError(t, err)
	purgedDst, err := store.CreateProject(ctx, "purged-dst")
	require.NoError(t, err)
	gapIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: purgedSrc.ID, Title: "source purged", Author: "new-actor"})
	require.NoError(t, err)
	moveLocally(t, store, gapIssue, purgedSrc, purgedDst)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: purgedSrc.ID, Actor: "new-actor", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: purgedSrc.ID, Actor: "new-actor"})
	require.NoError(t, err)
	assertAllShareEntryPointsRefuse(t, store, purgedDst, gapIssue.UID)
}

// Reproduces the single-project export/restore case: S (left shared) -> L,
// L alone is exported and restored (S, issue.created, and the private mark are
// gone), and an older Kata moves the task from L -> P. Sharing either L or P
// must refuse.
func checkSingleProjectExportGapRefusesShare(t *testing.T, store db.Storage) {
	ctx := t.Context()
	exec := store.(sqlExecer)
	p := newPrivateIssue(t, store, "export-gap")
	dest, err := store.CreateProject(ctx, "export-gap-p")
	require.NoError(t, err)

	// Simulate restoring a single-project export of p.holder (L) alone: remove
	// S's project row, S's events, and the private mark so neither L nor P
	// shows any federation state.
	_, err = exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.PrivateIssuePrefix+p.issue.UID)
	require.NoError(t, err)
	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.shared.ID, Actor: "new-actor", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: p.shared.ID, Actor: "new-actor"})
	require.NoError(t, err)

	assertAllShareEntryPointsRefuse(t, store, p.holder, p.issue.UID)

	// Moving L -> P still leaves a missing creation/source gap, so sharing P
	// refuses on every entry point too.
	moveLocally(t, store, p.issue, p.holder, dest)
	assertAllShareEntryPointsRefuse(t, store, dest, p.issue.UID)

	// Moving the task out of P into a local safe project clears P for sharing.
	safe, err := store.CreateProject(ctx, "export-gap-safe")
	require.NoError(t, err)
	moveLocally(t, store, p.issue, dest, safe)
	_, err = store.EnableProjectFederation(ctx, dest.ID, "new-actor")
	require.NoError(t, err)
}

func assertAllShareEntryPointsRefuse(t *testing.T, store db.Storage, project db.Project, wantIssueUID string) {
	t.Helper()
	ctx := t.Context()
	hubUID, err := uid.New()
	require.NoError(t, err)
	checks := map[string]func() error{
		"enable": func() error {
			_, err := store.EnableProjectFederation(ctx, project.ID, "new-actor")
			return err
		},
		"adopt": func() error {
			_, err := store.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
				ProjectID: project.ID, HubURL: "https://hub.example", HubProjectID: 21,
				HubProjectUID: hubUID, ReplayHorizonEventID: 1, Actor: "new-actor",
			})
			return err
		},
		"join": func() error {
			_, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 21, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
			})
			return err
		},
		"preflight": func() error {
			_, err := store.LocallyMovedIssues(ctx, project.ID)
			return err
		},
	}
	for name, fn := range checks {
		err := fn()
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal, name)
		require.NotNil(t, refusal, name)
		require.True(t, refusal.UnclearMove, name)
		require.Len(t, refusal.Issues, 1, name)
		require.Equal(t, wantIssueUID, refusal.Issues[0].UID, name)
	}
}

// seedPreRuleMoveIntoLeftProject simulates a database upgraded from an older
// Kata that moved a local task into a disconnected shared project before moves
// into left projects were refused.
func seedPreRuleMoveIntoLeftProject(t *testing.T, store db.Storage, name string) (db.Project, db.Project, db.Issue) {
	t.Helper()
	ctx := t.Context()
	exec := store.(sqlExecer)
	left, err := store.CreateProject(ctx, "pre-rule-left-"+name)
	require.NoError(t, err)
	local, err := store.CreateProject(ctx, "pre-rule-local-"+name)
	require.NoError(t, err)
	bindRejoinSpokes(t, store, left)
	createHubIssue(t, store, left)
	_, err = store.LeaveFederationReplica(ctx, left.ID)
	require.NoError(t, err)

	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "pre-rule moved " + name, Body: "private body", Author: "new-actor"})
	require.NoError(t, err)
	// Move issue row into left and insert a snapshotless local issue.moved
	// event, matching what an older Kata wrote.
	_, err = exec.ExecContext(ctx, `UPDATE issues SET project_id=$1 WHERE id=$2`, left.ID, issue.ID)
	require.NoError(t, err)
	eventUID, err := uid.New()
	require.NoError(t, err)
	rawPayload, err := json.Marshal(map[string]any{
		"issue_uid":        issue.UID,
		"from_project_uid": local.UID,
		"from_short_id":    issue.ShortID,
		"to_project_uid":   left.UID,
		"to_short_id":      issue.ShortID,
	})
	require.NoError(t, err)
	now := time.Now().UTC().Format(db.EventTimestampFormat)
	_, err = exec.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,created_at,content_hash)
 VALUES($1,$2,$3,$4,$5,$6,'issue.moved','new-actor',$7,$8,0,$9,$10)`,
		eventUID, store.InstanceUID(), left.ID, left.Name, issue.ID, issue.UID, string(rawPayload), time.Now().UTC().UnixMilli(), now, strings.Repeat("a", 64))
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "new-actor", Body: "private follow-up"})
	require.NoError(t, err)
	updated, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	return left, local, updated
}

func rejoinLeft(t *testing.T, store db.Storage, project db.Project) error {
	t.Helper()
	_, err := store.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: project.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
	})
	return err
}

func checkRemediationHintsEndToEnd(t *testing.T, store db.Storage) {
	ctx := t.Context()

	t.Run("live movable task repaired by move", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "live-move")
		err := rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.NotNil(t, refusal)
		require.True(t, refusal.UnclearMove)
		require.False(t, refusal.HasDeleted)
		require.False(t, refusal.MoveBlocked)
		require.Contains(t, refusal.Hint(), "move it to a local project")

		// Execute the hinted move out to a local project.
		moveLocally(t, store, issue, left, local)
		require.NoError(t, rejoinLeft(t, store, left))
		for _, ev := range pendingPush(t, store, left) {
			require.NotEqual(t, issue.UID, db.EventIssueUID(ev.IssueUID), "moved task must not be pushed to hub")
		}
	})

	t.Run("live movable task repaired by purge", func(t *testing.T) {
		left, _, issue := seedPreRuleMoveIntoLeftProject(t, store, "live-purge")
		require.ErrorIs(t, rejoinLeft(t, store, left), db.ErrPrivateIssues)
		_, err := store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("deleted task repaired by restore and move", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "deleted-move")
		_, _, _, err := store.SoftDeleteIssue(ctx, issue.ID, "new-actor", "cleanup")
		require.NoError(t, err)

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.HasDeleted)
		require.False(t, refusal.MoveBlocked)
		require.Contains(t, refusal.Hint(), "restore deleted tasks")
		require.Contains(t, refusal.Hint(), "kata purge")

		// Moving directly fails while deleted; restoring first succeeds.
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: issue.ID, FromProjectID: left.ID, ToProjectID: local.ID,
			IfMatchRev: issue.Revision, Actor: "new-actor",
		})
		require.ErrorIs(t, err, db.ErrNotFound)

		_, _, _, err = store.RestoreIssue(ctx, issue.ID, "new-actor")
		require.NoError(t, err)
		moveLocally(t, store, issue, left, local)
		require.NoError(t, rejoinLeft(t, store, left))
		for _, ev := range pendingPush(t, store, left) {
			require.NotEqual(t, issue.UID, db.EventIssueUID(ev.IssueUID))
		}
	})

	t.Run("deleted task repaired by purge", func(t *testing.T) {
		left, _, issue := seedPreRuleMoveIntoLeftProject(t, store, "deleted-purge")
		_, _, _, err := store.SoftDeleteIssue(ctx, issue.ID, "new-actor", "cleanup")
		require.NoError(t, err)
		require.ErrorIs(t, rejoinLeft(t, store, left), db.ErrPrivateIssues)

		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("kept federation events block move and hint purge", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "kept-events")
		// Record a kept local event in left so CheckFederationKeptIssueMove blocks moves.
		other, otherEv, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: left.ID, Title: "kept local", Author: "old-actor"})
		require.NoError(t, err)
		_, err = store.(sqlExecer).ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,'local')`,
			db.FederationAcknowledgedEventPrefix+left.UID+"."+otherEv.UID)
		require.NoError(t, err)
		_ = other

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.MoveBlocked)
		require.NotContains(t, refusal.Hint(), "move it to a local project")
		require.Contains(t, refusal.Hint(), "kata purge")

		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: issue.ID, FromProjectID: left.ID, ToProjectID: local.ID,
			IfMatchRev: issue.Revision, Actor: "new-actor",
		})
		require.ErrorIs(t, err, db.ErrFederatedMoveUnsharedHistory)

		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("recurrence pinned task hints purge", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "recurrence")
		rec, _, err := store.CreateRecurrence(ctx, db.CreateRecurrenceIn{
			ProjectID: left.ID, Actor: "new-actor", Rule: "FREQ=WEEKLY",
			DTStart: "2026-10-12", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "repeat"},
		})
		require.NoError(t, err)
		_, err = store.(sqlExecer).ExecContext(ctx, `UPDATE issues SET recurrence_id=$1, occurrence_key='2026-10-12' WHERE id=$2`, rec.ID, issue.ID)
		require.NoError(t, err)

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.MoveBlocked)
		require.Contains(t, refusal.Hint(), "kata purge")

		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: issue.ID, FromProjectID: left.ID, ToProjectID: local.ID,
			IfMatchRev: issue.Revision, Actor: "new-actor",
		})
		var pinned *db.RecurrencePinnedError
		require.ErrorAs(t, err, &pinned)

		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("native recurring cron parent hints purge", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "cron-parent")
		_, _, err := store.PutCronJob(ctx, db.PutCronJob{
			ProjectID: left.ID, Name: "parent-cron", Actor: "new-actor",
			Definition: cron.JobDefinition{
				Version: 1, Kind: "job", Enabled: true,
				Trigger: cron.Trigger{Kind: "interval", IntervalSeconds: 3600},
				Action:  cron.Action{Kind: "notify", Recipient: "current-owner-or-author"},
				Issue:   &cron.IssuePolicy{Kind: "per-run", ParentUID: issue.UID, Title: "Recurring child"},
				Overlap: "allow", Catchup: "latest",
			},
		})
		require.NoError(t, err)

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.MoveBlocked)
		require.Contains(t, refusal.Hint(), "kata purge")

		cur, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID: cur.ID, FromProjectID: left.ID, ToProjectID: local.ID,
			IfMatchRev: cur.Revision, Actor: "new-actor",
		})
		var cronPinned *db.NativeRecurringParentPinnedError
		require.ErrorAs(t, err, &cronPinned)

		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("external root binding hints disconnect first", func(t *testing.T) {
		left, _, issue := seedPreRuleMoveIntoLeftProject(t, store, "ext-root")
		binding, _, err := store.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
			ProjectID: left.ID, IssueID: issue.ID, ConnectorInstance: "notes",
			ExternalRootKey: "root-key-remediation", ExternalAccountKey: "acct-key",
			Actor: "new-actor", ReceiveCommentsAfter: time.Now().UTC(),
		})
		require.NoError(t, err)

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.MoveBlocked)
		require.True(t, refusal.ExternalRootOwned)
		require.Contains(t, refusal.Hint(), "disconnect the external sync binding first")

		// Purging is blocked while the external root binding is active.
		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.Error(t, err)

		// Following the hint: unbind external root, then purge, then retry.
		_, _, err = store.UnbindExternalRootBinding(ctx, db.ExternalRootActionParams{BindingID: binding.ID, Actor: "new-actor"})
		require.NoError(t, err)
		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})

	t.Run("already departed pre-rule move hints purge", func(t *testing.T) {
		left, local, issue := seedPreRuleMoveIntoLeftProject(t, store, "departed-legacy")
		// Simulate an older Kata moving the task back out without retiring
		// the snapshotless move event in left.
		_, err := store.(sqlExecer).ExecContext(ctx, `UPDATE issues SET project_id=$1 WHERE id=$2`, local.ID, issue.ID)
		require.NoError(t, err)

		err = rejoinLeft(t, store, left)
		var refusal *db.PrivateIssuesError
		require.ErrorAs(t, err, &refusal)
		require.True(t, refusal.MoveBlocked)
		require.Contains(t, refusal.Hint(), "kata purge")

		_, err = store.PurgeIssue(ctx, issue.ID, "new-actor", nil)
		require.NoError(t, err)
		require.NoError(t, rejoinLeft(t, store, left))
	})
}
