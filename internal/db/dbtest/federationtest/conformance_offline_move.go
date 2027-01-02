package federationtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func checkOfflineMoveMarkers(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	t.Run("local into disconnected shared warns refuses and repairs", func(t *testing.T) {
		checkOfflineMoveLocalIntoShared(t, store)
	})
	t.Run("disconnected shared to disconnected shared warns refuses and repairs", func(t *testing.T) {
		checkOfflineMoveSharedToShared(t, store)
	})
	t.Run("chained move leaves no pending comments in visited projects", func(t *testing.T) {
		checkOfflineMoveChained(t, store)
	})
	t.Run("repeated detour keeps destination blocked after source reconnects", func(t *testing.T) {
		checkOfflineMoveRepeatedDetour(t, store)
	})
	t.Run("source purge keeps destination blocked until task moves out", func(t *testing.T) {
		checkOfflineMoveSourcePurge(t, store)
	})
	t.Run("scoped backup or purged source after online move refuses marked and unmarked", func(t *testing.T) {
		checkOfflineMoveAfterOnlineMoveAndPurgeOrScopedRestore(t, store, backend)
	})
	t.Run("new-instance restore preserves post-return comment edit on legacy unmarked return", func(t *testing.T) {
		checkOfflineMoveNewInstanceUnmarkedReturnCommentEdit(t, store, backend)
	})
	t.Run("second reconnect succeeds after online move and offline detour back", func(t *testing.T) {
		checkOfflineMoveSecondReconnectAfterDetour(t, store)
	})
	return nil
}

func requireOfflineMoveRefusal(t *testing.T, err error, issueUID string) *db.PrivateIssuesError {
	t.Helper()
	refusal, ok := errorsAsPrivateIssues(err)
	require.True(t, ok, "expected *db.PrivateIssuesError, got %v", err)
	require.True(t, refusal.OfflineMove, "expected OfflineMove refusal, got %+v", refusal)
	require.NotEmpty(t, refusal.Issues)
	found := false
	for _, issue := range refusal.Issues {
		if issue.UID == issueUID {
			found = true
			break
		}
	}
	require.True(t, found, "refusal should name issue %s: %+v", issueUID, refusal.Issues)
	return refusal
}

func errorsAsPrivateIssues(err error) (*db.PrivateIssuesError, bool) {
	if err == nil {
		return nil, false
	}
	type unwrapper interface{ Unwrap() error }
	for cur := err; cur != nil; {
		if pe, ok := cur.(*db.PrivateIssuesError); ok {
			return pe, true
		}
		u, ok := cur.(unwrapper)
		if !ok {
			return nil, false
		}
		cur = u.Unwrap()
	}
	return nil, false
}

func checkOfflineMoveLocalIntoShared(t *testing.T, store db.Storage) {
	ctx := t.Context()
	shared, err := store.CreateProject(ctx, "offline-local-shared")
	require.NoError(t, err)
	local, err := store.CreateProject(ctx, "offline-local-private")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, shared)
	last, err := store.MaxEventID(ctx)
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, shared.ID, last, nil))
	_, err = store.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)

	task, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, Title: "Private task", Author: "new-actor"})
	require.NoError(t, err)
	preview, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: task.ID, FromProjectID: local.ID, ToProjectID: shared.ID, IfMatchRev: task.Revision, Actor: "new-actor", DryRun: true,
	})
	require.NoError(t, err)
	require.Len(t, preview.Warnings, 1)
	require.Contains(t, preview.Warnings[0], shared.Name)

	moved, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: task.ID, FromProjectID: local.ID, ToProjectID: shared.ID, IfMatchRev: task.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	require.Equal(t, preview.Warnings, moved.Warnings)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.Issue.ID, Author: "new-actor", Body: "comment while visiting"})
	require.NoError(t, err)

	_, err = store.LocallyMovedIssues(ctx, shared.ID)
	refusal := requireOfflineMoveRefusal(t, err, task.UID)
	require.Equal(t, []string{local.Name}, refusal.Homes)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: shared.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 1, HubProjectUID: shared.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
	})
	_ = requireOfflineMoveRefusal(t, err, task.UID)

	// Repair by moving the task back to local.
	back, err := store.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: moved.Issue.ID, FromProjectID: shared.ID, ToProjectID: local.ID, IfMatchRev: moved.Issue.Revision, Actor: "new-actor",
	})
	require.NoError(t, err)
	require.Empty(t, back.Warnings)

	_, err = store.LocallyMovedIssues(ctx, shared.ID)
	require.NoError(t, err)
	bindRejoinSpokes(t, store, shared)
	require.Empty(t, pendingPush(t, store, shared), "offline move and visiting comment must stay off the hub")

	comments, err := store.CommentsByIssue(ctx, back.Issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "comment while visiting", comments[0].Body)
}

func checkOfflineMoveSharedToShared(t *testing.T, store db.Storage) {
	ctx := t.Context()
	src, err := store.CreateProject(ctx, "offline-s2s-src")
	require.NoError(t, err)
	dst, err := store.CreateProject(ctx, "offline-s2s-dst")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, src, dst)
	task := createHubIssue(t, store, src)
	for _, p := range []db.Project{src, dst} {
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, p.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}

	moved := moveLocally(t, store, task, src, dst)
	require.Len(t, moved.Warnings, 1)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.Issue.ID, Author: "new-actor", Body: "comment in dst"})
	require.NoError(t, err)

	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: dst.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 2, HubProjectUID: dst.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
	})
	require.ErrorIs(t, err, db.ErrPrivateIssues)

	// Returning to src emits no warning, carries the comment back, and unblocks both.
	returned := moveLocally(t, store, moved.Issue, dst, src)
	require.Empty(t, returned.Warnings)
	bindRejoinSpokes(t, store, src, dst)
	require.Empty(t, pendingPush(t, store, dst))
	srcPending := pendingPush(t, store, src)
	require.Len(t, srcPending, 1)
	require.Equal(t, "issue.commented", srcPending[0].Type)
	require.Contains(t, srcPending[0].Payload, "comment in dst")
}

func checkOfflineMoveChained(t *testing.T, store db.Storage) {
	ctx := t.Context()
	localA, err := store.CreateProject(ctx, "offline-chain-a")
	require.NoError(t, err)
	sharedB, err := store.CreateProject(ctx, "offline-chain-b")
	require.NoError(t, err)
	sharedC, err := store.CreateProject(ctx, "offline-chain-c")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, sharedB, sharedC)
	for _, p := range []db.Project{sharedB, sharedC} {
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, p.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}

	task, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: localA.ID, Title: "Chained", Author: "new-actor"})
	require.NoError(t, err)
	inB := moveLocally(t, store, task, localA, sharedB)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inB.Issue.ID, Author: "new-actor", Body: "comment in B"})
	require.NoError(t, err)
	inC := moveLocally(t, store, inB.Issue, sharedB, sharedC)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inC.Issue.ID, Author: "new-actor", Body: "comment in C"})
	require.NoError(t, err)

	// Hint on C remembers original home A, not intermediate B.
	_, err = store.LocallyMovedIssues(ctx, sharedC.ID)
	refusal := requireOfflineMoveRefusal(t, err, task.UID)
	require.Equal(t, []string{localA.Name}, refusal.Homes)

	back := moveLocally(t, store, inC.Issue, sharedC, localA)
	bindRejoinSpokes(t, store, sharedB, sharedC)
	require.Empty(t, pendingPush(t, store, sharedB), "B must not push visiting move or comment")
	require.Empty(t, pendingPush(t, store, sharedC), "C must not push visiting move or comment")

	comments, err := store.CommentsByIssue(ctx, back.Issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
}

func checkOfflineMoveRepeatedDetour(t *testing.T, store db.Storage) {
	ctx := t.Context()
	projA, err := store.CreateProject(ctx, "offline-rep-a")
	require.NoError(t, err)
	projC, err := store.CreateProject(ctx, "offline-rep-c")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, projA, projC)
	task := createHubIssue(t, store, projA)
	for _, p := range []db.Project{projA, projC} {
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, p.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}

	inC1 := moveLocally(t, store, task, projA, projC)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inC1.Issue.ID, Author: "new-actor", Body: "private note"})
	require.NoError(t, err)
	inA := moveLocally(t, store, inC1.Issue, projC, projA)
	_ = moveLocally(t, store, inA.Issue, projA, projC)

	// Reconnecting A first must NOT clear C's offline-move marker.
	bindRejoinSpokes(t, store, projA)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: projC.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 2, HubProjectUID: projC.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
	})
	require.ErrorIs(t, err, db.ErrPrivateIssues, "C must still refuse reconnect after A reconnects")
}

func checkOfflineMoveSourcePurge(t *testing.T, store db.Storage) {
	ctx := t.Context()
	projA, err := store.CreateProject(ctx, "offline-purge-a")
	require.NoError(t, err)
	projC, err := store.CreateProject(ctx, "offline-purge-c")
	require.NoError(t, err)
	rescue, err := store.CreateProject(ctx, "offline-purge-rescue")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, projA, projC)
	task := createHubIssue(t, store, projA)
	for _, p := range []db.Project{projA, projC} {
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, p.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}

	inC := moveLocally(t, store, task, projA, projC)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: inC.Issue.ID, Author: "new-actor", Body: "must stay private"})
	require.NoError(t, err)

	_, _, err = store.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: projA.ID, Actor: "new-actor", Force: true})
	require.NoError(t, err)
	_, err = store.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: projA.ID, Actor: "new-actor"})
	require.NoError(t, err)

	// Purging A must NOT unblock C.
	_, err = store.LocallyMovedIssues(ctx, projC.ID)
	refusal := requireOfflineMoveRefusal(t, err, task.UID)
	require.Empty(t, refusal.Homes)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: projC.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
		HubProjectID: 2, HubProjectUID: projC.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
	})
	_ = requireOfflineMoveRefusal(t, err, task.UID)

	// Moving the task out of C to another local project repairs C.
	_ = moveLocally(t, store, inC.Issue, projC, rescue)
	bindRejoinSpokes(t, store, projC)
	require.Empty(t, pendingPush(t, store, projC))
}

// Round 9 Case 1: Online move C -> A, disconnect both, offline move A -> C with
// a private comment, then either purge A or strip the marker to emulate a
// pre-marker C-only backup containing C's historical creation/snapshot. Both
// preflight and reconnect must refuse so the private comment never reaches C's hub.
func checkOfflineMoveAfterOnlineMoveAndPurgeOrScopedRestore(t *testing.T, _ db.Storage, backend dbtest.Backend) {
	for _, legacyUnmarked := range []bool{false, true} {
		name := "durable-marker"
		if legacyUnmarked {
			name = "legacy-unmarked"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := backend.Open(t)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			projA, err := s.CreateProject(ctx, "r9c1-a")
			require.NoError(t, err)
			projC, err := s.CreateProject(ctx, "r9c1-c")
			require.NoError(t, err)
			bindRejoinSpokes(t, s, projA, projC)
			task := createHubIssue(t, s, projC)
			// Online move C -> A (carries snapshot because C is bound).
			movedOnline := moveLocally(t, s, task, projC, projA)
			for _, p := range []db.Project{projA, projC} {
				last, err := s.MaxEventID(ctx)
				require.NoError(t, err)
				require.NoError(t, s.AcknowledgeFederationPush(ctx, p.ID, last, nil))
				_, err = s.LeaveFederationReplica(ctx, p.ID)
				require.NoError(t, err)
			}
			// Offline move A -> C and write private comment in C.
			inC := moveLocally(t, s, movedOnline.Issue, projA, projC)
			_, _, err = s.CreateComment(ctx, db.CreateCommentParams{
				IssueID: inC.Issue.ID, Author: "new-actor", Body: "secret offline comment",
			})
			require.NoError(t, err)
			// Purge A locally (destroying A's online C -> A move history).
			_, _, err = s.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: projA.ID, Actor: "new-actor", Force: true})
			require.NoError(t, err)
			_, err = s.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: projA.ID, Actor: "new-actor"})
			require.NoError(t, err)

			if legacyUnmarked {
				// Simulate a pre-marker C-only backup produced by origin/main:
				// no OfflineMovePrefix marker, no PrivateIssuePrefix, no held cursor.
				exec := s.(interface {
					ExecContext(context.Context, string, ...any) (sql.Result, error)
				})
				_, err = exec.ExecContext(ctx, `DELETE FROM meta WHERE key IN ($1,$2,$3)`,
					db.OfflineMoveMetaKey(projC.UID, task.UID),
					db.PrivateIssuePrefix+task.UID,
					db.FederationHeldCursorPrefix+projC.UID)
				require.NoError(t, err)
			}

			_, err = s.LocallyMovedIssues(ctx, projC.ID)
			_ = requireOfflineMoveRefusal(t, err, task.UID)
			_, err = s.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID: projC.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example",
				HubProjectID: 2, HubProjectUID: projC.UID, Actor: "new-actor", Enabled: true, PushEnabled: true,
			})
			_ = requireOfflineMoveRefusal(t, err, task.UID)
		})
	}
}

// Round 9 Case 2: Pre-marker unmarked return A -> B -> A with a comment written
// while away and edited AFTER returning, exported and restored with
// --new-instance before reconnecting. Reconnect must queue BOTH the comment and
// its post-return edit under the new instance origin in chronological order.
func checkOfflineMoveNewInstanceUnmarkedReturnCommentEdit(t *testing.T, _ db.Storage, backend dbtest.Backend) {
	ctx := t.Context()
	source := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	shared, err := source.CreateProject(ctx, "r9c2-shared")
	require.NoError(t, err)
	local, err := source.CreateProject(ctx, "r9c2-local")
	require.NoError(t, err)
	bindRejoinSpokes(t, source, shared)
	task := createHubIssue(t, source, shared)
	last, err := source.MaxEventID(ctx)
	require.NoError(t, err)
	require.NoError(t, source.AcknowledgeFederationPush(ctx, shared.ID, last, nil))
	_, err = source.LeaveFederationReplica(ctx, shared.ID)
	require.NoError(t, err)

	exec := source.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	away := moveLocally(t, source, task, shared, local)
	// Reproduce a pre-mark database: strip private mark, comment in local, hide
	// held cursor during return move so comment stays in local with ID < return.
	_, err = exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.PrivateIssuePrefix+task.UID)
	require.NoError(t, err)
	comment, _, err := source.CreateComment(ctx, db.CreateCommentParams{
		IssueID: away.Issue.ID, Author: "new-actor", Body: "original away text",
	})
	require.NoError(t, err)
	var savedHeld string
	require.NoError(t, exec.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=$1`, db.FederationHeldCursorPrefix+shared.UID).Scan(&savedHeld))
	_, err = exec.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, db.FederationHeldCursorPrefix+shared.UID)
	require.NoError(t, err)
	back := moveLocally(t, source, away.Issue, local, shared)
	_, err = exec.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES($1,$2)`, db.FederationHeldCursorPrefix+shared.UID, savedHeld)
	require.NoError(t, err)

	// Edit the comment AFTER returning to shared, before export.
	_, _, _, err = source.EditComment(ctx, db.EditCommentParams{
		IssueID: back.Issue.ID, CommentUID: comment.UID, Body: "corrected after return", Actor: "new-actor",
	})
	require.NoError(t, err)
	_ = back

	// Export and replay into a fresh backend store with NewInstance: true.
	var records []db.ImportRecord
	for row, err := range source.ExportMeta(ctx) {
		require.NoError(t, err)
		records = append(records, &row)
	}
	for row, err := range source.ExportProjects(ctx, db.ExportFilter{IncludeDeleted: true}) {
		require.NoError(t, err)
		records = append(records, &row)
	}
	for row, err := range source.ExportIssues(ctx, db.ExportFilter{IncludeDeleted: true}) {
		require.NoError(t, err)
		records = append(records, &row)
	}
	for row, err := range source.ExportComments(ctx, db.ExportFilter{IncludeDeleted: true}) {
		require.NoError(t, err)
		records = append(records, &row)
	}
	for row, err := range source.ExportEvents(ctx, db.ExportFilter{IncludeDeleted: true}) {
		require.NoError(t, err)
		records = append(records, &row)
	}
	restored := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportReplay(ctx, records, db.ImportOptions{NewInstance: true}))

	restoredShared, err := restored.ProjectByUID(ctx, shared.UID)
	require.NoError(t, err)
	bindRejoinSpokes(t, restored, restoredShared)
	pending := pendingPush(t, restored, restoredShared)
	require.Len(t, pending, 2, "both the away comment and its post-return edit must queue under the new instance origin")
	require.Equal(t, "issue.commented", pending[0].Type)
	require.Contains(t, pending[0].Payload, "original away text")
	require.Equal(t, "issue.comment_edited", pending[1].Type)
	require.Contains(t, pending[1].Payload, "corrected after return")
	require.Equal(t, restored.InstanceUID(), pending[0].OriginInstanceUID)
	require.Equal(t, restored.InstanceUID(), pending[1].OriginInstanceUID)
	for _, ev := range pending {
		_, _, err := db.ValidateRemoteEventContentHash(db.RemoteEventFromStored(ev))
		require.NoError(t, err)
	}
}

// Round 9 Case 3: Online C -> A, disconnect both, offline A -> C -> A,
// reconnect both, push unrelated work in C, then disconnect and reconnect C a
// second time (and A too). Neither project may report a false private issue.
func checkOfflineMoveSecondReconnectAfterDetour(t *testing.T, store db.Storage) {
	ctx := t.Context()
	projA, err := store.CreateProject(ctx, "r9c3-a")
	require.NoError(t, err)
	projC, err := store.CreateProject(ctx, "r9c3-c")
	require.NoError(t, err)
	bindRejoinSpokes(t, store, projA, projC)
	task := createHubIssue(t, store, projC)
	movedOnline := moveLocally(t, store, task, projC, projA)
	for _, p := range []db.Project{projA, projC} {
		last, err := store.MaxEventID(ctx)
		require.NoError(t, err)
		require.NoError(t, store.AcknowledgeFederationPush(ctx, p.ID, last, nil))
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}

	// Offline A -> C -> A detour.
	inC := moveLocally(t, store, movedOnline.Issue, projA, projC)
	_ = moveLocally(t, store, inC.Issue, projC, projA)

	// First reconnect of both projects.
	bindRejoinSpokes(t, store, projA, projC)
	require.Empty(t, pendingPush(t, store, projC))

	// Push unrelated C work so C's push cursor advances past the detour.
	_, unrelatedEv, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: projC.ID, Title: "unrelated C work", Author: "new-actor",
	})
	require.NoError(t, err)
	require.NoError(t, store.AcknowledgeFederationPush(ctx, projC.ID, unrelatedEv.ID, nil))

	// Disconnect and reconnect C a second time while A is connected.
	_, err = store.LeaveFederationReplica(ctx, projC.ID)
	require.NoError(t, err)
	moved, err := store.LocallyMovedIssues(ctx, projC.ID)
	require.NoError(t, err)
	require.Empty(t, moved, "C must not falsely claim A holds its private task")
	bindRejoinSpokes(t, store, projC)

	// Also verify when A is disconnected during C's second reconnect: C must not
	// create a false private-issue mark that would block A from reconnecting.
	for _, p := range []db.Project{projA, projC} {
		_, err = store.LeaveFederationReplica(ctx, p.ID)
		require.NoError(t, err)
	}
	bindRejoinSpokes(t, store, projC)
	bindRejoinSpokes(t, store, projA)
}
