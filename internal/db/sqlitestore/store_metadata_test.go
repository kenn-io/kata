package sqlitestore_test

import (
	"encoding/json/jsontext"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestPatchIssueMetadata_HappyPath(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	res, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Equal(t, iss.Revision+1, res.NewRevision)
	assert.Contains(t, string(res.Issue.Metadata), `"scheduled_on":"2026-05-20"`)
	assert.NotZero(t, res.Event.ID)
	assert.Equal(t, "issue.metadata_updated", res.Event.Type)
}

func TestPatchIssueMetadata_StaleRevisionReturns409(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	_, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(int64(99)), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	require.Error(t, err)
	var conflict *db.RevisionConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, iss.Revision, conflict.CurrentRevision)
}

func TestPatchIssueMetadata_ArchivedProjectRejected(t *testing.T) {
	t.Parallel()
	d, ctx, project, iss := setupTestIssue(t)

	_, _, err := d.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID, Actor: "tester", Force: true,
	})
	require.NoError(t, err)

	var eventsBefore int
	require.NoError(t, d.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events`).Scan(&eventsBefore))

	_, err = d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	assert.ErrorIs(t, err, db.ErrNotFound)

	var storedMetadata string
	var storedRevision int64
	require.NoError(t, d.QueryRowContext(t.Context(), `SELECT metadata, revision FROM issues WHERE id = ?`, iss.ID).Scan(&storedMetadata, &storedRevision))
	assert.JSONEq(t, string(iss.Metadata), storedMetadata)
	assert.Equal(t, iss.Revision, storedRevision)

	var eventsAfter int
	require.NoError(t, d.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events`).Scan(&eventsAfter))
	assert.Equal(t, eventsBefore, eventsAfter)
}

func TestPatchIssueMetadata_ValueGuardRejectsStaleValueWithoutMutation(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	seed, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"deck.rank": jsontext.Value(`"current"`),
		},
	})
	require.NoError(t, err)

	_, err = d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"deck.rank": jsontext.Value(`"replacement"`),
		},
		Guard: &db.MetadataPatchGuard{
			Key:     "deck.rank",
			IfValue: jsontext.Value(`"stale"`),
		},
	})
	var conflict *db.MetadataGuardConflictError
	require.ErrorAs(t, err, &conflict)
	assert.Equal(t, "deck.rank", conflict.Key)

	stored, err := d.IssueByID(ctx, iss.ID)
	require.NoError(t, err)
	assert.Equal(t, seed.NewRevision, stored.Revision)
	assert.JSONEq(t, `{"deck.rank":"current"}`, string(stored.Metadata))
}

func TestPatchIssueMetadata_AbsentGuardIsCheckedInsideMutation(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	first, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"deck.rank": jsontext.Value(`"first"`),
		},
		Guard: &db.MetadataPatchGuard{Key: "deck.rank", IfAbsent: true},
	})
	require.NoError(t, err)
	assert.True(t, first.Changed)

	_, err = d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"deck.rank": jsontext.Value(`"second"`),
		},
		Guard: &db.MetadataPatchGuard{Key: "deck.rank", IfAbsent: true},
	})
	var conflict *db.MetadataGuardConflictError
	require.ErrorAs(t, err, &conflict)

	stored, err := d.IssueByID(ctx, iss.ID)
	require.NoError(t, err)
	assert.Equal(t, first.NewRevision, stored.Revision)
	assert.JSONEq(t, `{"deck.rank":"first"}`, string(stored.Metadata))
}

func TestPatchIssueMetadata_EmptyDiffNoEvent(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	// First patch sets the key (revision bumps).
	res1, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	require.NoError(t, err)
	require.True(t, res1.Changed)

	// Re-applying the same value is a no-op.
	res2, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(res1.NewRevision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	require.NoError(t, err)
	assert.False(t, res2.Changed)
	assert.Zero(t, res2.Event.ID, "no-op patch must not emit an event")
	assert.Equal(t, res1.NewRevision, res2.NewRevision, "revision unchanged on no-op")

	// Verify no second issue.metadata_updated event in the events table.
	var n int
	require.NoError(t, d.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM events WHERE type='issue.metadata_updated' AND issue_id = ?
	`, iss.ID).Scan(&n))
	assert.Equal(t, 1, n, "no-op patch must not append another event row")
}

func TestPatchIssueMetadata_InvalidKeyValueRejected(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	_, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`123`), // reserved key, wrong JSON type
		},
	})
	require.Error(t, err)
}

// TestPatchIssueMetadata_UnknownKeyAccepted: keys outside the reserved set
// are accepted opaquely and persist into the metadata blob.
func TestPatchIssueMetadata_UnknownKeyAccepted(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	res, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"definitely_not_a_key": jsontext.Value(`"yellow"`),
		},
	})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, string(res.Issue.Metadata), `"definitely_not_a_key":"yellow"`)
}

func TestPatchProjectMetadata_HappyPath(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p, err := d.CreateProject(ctx, "p")
	require.NoError(t, err)

	res, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: p.ID, IfMatchRev: new(p.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"Personal"`),
		},
	})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Equal(t, p.Revision+1, res.NewRevision)
	assert.Contains(t, string(res.Project.Metadata), `"area":"Personal"`)
	assert.NotZero(t, res.Event.ID)
	assert.Equal(t, "project.metadata_updated", res.Event.Type)
}

func TestPatchProjectMetadata_StaleRevisionReturns409(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p, _ := d.CreateProject(ctx, "p")
	_, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: p.ID, IfMatchRev: new(int64(99)), Actor: "tester",
		Patch: map[string]jsontext.Value{"area": jsontext.Value(`"X"`)},
	})
	var conflict *db.RevisionConflictError
	require.ErrorAs(t, err, &conflict)
}

// TestPatchProjectMetadata_UnknownKeyAccepted: project metadata accepts
// unknown keys opaquely, matching the issue side.
func TestPatchProjectMetadata_UnknownKeyAccepted(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p, _ := d.CreateProject(ctx, "p")
	res, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: p.ID, IfMatchRev: new(p.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{"definitely_not_a_key": jsontext.Value(`"yellow"`)},
	})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, string(res.Project.Metadata), `"definitely_not_a_key":"yellow"`)
}

func TestPatchProjectMetadata_EmptyDiffNoEvent(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p, _ := d.CreateProject(ctx, "p")

	res1, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: p.ID, IfMatchRev: new(p.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{"area": jsontext.Value(`"X"`)},
	})
	require.NoError(t, err)

	res2, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: p.ID, IfMatchRev: new(res1.NewRevision), Actor: "tester",
		Patch: map[string]jsontext.Value{"area": jsontext.Value(`"X"`)},
	})
	require.NoError(t, err)
	assert.False(t, res2.Changed)
	assert.Zero(t, res2.Event.ID)
	assert.Equal(t, res1.NewRevision, res2.NewRevision)
}

func TestDesignateInboxProject_RollsBackWhenAssignmentFails(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	previous, err := d.CreateProject(ctx, "previous-inbox")
	require.NoError(t, err)
	target, err := d.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	_, err = d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: previous.ID,
		Actor:     "user-a",
		Patch:     map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
	})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `
		CREATE TRIGGER fail_inbox_assignment
		BEFORE UPDATE OF value ON meta
		WHEN NEW.key = '`+db.MetaKeyInboxProjectUID+`' AND NEW.value = '`+target.UID+`'
		BEGIN
			SELECT RAISE(FAIL, 'injected inbox assignment failure');
		END`)
	require.NoError(t, err)

	_, err = d.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{
		ProjectID: target.ID,
		Actor:     "user-a",
	})
	require.ErrorContains(t, err, "injected inbox assignment failure")

	previous, err = d.ProjectByID(ctx, previous.ID)
	require.NoError(t, err)
	target, err = d.ProjectByID(ctx, target.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"role":"inbox"}`, string(previous.Metadata))
	assert.JSONEq(t, `{}`, string(target.Metadata))
}

func TestLegacyDualInboxRequiresExplicitDesignation(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	personal, err := d.CreateProject(ctx, "personal")
	require.NoError(t, err)
	shared, err := d.CreateProject(ctx, "shared")
	require.NoError(t, err)
	_, _, err = d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: personal.ID, Title: "personal task", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: shared.ID, Title: "shared task", Author: "tester"})
	require.NoError(t, err)

	// Simulate a pre-upgrade database that had two legacy role:"inbox" rows
	// and no meta[inbox_project_uid] entry yet.
	_, err = d.ExecContext(ctx, `UPDATE projects SET metadata = '{"role":"inbox"}' WHERE id IN (?, ?)`, personal.ID, shared.ID)
	require.NoError(t, err)

	gotPersonal, err := d.ProjectByID(ctx, personal.ID)
	require.NoError(t, err)
	gotShared, err := d.ProjectByID(ctx, shared.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(gotPersonal.Metadata))
	assert.JSONEq(t, `{}`, string(gotShared.Metadata))

	snap, err := d.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
	require.NoError(t, err)
	assert.Empty(t, snap.Issues, "ambiguous legacy Inboxes must not guess a project")

	// Archiving and purging one legacy Inbox must not silently promote the other.
	_, _, err = d.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: personal.ID, Force: true, Actor: "tester"})
	require.NoError(t, err)
	_, err = d.PurgeProject(ctx, db.PurgeProjectParams{ProjectID: personal.ID, Actor: "tester"})
	require.NoError(t, err)
	gotShared, err = d.ProjectByID(ctx, shared.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(gotShared.Metadata))

	// Explicit designation restores a single local Inbox.
	designated, err := d.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: shared.ID, Actor: "tester"})
	require.NoError(t, err)
	assert.True(t, designated.Changed)
	assert.Len(t, designated.Events, 1, "already-inactive legacy row must not emit a phantom clear event")
	assert.JSONEq(t, `{"role":"inbox"}`, string(designated.Project.Metadata))
	snap, err = d.ReadUISnapshot(ctx, db.UISnapshotQuery{View: "inbox"})
	require.NoError(t, err)
	require.Len(t, snap.Issues, 1)
	assert.Equal(t, "shared task", snap.Issues[0].Title)
}

func TestConcurrentListProjectsWithInboxDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p1, err := d.CreateProject(ctx, "p1")
	require.NoError(t, err)
	_, err = d.CreateProject(ctx, "p2")
	require.NoError(t, err)
	_, err = d.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: p1.ID, Actor: "tester"})
	require.NoError(t, err)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			ps, err := d.ListProjects(ctx)
			if err != nil {
				errs <- err
				return
			}
			if len(ps) != 2 {
				errs <- assert.AnError
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestPatchProjectMetadata_DirectInboxReassignmentAuthAndAudit(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	hidden, err := d.CreateProject(ctx, "hidden-inbox")
	require.NoError(t, err)
	visible, err := d.CreateProject(ctx, "visible-project")
	require.NoError(t, err)
	initialDes, err := d.DesignateInboxProject(ctx, db.DesignateInboxProjectIn{ProjectID: hidden.ID, Actor: "owner"})
	require.NoError(t, err)
	require.Len(t, initialDes.Events, 1)
	afterInitialID := initialDes.Events[0].ID
	hiddenBefore, err := d.ProjectByID(ctx, hidden.ID)
	require.NoError(t, err)

	restricted := db.WithAuthorizedProjects(ctx, []string{visible.UID})
	_, err = d.PatchProjectMetadata(restricted, db.PatchProjectMetadataIn{
		ProjectID: visible.ID, Actor: "member",
		Patch: map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
	})
	require.ErrorIs(t, err, db.ErrNotFound, "restricted caller must not displace hidden Inbox via direct PatchProjectMetadata")
	_, err = d.PatchProjectMetadata(restricted, db.PatchProjectMetadataIn{
		ProjectID: hidden.ID, Actor: "member",
		Patch: map[string]jsontext.Value{"role": jsontext.Value("null")},
	})
	require.ErrorIs(t, err, db.ErrNotFound, "restricted caller must not clear hidden Inbox")

	// Authorized reassignment via PatchProjectMetadata advances hidden's revision and emits its clear event.
	_, err = d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: visible.ID, Actor: "owner",
		Patch: map[string]jsontext.Value{"role": jsontext.Value(`"inbox"`)},
	})
	require.NoError(t, err)
	hiddenAfter, err := d.ProjectByID(ctx, hidden.ID)
	require.NoError(t, err)
	assert.Equal(t, hiddenBefore.Revision+1, hiddenAfter.Revision)
	assert.JSONEq(t, `{}`, string(hiddenAfter.Metadata))
	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hidden.ID, AfterID: afterInitialID, Limit: 20})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, db.ProjectInboxUpdatedEventType, events[0].Type)
	assert.JSONEq(t, fmt.Sprintf(`{"diff":{"role":{"from":"inbox","to":null}},"revision_new":%d}`, hiddenAfter.Revision), events[0].Payload)
}

func TestMergeIntoLegacyInboxPreservesSourceRole(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	src, err := d.CreateProject(ctx, "archive-src")
	require.NoError(t, err)
	dst, err := d.CreateProject(ctx, "legacy-inbox-dst")
	require.NoError(t, err)
	_, err = d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: src.ID, Actor: "tester",
		Patch: map[string]jsontext.Value{"role": jsontext.Value(`"archive"`)},
	})
	require.NoError(t, err)
	// Seed target as a pre-upgrade legacy Inbox without meta[inbox_project_uid].
	_, err = d.ExecContext(ctx, `UPDATE projects SET metadata = '{"role":"inbox"}' WHERE id = ?`, dst.ID)
	require.NoError(t, err)

	merged, err := d.MergeProjects(ctx, db.MergeProjectsParams{
		SourceProjectID: src.ID, TargetProjectID: dst.ID, Actor: "tester",
	})
	require.NoError(t, err)
	require.NotNil(t, merged.MetadataEvent)
	assert.JSONEq(t, `{"role":"inbox"}`, string(merged.Target.Metadata))

	// Clearing local Inbox reveals the copied shared role:"archive".
	cleared, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID: dst.ID, Actor: "tester",
		Patch: map[string]jsontext.Value{"role": jsontext.Value("null")},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"role":"archive"}`, string(cleared.Project.Metadata))
}

func TestPatchIssueMetadata_ClearKeyWithNull(t *testing.T) {
	t.Parallel()
	d, ctx, _, iss := setupTestIssue(t)

	// Set a key first.
	res1, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(iss.Revision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`"2026-05-20"`),
		},
	})
	require.NoError(t, err)

	// Clear it with null.
	res2, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: iss.ID, IfMatchRev: new(res1.NewRevision), Actor: "tester",
		Patch: map[string]jsontext.Value{
			"scheduled_on": jsontext.Value(`null`),
		},
	})
	require.NoError(t, err)
	assert.True(t, res2.Changed)
	assert.NotContains(t, string(res2.Issue.Metadata), "scheduled_on")
}

func TestPatchIssueMetadataValidatesBeforeOpeningTransaction(t *testing.T) {
	store, ctx, _, issue := setupTestIssue(t)
	require.NoError(t, store.Close())
	_, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"scheduled_on": jsontext.Value("42")}})
	require.ErrorContains(t, err, `validate "scheduled_on"`)
}
