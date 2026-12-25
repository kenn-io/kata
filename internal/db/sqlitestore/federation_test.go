package sqlitestore_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/sqlitestore"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestFederationSchemaVersionAndTable(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	assertSchemaVersion(t, d, db.CurrentSchemaVersion())
	assertSchemaObject(t, d, "federation_bindings")
	assertSchemaObject(t, d, "idx_federation_bindings_role_enabled")
	assertSchemaObject(t, d, "federation_enrollments")
	assertSchemaObject(t, d, "federation_sync_status")
	assertSchemaObject(t, d, "federation_quarantine")
	assertSchemaObject(t, d, "uniq_federation_quarantine_active")
	assertSchemaObject(t, d, "idx_events_origin_project_id")
	assertFederationBindingColumn(t, d, "push_enabled")
	assertFederationBindingColumn(t, d, "push_cursor_event_id")
	assertFederationBindingColumn(t, d, "allow_insecure")
	for _, column := range []string{
		"last_pull_started_at", "last_pull_success_at",
		"last_push_started_at", "last_push_success_at",
		"last_error_at", "last_error", "last_reset_at",
	} {
		assertFederationSyncStatusColumn(t, d, column)
	}
	for _, column := range []string{
		"direction", "first_event_id", "last_event_id", "event_uids",
		"error", "skipped_at", "skipped_by", "skip_reason",
	} {
		assertFederationQuarantineColumn(t, d, column)
	}
}

func TestFederationSchemaIssueClaims(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	assertSchemaObject(t, d, "issue_claims")
	assertSchemaObject(t, d, "uniq_issue_claims_live_issue")
	assertSchemaObject(t, d, "idx_issue_claims_project_issue")
	assertSchemaObject(t, d, "idx_issue_claims_timed_expiry")
	assertSchemaObject(t, d, "pending_claim_requests")
	assertSchemaObject(t, d, "uniq_pending_claim_active")
	assertIndexColumns(t, d, "uniq_pending_claim_active",
		"issue_uid", "holder_instance_uid", "holder", "client_kind")
}

func TestFederationBindingsFreshDBEmpty(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	got, err := d.ListFederationBindings(t.Context())

	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func assertIndexColumns(t *testing.T, d *sqlitestore.Store, indexName string, want ...string) {
	t.Helper()
	rows, err := d.QueryContext(t.Context(), `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, indexName)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		got = append(got, name)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)
}

func TestFederationBindingUpsertRoundTrip(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)

	binding := db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 7,
		PullCursorEventID:    6,
		PushEnabled:          true,
		PushCursorEventID:    5,
		Actor:                "bound-actor",
		Enabled:              true,
	}
	created, err := d.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)

	got, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, created.ProjectID, got.ProjectID)
	assert.Equal(t, db.FederationRoleSpoke, got.Role)
	assert.Equal(t, "http://127.0.0.1:7373", got.HubURL)
	assert.Equal(t, int64(42), got.HubProjectID)
	assert.Equal(t, p.UID, got.HubProjectUID)
	assert.Equal(t, int64(7), got.ReplayHorizonEventID)
	assert.Equal(t, int64(6), got.PullCursorEventID)
	assert.True(t, got.PushEnabled)
	assert.Equal(t, int64(5), got.PushCursorEventID)
	assert.Equal(t, "bound-actor", got.Actor)
	assert.True(t, got.Enabled)

	require.NoError(t, d.AdvanceFederationPullCursor(ctx, p.ID, 11))
	got, err = d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(11), got.PullCursorEventID)

	all, err := d.ListFederationBindings(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, p.ID, all[0].ProjectID)
}

func TestFederationSyncStatusRecordsOperationalState(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	pullStarted := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	pullSuccess := pullStarted.Add(2 * time.Second)
	pushStarted := pullSuccess.Add(3 * time.Second)
	pushSuccess := pushStarted.Add(4 * time.Second)
	resetAt := pushSuccess.Add(time.Second)
	errorAt := resetAt.Add(time.Second)

	require.NoError(t, d.RecordFederationSyncPullStarted(ctx, p.ID, pullStarted))
	require.NoError(t, d.RecordFederationSyncPullSuccess(ctx, p.ID, pullSuccess))
	require.NoError(t, d.RecordFederationSyncPushStarted(ctx, p.ID, pushStarted))
	require.NoError(t, d.RecordFederationSyncPushSuccess(ctx, p.ID, pushSuccess))
	require.NoError(t, d.RecordFederationSyncReset(ctx, p.ID, resetAt))
	require.NoError(t, d.RecordFederationSyncError(ctx, p.ID, errors.New("hub offline"), errorAt))

	got, err := d.FederationSyncStatusByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, p.ID, got.ProjectID)
	assertTimePtrEqual(t, pullStarted, got.LastPullStartedAt)
	assertTimePtrEqual(t, pullSuccess, got.LastPullSuccessAt)
	assertTimePtrEqual(t, pushStarted, got.LastPushStartedAt)
	assertTimePtrEqual(t, pushSuccess, got.LastPushSuccessAt)
	assertTimePtrEqual(t, resetAt, got.LastResetAt)
	assertTimePtrEqual(t, errorAt, got.LastErrorAt)
	require.NotNil(t, got.LastError)
	assert.Equal(t, "hub offline", *got.LastError)
}

func TestFederationSyncStatusSuccessDoesNotClearPriorError(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	errorAt := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	successAt := errorAt.Add(time.Minute)

	require.NoError(t, d.RecordFederationSyncError(ctx, p.ID, errors.New("hub offline"), errorAt))
	require.NoError(t, d.RecordFederationSyncPullSuccess(ctx, p.ID, successAt))

	got, err := d.FederationSyncStatusByProject(ctx, p.ID)
	require.NoError(t, err)
	assertTimePtrEqual(t, successAt, got.LastPullSuccessAt)
	assertTimePtrEqual(t, errorAt, got.LastErrorAt)
	require.NotNil(t, got.LastError)
	assert.Equal(t, "hub offline", *got.LastError)
}

func TestFederationSyncStatusClearErrorExplicitly(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	errorAt := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)

	require.NoError(t, d.RecordFederationSyncError(ctx, p.ID, errors.New("hub offline"), errorAt))
	require.NoError(t, d.ClearFederationSyncError(ctx, p.ID))

	got, err := d.FederationSyncStatusByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, got.LastErrorAt)
	assert.Nil(t, got.LastError)
}

func TestFederationQuarantineRecordAndActiveRoundTrip(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	// Quarantine recording is binding-guarded (leave race); seed the binding.
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	createdAt := time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC)
	params := db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7", "evt-8", "evt-9"},
		Error:        "hub rejected batch",
		CreatedAt:    createdAt,
	}

	recorded, err := d.RecordFederationQuarantine(ctx, params)
	require.NoError(t, err)
	active, err := d.ActiveFederationQuarantine(ctx, p.ID, db.FederationQuarantineDirectionPush)

	require.NoError(t, err)
	assert.Equal(t, recorded.ID, active.ID)
	assert.Equal(t, p.ID, active.ProjectID)
	assert.Equal(t, db.FederationQuarantineDirectionPush, active.Direction)
	assert.Equal(t, int64(7), active.FirstEventID)
	assert.Equal(t, int64(9), active.LastEventID)
	assert.Equal(t, []string{"evt-7", "evt-8", "evt-9"}, active.EventUIDs)
	assert.Equal(t, "hub rejected batch", active.Error)
	assertTimeEqual(t, createdAt, active.CreatedAt)
	assert.Nil(t, active.SkippedAt)
	assert.Nil(t, active.SkippedBy)
	assert.Nil(t, active.SkipReason)
}

func TestFederationQuarantineRecordIsIdempotentPerProjectDirection(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	// Quarantine recording is binding-guarded (leave race); seed the binding.
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	first, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "first error",
		CreatedAt:    time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	second, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 10,
		LastEventID:  12,
		EventUIDs:    []string{"evt-10"},
		Error:        "second error",
		CreatedAt:    time.Date(2026, 5, 24, 12, 1, 0, 0, time.UTC),
	})

	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)
	assert.Equal(t, int64(7), second.FirstEventID)
	assert.Equal(t, int64(9), second.LastEventID)
	assert.Equal(t, "first error", second.Error)
}

func TestSkipFederationQuarantineAdvancesPushCursor(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    3,
		Enabled:              true,
	})
	require.NoError(t, err)
	recorded, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7", "evt-8", "evt-9"},
		Error:        "hub rejected batch",
		CreatedAt:    time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	skippedAt := time.Date(2026, 5, 24, 12, 2, 0, 0, time.UTC)

	skipped, err := d.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{
		ID:        recorded.ID,
		ProjectID: p.ID,
		Actor:     "operator",
		Reason:    "accepted data loss",
		Now:       skippedAt,
	})

	require.NoError(t, err)
	require.NotNil(t, skipped.SkippedAt)
	assertTimeEqual(t, skippedAt, *skipped.SkippedAt)
	require.NotNil(t, skipped.SkippedBy)
	assert.Equal(t, "operator", *skipped.SkippedBy)
	require.NotNil(t, skipped.SkipReason)
	assert.Equal(t, "accepted data loss", *skipped.SkipReason)
	_, err = d.ActiveFederationQuarantine(ctx, p.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	binding, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(9), binding.PushCursorEventID)
}

func TestRetryFederationQuarantineLeavesPushCursorUnchanged(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    3,
		Enabled:              true,
	})
	require.NoError(t, err)
	recorded, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7", "evt-8", "evt-9"},
		Error:        "hub rejected batch",
		CreatedAt:    time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	retriedAt := time.Date(2026, 5, 24, 12, 2, 0, 0, time.UTC)

	retried, err := d.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
		ID:        recorded.ID,
		ProjectID: p.ID,
		Actor:     "operator",
		Reason:    "hub upgraded",
		Now:       retriedAt,
	})

	require.NoError(t, err)
	require.NotNil(t, retried.SkippedAt)
	assertTimeEqual(t, retriedAt, *retried.SkippedAt)
	require.NotNil(t, retried.SkippedBy)
	assert.Equal(t, "operator", *retried.SkippedBy)
	require.NotNil(t, retried.SkipReason)
	assert.Equal(t, "retry: hub upgraded", *retried.SkipReason)
	_, err = d.ActiveFederationQuarantine(ctx, p.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	binding, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), binding.PushCursorEventID)
}

func TestRetryFederationQuarantineRejectsPullQuarantine(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    3,
		Enabled:              true,
	})
	require.NoError(t, err)
	recorded, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPull,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7", "evt-8", "evt-9"},
		Error:        "hub replay failed",
		CreatedAt:    time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	_, err = d.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
		ID:        recorded.ID,
		ProjectID: p.ID,
		Actor:     "operator",
		Reason:    "try pull",
		Now:       time.Date(2026, 5, 24, 12, 2, 0, 0, time.UTC),
	})

	assert.ErrorIs(t, err, db.ErrFederationQuarantineRetryUnsupportedDirection)
	active, err := d.ActiveFederationQuarantine(ctx, p.ID, db.FederationQuarantineDirectionPull)
	require.NoError(t, err)
	assert.Nil(t, active.SkippedAt)
}

func TestSkipFederationQuarantineRejectsWrongProject(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	other, err := d.CreateProject(ctx, "other")
	require.NoError(t, err)
	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    3,
		Enabled:              true,
	})
	require.NoError(t, err)
	recorded, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "hub rejected batch",
		CreatedAt:    time.Date(2026, 5, 24, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	_, err = d.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{
		ID:        recorded.ID,
		ProjectID: other.ID,
		Actor:     "operator",
		Reason:    "wrong project",
		Now:       time.Date(2026, 5, 24, 12, 2, 0, 0, time.UTC),
	})

	require.ErrorIs(t, err, db.ErrNotFound)
	active, err := d.ActiveFederationQuarantine(ctx, p.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	assert.Nil(t, active.SkippedAt)
	binding, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), binding.PushCursorEventID)
}

func TestPendingFederationPushEvents(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	binding, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "bound-actor",
		Enabled:              true,
	})
	require.NoError(t, err)
	localIssue, localEvent, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "local",
		Author:    "tester",
	})
	require.NoError(t, err)
	foreign := remoteEvent(t, p.UID, p.Name, &localIssue.UID, nil, "issue.updated", "hub", 100,
		`{"title":"foreign","updated_at":"2026-05-23T12:00:00.000Z"}`)
	foreign.OriginInstanceUID = "01HZNQ7VFPK1XGD8R5MABCD4EF"
	foreign.ContentHash = remoteEventHash(t, foreign)
	inserted, err := d.InsertRemoteEvent(ctx, p.ID, foreign)
	require.NoError(t, err)
	require.True(t, inserted)
	_, localComment, err := d.CreateComment(ctx, db.CreateCommentParams{
		IssueID: localIssue.ID,
		Author:  "tester",
		Body:    "local comment",
	})
	require.NoError(t, err)
	_, ownerEvent, changed, err := d.UpdateOwner(ctx, localIssue.ID, new("alice"), "tester")
	require.NoError(t, err)
	require.True(t, changed)
	priority := int64(2)
	_, priorityEvent, changed, err := d.UpdatePriority(ctx, localIssue.ID, &priority, "tester")
	require.NoError(t, err)
	require.True(t, changed)
	assignmentEventIDs := make([]int64, 0, 2)
	for index, eventType := range []string{"issue.assignment_renewed", "issue.assignment_expired"} {
		result, insertErr := d.ExecContext(ctx, `
			INSERT INTO events(
				uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
				type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
			) VALUES(?, ?, ?, ?, ?, ?, ?, 'tester', '{}', ?, 0, ?)`,
			fmt.Sprintf("01HZNQ7VFPK1XGD8R5MABCD4P%d", index), d.InstanceUID(), p.ID, p.Name,
			localIssue.ID, localIssue.UID, eventType, 2+index, strings.Repeat(fmt.Sprint(index+1), 64))
		require.NoError(t, insertErr)
		eventID, insertErr := result.LastInsertId()
		require.NoError(t, insertErr)
		assignmentEventIDs = append(assignmentEventIDs, eventID)
	}
	_, err = d.ExecContext(ctx, `
		INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
		)
		VALUES(
			'01HZNQ7VFPK1XGD8R5MABCD4PX', ?, ?, ?,
			'project.removed', 'tester', '{}', 1, 0,
			'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc'
		)`,
		d.InstanceUID(), p.ID, p.Name)
	require.NoError(t, err)

	got, err := d.PendingFederationPushEvents(ctx, p.ID, d.InstanceUID(), binding.PushCursorEventID, 10)
	require.NoError(t, err)

	require.Len(t, got, 6)
	assert.Equal(t,
		[]int64{localEvent.ID, localComment.ID, ownerEvent.ID, priorityEvent.ID, assignmentEventIDs[0], assignmentEventIDs[1]},
		[]int64{got[0].ID, got[1].ID, got[2].ID, got[3].ID, got[4].ID, got[5].ID})
	for _, ev := range got {
		assert.Equal(t, d.InstanceUID(), ev.OriginInstanceUID)
	}

	got, err = d.PendingFederationPushEvents(ctx, p.ID, d.InstanceUID(), localEvent.ID, 10)
	require.NoError(t, err)
	require.Len(t, got, 5)
	assert.Equal(t, localComment.ID, got[0].ID)

	got, err = d.PendingFederationPushEvents(ctx, p.ID, d.InstanceUID(), 0, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, localEvent.ID, got[0].ID)

	assertSchemaObject(t, d, "idx_events_origin_project_id")
}

func TestAdvanceFederationPushCursor(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	require.NoError(t, d.AdvanceFederationPushCursor(ctx, p.ID, 12))
	got, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(12), got.PushCursorEventID)

	assert.ErrorIs(t, d.AdvanceFederationPushCursor(ctx, 999, 1), db.ErrNotFound)
}

func TestEnableFederationPush(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushCursorEventID:    4,
		Actor:                "bound-actor",
		Enabled:              true,
	})
	require.NoError(t, err)

	got, err := d.EnableFederationPush(ctx, p.ID, 3)
	require.NoError(t, err)
	assert.True(t, got.PushEnabled)
	assert.Equal(t, int64(4), got.PushCursorEventID)

	got, err = d.EnableFederationPush(ctx, p.ID, 7)
	require.NoError(t, err)
	assert.True(t, got.PushEnabled)
	assert.Equal(t, int64(7), got.PushCursorEventID)
}

func TestResetFederatedProjectIfNoPendingPushRejectsPendingLocalEvents(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, evt, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "pending",
		Author:    "tester",
	})
	require.NoError(t, err)

	err = d.ResetFederatedProjectIfNoPendingPush(ctx, p.ID, 20, 19, d.InstanceUID(), 0)

	require.ErrorIs(t, err, db.ErrFederationResetBlockedByPendingPush)
	events, listErr := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, listErr)
	require.Len(t, events, 2)
	assert.Equal(t, "project.created", events[0].Type)
	assert.Equal(t, evt.ID, events[1].ID)
}

func TestResetFederatedProjectKeepsRecurrence(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	dbtest.RunFederationResetKeepsRecurrence(t, d)
}

func TestResetFederatedProjectIgnoresRejectedPendingClaims(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	dbtest.RunFederationResetIgnoresRejectedPendingClaims(t, d)
}

func TestFederationClaimCleanupUpdatesSnapshot(t *testing.T) {
	dbtest.RunFederationClaimCleanupUpdatesSnapshot(t, openTestDB(t))
}

func TestResetFederatedProjectIfNoPendingPushIgnoresUnsupportedLocalEvents(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `
		INSERT INTO events(
			uid, origin_instance_uid, project_id, project_name,
			type, actor, payload, hlc_physical_ms, hlc_counter, content_hash
		)
		VALUES(
			'01HZNQ7VFPK1XGD8R5MABCD4PZ', ?, ?, ?,
			'project.restored', 'tester', '{}', 1, 0,
			'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee'
		)`,
		d.InstanceUID(), p.ID, p.Name)
	require.NoError(t, err)

	err = d.ResetFederatedProjectIfNoPendingPush(ctx, p.ID, 20, 19, d.InstanceUID(), 0)

	require.NoError(t, err)
	events, listErr := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, listErr)
	assert.Empty(t, events)
}

func TestResetFederatedProjectIfNoPendingPushRejectsActiveQuarantine(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	binding, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    99,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, err = d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "poison",
		CreatedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)

	err = d.ResetFederatedProjectIfNoPendingPush(ctx, p.ID, 20, 19, d.InstanceUID(), binding.PushCursorEventID)

	require.ErrorIs(t, err, db.ErrFederationResetBlockedByQuarantine)
}

func TestResetFederatedProjectIfNoPendingPushAllowsAckedLocalEvents(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	issue, evt, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "already pushed",
		Author:    "tester",
	})
	require.NoError(t, err)

	err = d.ResetFederatedProjectIfNoPendingPush(ctx, p.ID, 20, 19, d.InstanceUID(), evt.ID)

	require.NoError(t, err)
	events, listErr := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, listErr)
	assert.Empty(t, events)
	_, err = d.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestResetFederatedProjectPreservesPendingClaims(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	other, err := d.CreateProject(ctx, "other")
	require.NoError(t, err)
	targetIssue := seedFederatedResetClaimState(ctx, t, d, p.ID, "target")
	otherIssue := seedFederatedResetClaimState(ctx, t, d, other.ID, "other")
	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		Enabled:              true,
	})
	require.NoError(t, err)

	err = d.ResetFederatedProject(ctx, p.ID, 20, 19)

	require.NoError(t, err)
	assertClaimProjectionCounts(ctx, t, d, p.ID, 0, 1)
	assertClaimProjectionCounts(ctx, t, d, other.ID, 1, 1)
	_, err = d.IssueByUID(ctx, targetIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	_, err = d.IssueByUID(ctx, otherIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
}

func TestResetFederatedProjectIfNoPendingPushPreservesPendingClaims(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	other, err := d.CreateProject(ctx, "other")
	require.NoError(t, err)
	targetIssue := seedFederatedResetClaimState(ctx, t, d, p.ID, "target")
	otherIssue := seedFederatedResetClaimState(ctx, t, d, other.ID, "other")
	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 9,
		PullCursorEventID:    8,
		PushEnabled:          true,
		Actor:                "bound-actor",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, evt, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "acked local event",
		Author:    "tester",
	})
	require.NoError(t, err)

	err = d.ResetFederatedProjectIfNoPendingPush(ctx, p.ID, 20, 19, d.InstanceUID(), evt.ID)

	require.NoError(t, err)
	assertClaimProjectionCounts(ctx, t, d, p.ID, 0, 1)
	assertClaimProjectionCounts(ctx, t, d, other.ID, 1, 1)
	_, err = d.IssueByUID(ctx, targetIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	_, err = d.IssueByUID(ctx, otherIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
}

func TestAdoptProjectIntoFederationPreservesSnapshotPayloadAuthors(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "historical issue",
		Author:    "alice",
	})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "bob",
		Body:    "historical comment",
	})
	require.NoError(t, err)
	hubProjectUID := newTestUID(t)

	res, err := d.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID:            p.ID,
		HubURL:               "http://hub:7373",
		HubProjectID:         42,
		HubProjectUID:        hubProjectUID,
		ReplayHorizonEventID: 10,
		Actor:                "bound-actor",
	})

	require.NoError(t, err)
	assert.Equal(t, int64(1), res.AdoptionSnapshotCount)
	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, err)
	var snapshot *db.Event
	for i := range events {
		if events[i].Type == "issue.snapshot" {
			snapshot = &events[i]
			break
		}
	}
	require.NotNil(t, snapshot)
	assert.Equal(t, "bound-actor", snapshot.Actor)
	payload := unmarshalPayload[federationSnapshotPayload](t, snapshot.Payload)
	assert.Equal(t, "alice", payload.Author)
	require.Len(t, payload.Comments, 1)
	assert.Equal(t, comment.UID, payload.Comments[0].CommentUID)
	assert.Equal(t, "bob", payload.Comments[0].Author)
}

func TestFederationRoundTripPreservesSubMillisecondCommentCreatedAt(t *testing.T) {
	t.Parallel()
	t.Run("comment event", func(t *testing.T) {
		source, ctx, project := setupTestProject(t)
		_, err := source.EnableProjectFederation(ctx, project.ID, "source-agent")
		require.NoError(t, err)
		issue, created, err := source.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "source issue",
			Author:    "source-agent",
		})
		require.NoError(t, err)

		var comment db.Comment
		var commented db.Event
		for attempt := range 10 {
			comment, commented, err = source.CreateComment(ctx, db.CreateCommentParams{
				IssueID: issue.ID,
				Author:  "source-agent",
				Body:    fmt.Sprintf("sub-millisecond comment %d", attempt),
			})
			require.NoError(t, err)
			if comment.CreatedAt.Nanosecond()%int(time.Millisecond) != 0 {
				break
			}
		}
		require.NotZero(t, comment.CreatedAt.Nanosecond()%int(time.Millisecond),
			"test requires a comment timestamp with sub-millisecond precision")

		target := openTestDB(t)
		targetProject, err := target.CreateProjectWithUID(ctx, project.Name, project.UID)
		require.NoError(t, err)
		_, err = target.EnableProjectFederation(ctx, targetProject.ID, "target-agent")
		require.NoError(t, err)
		_, err = target.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        targetProject.ID,
			SpokeInstanceUID: source.InstanceUID(),
			Events: []db.FederationIngestEvent{
				{SourceEventID: created.ID, Event: remoteEventFromStored(created)},
				{SourceEventID: commented.ID, Event: remoteEventFromStored(commented)},
			},
		})
		require.NoError(t, err)

		targetIssue, err := target.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := target.CommentsByIssue(ctx, targetIssue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, comment.CreatedAt, comments[0].CreatedAt)
	})

	t.Run("adoption snapshot", func(t *testing.T) {
		source, ctx, project := setupTestProject(t)
		issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "snapshot source issue",
			Author:    "source-agent",
		})
		require.NoError(t, err)
		comment, _, err := source.CreateComment(ctx, db.CreateCommentParams{
			IssueID: issue.ID,
			Author:  "source-agent",
			Body:    "snapshot comment",
		})
		require.NoError(t, err)
		want := time.Date(2026, 8, 23, 12, 0, 0, 123456789, time.UTC)
		_, err = source.ExecContext(ctx,
			`UPDATE comments SET created_at = ? WHERE id = ?`,
			want.Format("2006-01-02T15:04:05.000000000Z"), comment.ID,
		)
		require.NoError(t, err)

		_, err = source.EnableProjectFederation(ctx, project.ID, "source-agent")
		require.NoError(t, err)
		events, err := source.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
		require.NoError(t, err)
		var snapshot db.Event
		for _, event := range events {
			if event.Type == "issue.snapshot" {
				snapshot = event
				break
			}
		}
		require.NotZero(t, snapshot.ID)

		target := openTestDB(t)
		targetProject, err := target.CreateProjectWithUID(ctx, project.Name, project.UID)
		require.NoError(t, err)
		_, err = target.EnableProjectFederation(ctx, targetProject.ID, "target-agent")
		require.NoError(t, err)
		_, err = target.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        targetProject.ID,
			SpokeInstanceUID: source.InstanceUID(),
			Events: []db.FederationIngestEvent{{
				SourceEventID: snapshot.ID,
				Event:         remoteEventFromStored(snapshot),
			}},
		})
		require.NoError(t, err)

		targetIssue, err := target.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		comments, err := target.CommentsByIssue(ctx, targetIssue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, want, comments[0].CreatedAt)
	})
}

func TestAdoptProjectIntoFederationSnapshotsEditedCommentWithoutLeakedBody(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "redaction target",
		Author:    "agent",
	})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "agent",
		Body:    "token=leaked",
	})
	require.NoError(t, err)
	_, _, changed, err := d.EditComment(ctx, db.EditCommentParams{
		IssueID: issue.ID, CommentUID: comment.UID, Actor: "redactor", Body: "[redacted]",
	})
	require.NoError(t, err)
	require.True(t, changed)

	_, err = d.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID:            p.ID,
		HubURL:               "http://hub:7373",
		HubProjectID:         42,
		HubProjectUID:        newTestUID(t),
		ReplayHorizonEventID: 10,
		Actor:                "bound-actor",
	})
	require.NoError(t, err)

	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, err)
	var snapshot *db.Event
	for i := range events {
		assert.NotContains(t, events[i].Payload, "token=leaked")
		assert.NotEqual(t, "issue.commented", events[i].Type)
		assert.NotEqual(t, "issue.comment_edited", events[i].Type)
		if events[i].Type == "issue.snapshot" {
			snapshot = &events[i]
		}
	}
	require.NotNil(t, snapshot)
	payload := unmarshalPayload[federationSnapshotPayload](t, snapshot.Payload)
	require.Len(t, payload.Comments, 1)
	assert.Equal(t, comment.UID, payload.Comments[0].CommentUID)
	assert.Equal(t, "[redacted]", payload.Comments[0].Body)
}

func TestAdoptProjectIntoFederationReconcilesDeferredGroupLinks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	peerProject := createProject(ctx, t, d, "peer-project")
	peerIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: peerProject.ID,
		Title:     "peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            firstProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example:7373/projects/first",
		HubProjectID:         41,
		HubProjectUID:        firstProject.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	firstIssueUID := newTestUID(t)
	for _, event := range []db.RemoteEvent{
		remoteEvent(t, firstProject.UID, firstProject.Name, nil, nil,
			"project.federation_enabled", "remote-agent", 99,
			`{"project_uid":"`+firstProject.UID+`","project_name":"`+firstProject.Name+`"}`),
		remoteEvent(t, firstProject.UID, firstProject.Name, &firstIssueUID, nil,
			"issue.snapshot", "remote-agent", 100,
			`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"remote-agent","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+peerIssue.UID+`","author":"remote-agent"}],"created_at":"2026-05-23T12:00:00.000Z"}`),
	} {
		inserted, err := d.InsertRemoteEvent(ctx, firstProject.ID, event)
		require.NoError(t, err)
		require.True(t, inserted)
	}
	if err := d.MaterializeFederatedProject(ctx, firstProject.ID); err != nil {
		require.NoError(t, err)
	}
	assertRowCount(ctx, t, d, 0, "link waits for adopted peer project",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, peerIssue.UID)

	_, err = d.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID:            peerProject.ID,
		HubURL:               "http://hub.example:7373/projects/peer",
		HubProjectID:         42,
		HubProjectUID:        newTestUID(t),
		ReplayHorizonEventID: 10,
		Actor:                "bound-agent",
	})

	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "adoption reconciles deferred link",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, peerIssue.UID)
}

func TestFederationBindingPhase1StyleDefaultsPushState(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)

	_, err := d.ExecContext(ctx, `
		INSERT INTO federation_bindings(
			project_id, role, hub_url, hub_project_id, hub_project_uid,
			replay_horizon_event_id, pull_cursor_event_id, enabled
		)
		VALUES(?, 'spoke', 'http://127.0.0.1:7373', 42, ?, 7, 6, 1)`,
		p.ID, p.UID)
	require.NoError(t, err)

	got, err := d.FederationBindingByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.False(t, got.PushEnabled)
	assert.Equal(t, int64(0), got.PushCursorEventID)
}

func seedFederatedResetClaimState(
	ctx context.Context,
	t *testing.T,
	d *sqlitestore.Store,
	projectID int64,
	title string,
) db.Issue {
	t.Helper()
	now := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
	issue := makeIssue(t, ctx, d, projectID, title, "tester")
	require.NoError(t, d.UpsertClaimCache(ctx, cachedClaim(t, issue, claimPrincipal(t, title+"-holder"), "hard", now, nil)))
	_, err := d.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: projectID,
		IssueRef:  issue.ShortID,
		Principal: claimPrincipal(t, title+"-pending"),
		ClaimKind: "hard",
		Now:       now,
	})
	require.NoError(t, err)
	return issue
}

func assertClaimProjectionCounts(ctx context.Context, t *testing.T, d *sqlitestore.Store, projectID int64, wantClaims, wantPending int) {
	t.Helper()
	var claims, pending int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT COUNT(*) FROM issue_claims WHERE project_id = ?`, projectID).Scan(&claims))
	require.NoError(t, d.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_claim_requests WHERE project_id = ?`, projectID).Scan(&pending))
	assert.Equal(t, wantClaims, claims)
	assert.Equal(t, wantPending, pending)
}

func TestFederationTokenHash(t *testing.T) {
	t.Parallel()
	got := db.FederationTokenHash("kata-federation-token")

	assert.Equal(t, "4260028b25f27cdfc5555050688678320f251c8f9a02ca473d4309ffe3e53947", got)
	assert.Len(t, got, 64)
}

func TestCanonicalFederationCapabilities(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"push,pull,push":   "pull,push",
		" pull , push ":    "pull,push",
		"pull":             "pull",
		"push":             "push",
		"lease,pull,push":  "claim,pull,push",
		"claim,lease,pull": "claim,pull",
	}
	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			got, err := db.CanonicalFederationCapabilities(raw)

			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}

	for _, raw := range []string{"", "   ", "pull,", "pull,,push", "pull,admin"} {
		t.Run("reject "+raw, func(t *testing.T) {
			_, err := db.CanonicalFederationCapabilities(raw)

			require.Error(t, err)
		})
	}
}

func TestFederationEnrollmentCreateStoresOnlyTokenHash(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	token := "plaintext-enrollment-token"
	spokeUID := newTestUID(t)

	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: spokeUID,
		ProjectID:        &p.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})

	require.NoError(t, err)
	assert.Equal(t, spokeUID, created.Enrollment.SpokeInstanceUID)
	require.NotNil(t, created.Enrollment.ProjectID)
	assert.Equal(t, p.ID, *created.Enrollment.ProjectID)
	assert.Equal(t, "push", created.Enrollment.Capabilities)
	assert.Equal(t, db.FederationTokenHash(token), created.Enrollment.TokenHash)
	assert.NotEqual(t, token, created.Enrollment.TokenHash)

	var storedHash string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT token_hash FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&storedHash))
	assert.Equal(t, db.FederationTokenHash(token), storedHash)
	assert.Regexp(t, `^[0-9a-f]{64}$`, storedHash)

	var plaintextRows int
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM federation_enrollments WHERE token_hash = ?`,
		token,
	).Scan(&plaintextRows))
	assert.Equal(t, 0, plaintextRows)
}

func TestFederationEnrollmentCreateStoresBoundActor(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "actor-bound-token"
	spokeUID := newTestUID(t)

	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: spokeUID,
		ProjectID:        &p.ID,
		Capabilities:     "pull,push",
		Actor:            "wesm",
	})
	require.NoError(t, err)
	assert.Equal(t, "wesm", created.Enrollment.Actor)

	authorized, err := d.AuthorizeFederationToken(ctx, token, p.ID, "push")
	require.NoError(t, err)
	assert.Equal(t, "wesm", authorized.Actor)

	var stored string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT bound_actor FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&stored))
	assert.Equal(t, "wesm", stored)
}

func TestFederationEnrollmentCreateStoresAdoptionSnapshotAuthorMarker(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "adoption-marker-token"
	spokeUID := newTestUID(t)

	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:                        token,
		SpokeInstanceUID:             spokeUID,
		ProjectID:                    &p.ID,
		Capabilities:                 "pull,push",
		Actor:                        "transport-actor",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	assert.True(t, created.Enrollment.AllowAdoptionSnapshotAuthors)

	authorized, err := d.AuthorizeFederationToken(ctx, token, p.ID, "push")
	require.NoError(t, err)
	assert.True(t, authorized.AllowAdoptionSnapshotAuthors)

	var stored int
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT allow_adoption_snapshot_authors FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&stored))
	assert.Equal(t, 1, stored)
}

func TestFederationEnrollmentCreateRejectsWildcardAdoptionSnapshotAuthorMarker(t *testing.T) {
	t.Parallel()
	d, ctx, _ := setupTestProject(t)

	_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:                        "wildcard-adoption-marker-token",
		SpokeInstanceUID:             newTestUID(t),
		Capabilities:                 "pull,push",
		Actor:                        "transport-actor",
		AllowAdoptionSnapshotAuthors: true,
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "project-scoped")
}

func TestFederationEnrollmentCreateRequiresActor(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()

	_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "missing-actor-token",
		SpokeInstanceUID: newTestUID(t),
		Capabilities:     "pull",
		Actor:            " ",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "actor")
}

func TestFederationEnrollmentCreateGeneratesTokenOnceAndStoresHash(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	spokeUID := newTestUID(t)

	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeUID,
		Capabilities:     "pull",
		Actor:            "tester",
	})

	require.NoError(t, err)
	require.NotEmpty(t, created.Token)
	assert.Equal(t, db.FederationTokenHash(created.Token), created.Enrollment.TokenHash)
	assert.NotEqual(t, created.Token, created.Enrollment.TokenHash)

	var storedHash string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT token_hash FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&storedHash))
	assert.Equal(t, db.FederationTokenHash(created.Token), storedHash)
	assert.NotEqual(t, created.Token, storedHash)
}

func TestFederationEnrollmentCreateCanonicalizesCapabilities(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)

	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "canonical-token",
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "push,pull,push",
		Actor:            "tester",
	})

	require.NoError(t, err)
	assert.Equal(t, "pull,push", created.Enrollment.Capabilities)

	var stored string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT capabilities FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&stored))
	assert.Equal(t, "pull,push", stored)
}

func TestFederationEnrollmentAuthorizeReturnsSpokeInstanceUID(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "spoke-bound-token"
	spokeUID := newTestUID(t)
	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: spokeUID,
		ProjectID:        &p.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)

	got, err := d.AuthorizeFederationToken(ctx, token, p.ID, "push")

	require.NoError(t, err)
	assert.Equal(t, created.Enrollment.ID, got.ID)
	assert.Equal(t, spokeUID, got.SpokeInstanceUID)
	assert.Equal(t, "push", got.Capabilities)
}

func TestFederationEnrollmentWildcardAuthorizesAnyEnabledHubProject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	first := createProject(ctx, t, d, "first")
	second := createProject(ctx, t, d, "second")
	upsertTestHubFederationBinding(ctx, t, d, first, true)
	upsertTestHubFederationBinding(ctx, t, d, second, true)
	token := "wildcard-token"
	spokeUID := newTestUID(t)
	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: spokeUID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	require.Nil(t, created.Enrollment.ProjectID)

	for _, p := range []db.Project{first, second} {
		t.Run(p.Name, func(t *testing.T) {
			got, err := d.AuthorizeFederationToken(ctx, token, p.ID, "pull")

			require.NoError(t, err)
			assert.Equal(t, created.Enrollment.ID, got.ID)
			assert.Equal(t, spokeUID, got.SpokeInstanceUID)
			assert.Nil(t, got.ProjectID)
		})
	}
}

func TestFederationEnrollmentWildcardRejectsNonFederatedDisabledAndNonHubProjects(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	plain := createProject(ctx, t, d, "plain")
	disabledHub := createProject(ctx, t, d, "disabled-hub")
	spoke := createProject(ctx, t, d, "spoke")
	upsertTestHubFederationBinding(ctx, t, d, disabledHub, false)
	upsertTestSpokeFederationBinding(ctx, t, d, spoke, true)
	token := "wildcard-reject-token"
	_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: newTestUID(t),
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	for _, p := range []db.Project{plain, disabledHub, spoke} {
		t.Run(p.Name, func(t *testing.T) {
			_, err := d.AuthorizeFederationToken(ctx, token, p.ID, "pull")

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestFederationEnrollmentRejectsArchivedHubProject(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "archived-hub-token" //nolint:gosec // test-only bearer token
	_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	_, _, err = d.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: p.ID, Actor: "tester"})
	require.NoError(t, err)

	_, err = d.AuthorizeFederationToken(ctx, token, p.ID, "pull")

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnrollmentProjectSpecificAuthorizesOnlyThatProject(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	allowed := createProject(ctx, t, d, "allowed")
	other := createProject(ctx, t, d, "other")
	upsertTestHubFederationBinding(ctx, t, d, allowed, true)
	upsertTestHubFederationBinding(ctx, t, d, other, true)
	token := "specific-project-token"
	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &allowed.ID,
		Capabilities:     "push",
		Actor:            "tester",
	})
	require.NoError(t, err)

	got, err := d.AuthorizeFederationToken(ctx, token, allowed.ID, "push")
	require.NoError(t, err)
	assert.Equal(t, created.Enrollment.ID, got.ID)

	_, err = d.AuthorizeFederationToken(ctx, token, other.ID, "push")
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnrollmentProjectSpecificRejectsNonFederatedDisabledAndNonHubProjects(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	plain := createProject(ctx, t, d, "plain")
	disabledHub := createProject(ctx, t, d, "disabled-hub")
	spoke := createProject(ctx, t, d, "spoke")
	upsertTestHubFederationBinding(ctx, t, d, disabledHub, false)
	upsertTestSpokeFederationBinding(ctx, t, d, spoke, true)

	for _, p := range []db.Project{plain, disabledHub, spoke} {
		t.Run(p.Name, func(t *testing.T) {
			token := "specific-token-" + p.Name
			_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				Token:            token,
				SpokeInstanceUID: newTestUID(t),
				ProjectID:        &p.ID,
				Capabilities:     "pull",
				Actor:            "tester",
			})
			require.NoError(t, err)

			_, err = d.AuthorizeFederationToken(ctx, token, p.ID, "pull")

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

func TestFederationEnrollmentRevokedRowsAreRejected(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "revoked-token"
	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.RevokeFederationEnrollment(ctx, created.Enrollment.ID))

	_, err = d.AuthorizeFederationToken(ctx, token, p.ID, "pull")

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrNotFound)
	var revoked int
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT revoked_at IS NOT NULL FROM federation_enrollments WHERE id = ?`,
		created.Enrollment.ID,
	).Scan(&revoked))
	assert.Equal(t, 1, revoked)
}

func TestFederationEnrollmentMissingCapabilityIsRejected(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	token := "missing-capability-token"
	created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            token,
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	got, err := d.AuthorizeFederationToken(ctx, token, p.ID, "pull")
	require.NoError(t, err)
	assert.Equal(t, created.Enrollment.ID, got.ID)

	_, err = d.AuthorizeFederationToken(ctx, token, p.ID, "push")
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationEnrollmentUnknownTokenIsRejected(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestHubFederationBinding(ctx, t, d, p, true)
	_, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "known-token",
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	_, err = d.AuthorizeFederationToken(ctx, "unknown-token", p.ID, "pull")

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestEnableProjectFederationEmitsBaselineSnapshotsAtHorizon(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	owner := "alice"
	priority := int64(1)
	active, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "active issue",
		Body:      "body text",
		Author:    "alice",
		Owner:     &owner,
		Priority:  &priority,
		Labels:    []string{"area:db"},
	})
	require.NoError(t, err)
	claim, err := d.ClaimOwner(ctx, db.ClaimOwnerParams{
		IssueID: active.ID, Actor: owner, TTL: time.Hour,
		Now: time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	active = claim.Issue
	deleted, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "deleted issue",
		Author:    "bob",
	})
	require.NoError(t, err)
	_, err = d.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: active.ID,
		ToIssueID:   deleted.ID,
		Type:        "related",
		Author:      "alice",
	})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{
		IssueID: active.ID,
		Author:  "carol",
		Body:    "baseline comment",
	})
	require.NoError(t, err)
	metaOut, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: active.ID, IfMatchRev: new(active.Revision), Actor: "alice",
		Patch: map[string]jsontext.Value{
			"definitely_not_a_key": jsontext.Value(`"yellow"`),
		},
	})
	require.NoError(t, err)
	active = metaOut.Issue
	projectMetaOut, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  p.ID,
		IfMatchRev: new(p.Revision),
		Actor:      "alice",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"federation"`),
		},
	})
	require.NoError(t, err)
	p = projectMetaOut.Project
	deleted, _, _, err = d.SoftDeleteIssue(ctx, deleted.ID, "bob", "")
	require.NoError(t, err)

	binding, err := d.EnableProjectFederation(ctx, p.ID, "federation")
	require.NoError(t, err)

	assert.Equal(t, db.FederationRoleHub, binding.Role)
	assert.Equal(t, p.ID, binding.ProjectID)
	assert.Equal(t, p.UID, binding.HubProjectUID)
	assert.Greater(t, binding.ReplayHorizonEventID, int64(0))
	assert.Equal(t, binding.ReplayHorizonEventID-1, binding.PullCursorEventID)

	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 100})
	require.NoError(t, err)
	var enableEvent *db.Event
	snapshots := map[string]db.Event{}
	for i := range events {
		ev := events[i]
		switch ev.Type {
		case "project.federation_enabled":
			enableEvent = &ev
		case "issue.snapshot":
			require.NotNil(t, ev.IssueUID)
			snapshots[*ev.IssueUID] = ev
		}
	}
	require.NotNil(t, enableEvent)
	enablePayload := unmarshalPayload[struct {
		Metadata jsontext.Value `json:"metadata"`
	}](t, enableEvent.Payload)
	assert.JSONEq(t, `{"area":"federation"}`, string(enablePayload.Metadata))
	assert.Equal(t, binding.ReplayHorizonEventID, enableEvent.ID)
	require.Len(t, snapshots, 2)

	for _, snapshot := range snapshots {
		assert.Equal(t, enableEvent.HLCPhysicalMS, snapshot.HLCPhysicalMS)
		assert.Equal(t, enableEvent.HLCCounter, snapshot.HLCCounter)
	}

	activePayload := unmarshalPayload[federationSnapshotPayload](t, snapshots[active.UID].Payload)
	assert.Equal(t, active.UID, activePayload.UID)
	assert.Equal(t, active.ShortID, activePayload.ShortID)
	assert.Equal(t, active.Title, activePayload.Title)
	assert.Equal(t, active.Body, activePayload.Body)
	assert.Equal(t, active.Author, activePayload.Author)
	require.NotNil(t, activePayload.Owner)
	assert.Equal(t, owner, *activePayload.Owner)
	require.NotNil(t, activePayload.AssignmentExpiresOn)
	assert.Equal(t, active.AssignmentExpiresOn.UTC().Format(db.EventTimestampFormat), *activePayload.AssignmentExpiresOn)
	require.NotNil(t, activePayload.Priority)
	assert.Equal(t, priority, *activePayload.Priority)
	assert.Equal(t, "open", activePayload.Status)
	assert.JSONEq(t, `{"definitely_not_a_key":"yellow"}`, string(activePayload.Metadata))
	assert.Equal(t, []string{"area:db"}, activePayload.Labels)
	require.Len(t, activePayload.Comments, 1)
	assert.Equal(t, comment.UID, activePayload.Comments[0].CommentUID)
	assert.Equal(t, "baseline comment", activePayload.Comments[0].Body)
	require.Len(t, activePayload.Links, 1)
	assert.Equal(t, "related", activePayload.Links[0].Type)
	assert.Equal(t, deleted.UID, activePayload.Links[0].ToIssueUID)

	deletedPayload := unmarshalPayload[federationSnapshotPayload](t, snapshots[deleted.UID].Payload)
	assert.Equal(t, deleted.UID, deletedPayload.UID)
	require.NotNil(t, deletedPayload.DeletedAt)

	_, postEnableEvent, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "post baseline",
		Author:    "dave",
	})
	require.NoError(t, err)
	assert.True(t,
		postEnableEvent.HLCPhysicalMS > enableEvent.HLCPhysicalMS ||
			(postEnableEvent.HLCPhysicalMS == enableEvent.HLCPhysicalMS &&
				postEnableEvent.HLCCounter > enableEvent.HLCCounter),
		"post-baseline event must sort after baseline boundary",
	)
}

func assertFederationBindingColumn(t *testing.T, d *sqlitestore.Store, column string) {
	t.Helper()
	var n int
	err := d.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM pragma_table_info('federation_bindings') WHERE name = ?`,
		column,
	).Scan(&n)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "missing federation_bindings.%s", column)
}

func assertFederationSyncStatusColumn(t *testing.T, d *sqlitestore.Store, column string) {
	t.Helper()
	var n int
	err := d.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM pragma_table_info('federation_sync_status') WHERE name = ?`,
		column,
	).Scan(&n)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "missing federation_sync_status.%s", column)
}

func assertFederationQuarantineColumn(t *testing.T, d *sqlitestore.Store, column string) {
	t.Helper()
	var n int
	err := d.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM pragma_table_info('federation_quarantine') WHERE name = ?`,
		column,
	).Scan(&n)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "missing federation_quarantine.%s", column)
}

func assertTimeEqual(t *testing.T, want, got time.Time) {
	t.Helper()
	assert.True(t, want.Equal(got), "want %s, got %s", want, got)
}

func assertTimePtrEqual(t *testing.T, want time.Time, got *time.Time) {
	t.Helper()
	require.NotNil(t, got)
	assert.True(t, want.Equal(*got), "want %s, got %s", want, *got)
}

func TestInsertRemoteEventPreservesPortableFieldsAndDedupe(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issueUID := newTestUID(t)
	remoteProjectUID := p.UID
	ev := remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil,
		"issue.snapshot", "remote-agent", 100, `{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"remote","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)

	inserted, err := d.InsertRemoteEvent(ctx, p.ID, ev)
	require.NoError(t, err)
	assert.True(t, inserted)

	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "project.created", events[0].Type)
	got := events[1]
	assert.NotZero(t, got.ID)
	assert.Equal(t, ev.EventUID, got.UID)
	assert.Equal(t, ev.OriginInstanceUID, got.OriginInstanceUID)
	assert.Equal(t, ev.ProjectUID, got.ProjectUID)
	assert.Equal(t, ev.ProjectName, got.ProjectName)
	require.NotNil(t, got.IssueUID)
	assert.Equal(t, issueUID, *got.IssueUID)
	assert.Nil(t, got.IssueID)
	assert.Equal(t, ev.Type, got.Type)
	assert.Equal(t, ev.Actor, got.Actor)
	assert.JSONEq(t, string(ev.Payload), got.Payload)
	assert.Equal(t, ev.HLCPhysicalMS, got.HLCPhysicalMS)
	assert.Equal(t, ev.HLCCounter, got.HLCCounter)
	assert.Equal(t, ev.ContentHash, got.ContentHash)
	assert.Equal(t, ev.CreatedAt.UTC(), got.CreatedAt.UTC())

	inserted, err = d.InsertRemoteEvent(ctx, p.ID, ev)
	require.NoError(t, err)
	assert.False(t, inserted)
}

func TestInsertRemoteEventRejectsDuplicateUIDWithDifferentHash(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issueUID := newTestUID(t)
	remoteProjectUID := p.UID
	ev := remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil,
		"issue.snapshot", "remote-agent", 100, `{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"remote","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	inserted, err := d.InsertRemoteEvent(ctx, p.ID, ev)
	require.NoError(t, err)
	require.True(t, inserted)

	conflict := ev
	conflict.Actor = "other-agent"
	conflict.ContentHash = remoteEventHash(t, conflict)
	inserted, err = d.InsertRemoteEvent(ctx, p.ID, conflict)

	assert.False(t, inserted)
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrRemoteEventConflict)
}

func TestInsertRemoteEventRejectsContentHashMismatch(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issueUID := newTestUID(t)
	remoteProjectUID := p.UID
	ev := remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil,
		"issue.snapshot", "remote-agent", 100, `{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"remote","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	ev.ContentHash = strings.Repeat("0", 64)

	inserted, err := d.InsertRemoteEvent(ctx, p.ID, ev)

	assert.False(t, inserted)
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrRemoteEventHashMismatch)
	events, listErr := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, listErr)
	require.Len(t, events, 1)
	assert.Equal(t, "project.created", events[0].Type)
}

func TestIngestFederationEvents(t *testing.T) {
	t.Parallel()
	t.Run("empty batch succeeds with zero cursor", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)

		got, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
		})

		require.NoError(t, err)
		assert.Equal(t, db.FederationIngestResult{}, got)
	})

	t.Run("inserts valid foreign event and materializes", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, 100)

		got, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{{
				SourceEventID: 12,
				Event:         ev,
			}},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, got.Accepted)
		assert.Equal(t, 0, got.Duplicates)
		assert.Equal(t, int64(12), got.PushCursorEventID)
		assert.Equal(t, []string{ev.EventUID}, got.InsertedEventUIDs)

		events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
		require.NoError(t, err)
		require.Len(t, events, 3, "project.created + project.federation_enabled + ingested event")
		inserted := events[2]
		assert.NotEqual(t, int64(12), inserted.ID, "hub must assign its own local row id")
		assert.Equal(t, ev.EventUID, inserted.UID)
		assert.Equal(t, spokeUID, inserted.OriginInstanceUID)
		assert.Equal(t, ev.ContentHash, inserted.ContentHash)

		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "spoke work", issue.Title)
	})

	t.Run("accepts comment edit and updates projection", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID,
			Title:     "known",
			Author:    "agent",
		})
		require.NoError(t, err)
		comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{
			IssueID: issue.ID,
			Author:  "agent",
			Body:    "token=leaked",
		})
		require.NoError(t, err)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issue.UID, nil,
			"issue.comment_edited", 100,
			`{"comment_uid":"`+comment.UID+`","body":"[redacted]","edited_at":"2026-05-23T12:00:01.000Z"}`)

		got, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.NoError(t, err)
		assert.Equal(t, 1, got.Accepted)
		comments, err := d.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, comment.UID, comments[0].UID)
		assert.Equal(t, "[redacted]", comments[0].Body)
	})

	t.Run("accepts stale project name after hub rename", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		_, err := d.RenameProject(ctx, p.ID, "renamed")
		require.NoError(t, err)
		issueUID := newTestUID(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, 100)

		got, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, got.Accepted)
		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		assert.Equal(t, "spoke work", issue.Title)
	})

	t.Run("rejects hash mismatch before insert", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)
		ev.ContentHash = strings.Repeat("0", 64)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrRemoteEventHashMismatch)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects invalid source event cursor before insert", func(t *testing.T) {
		for _, sourceEventID := range []int64{0, -1} {
			t.Run(fmt.Sprintf("source_%d", sourceEventID), func(t *testing.T) {
				d, ctx, p, spokeUID := setupFederationIngestHub(t)
				ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)

				_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
					ProjectID:        p.ID,
					SpokeInstanceUID: spokeUID,
					Events:           []db.FederationIngestEvent{{SourceEventID: sourceEventID, Event: ev}},
				})

				require.Error(t, err)
				assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
				assertIngestedEventCount(ctx, t, d, p.ID, 0)
			})
		}
	})

	t.Run("rejects duplicate uid with different hash all or nothing", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, 100)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)

		conflict := first
		conflict.Actor = "other"
		conflict.ContentHash = remoteEventHash(t, conflict)
		newIssue := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 101)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 2, Event: conflict},
				{SourceEventID: 3, Event: newIssue},
			},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrRemoteEventConflict)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("duplicate same hash advances cursor without conflict", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 4, Event: first}},
		})
		require.NoError(t, err)

		retry, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 9, Event: first}},
		})

		require.NoError(t, err)
		assert.Equal(t, 0, retry.Accepted)
		assert.Equal(t, 1, retry.Duplicates)
		assert.Equal(t, int64(9), retry.PushCursorEventID)
		assert.Empty(t, retry.InsertedEventUIDs)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("mixed duplicate same hash and new event succeeds", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 4, Event: first}},
		})
		require.NoError(t, err)
		second := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 101)

		got, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 5, Event: first},
				{SourceEventID: 6, Event: second},
			},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, got.Accepted)
		assert.Equal(t, 1, got.Duplicates)
		assert.Equal(t, int64(6), got.PushCursorEventID)
		assert.Equal(t, []string{second.EventUID}, got.InsertedEventUIDs)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
	})

	t.Run("batch is all or nothing", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		valid := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)
		invalid := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 101)
		invalid.ProjectUID = newTestUID(t)
		invalid.ContentHash = remoteEventHash(t, invalid)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: valid},
				{SourceEventID: 2, Event: invalid},
			},
		})

		require.Error(t, err)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("target project must be enabled hub", func(t *testing.T) {
		d, ctx, p := setupTestProject(t)
		spokeUID := newTestUID(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrNotFound)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("accepted foreign HLC advances later hub local event", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		highHLC := time.Now().Add(10 * time.Second).UnixMilli()
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, highHLC)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})
		require.NoError(t, err)

		local, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID,
			Title:     "hub local",
			Author:    "hub",
		})
		require.NoError(t, err)

		events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 20})
		require.NoError(t, err)
		var localEvent db.Event
		for _, got := range events {
			if got.IssueUID != nil && *got.IssueUID == local.UID {
				localEvent = got
				break
			}
		}
		require.NotZero(t, localEvent.ID)
		assert.True(t,
			localEvent.HLCPhysicalMS > ev.HLCPhysicalMS ||
				(localEvent.HLCPhysicalMS == ev.HLCPhysicalMS && localEvent.HLCCounter > ev.HLCCounter),
			"local event HLC %#v must sort after accepted foreign HLC %#v", localEvent, ev)
	})
}

func TestIngestFederationEventsDefersUnknownLinkPeer(t *testing.T) {
	t.Parallel()
	d, ctx, project, spokeUID := setupFederationIngestHub(t)
	issueUID := newTestUID(t)
	peerUID := newTestUID(t)
	event := ingestEventWithPayload(t, project.UID, project.Name, spokeUID, &issueUID, nil,
		"issue.created", 100,
		`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"subject","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+peerUID+`","author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)

	result, err := d.IngestFederationEvents(ctx, ingestParams(project.ID, spokeUID, event))

	require.NoError(t, err)
	assert.Equal(t, 1, result.Accepted)
	issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	links, err := d.LinksByIssue(ctx, issue.ID)
	require.NoError(t, err)
	assert.Empty(t, links, "the peer is unresolved, so the edge must stay absent")
}

func TestIngestFederationEventsDeferredPeerDoesNotBecomeKnownPrimary(t *testing.T) {
	t.Parallel()
	d, ctx, project, spokeUID := setupFederationIngestHub(t)
	primaryUID := newTestUID(t)
	peerUID := newTestUID(t)
	create := ingestIssueCreatedEvent(t, project.UID, project.Name, spokeUID, primaryUID, 100)
	_, err := d.IngestFederationEvents(ctx, ingestParams(project.ID, spokeUID, create))
	require.NoError(t, err)

	link := ingestEventWithPayload(t, project.UID, project.Name, spokeUID, &primaryUID, &peerUID,
		"issue.linked", 101,
		`{"issue_uid":"`+primaryUID+`","from_uid":"`+primaryUID+`","to_uid":"`+peerUID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        project.ID,
		SpokeInstanceUID: spokeUID,
		Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: link}},
	})
	require.NoError(t, err)
	_, err = d.IssueByUID(ctx, peerUID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)

	update := ingestEventWithPayload(t, project.UID, project.Name, spokeUID, &peerUID, nil,
		"issue.updated", 102,
		`{"issue_uid":"`+peerUID+`","title":"phantom","updated_at":"2026-05-23T12:01:00.000Z"}`)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        project.ID,
		SpokeInstanceUID: spokeUID,
		Events:           []db.FederationIngestEvent{{SourceEventID: 3, Event: update}},
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
	assertIngestedEventCount(ctx, t, d, project.ID, 2)
	_, err = d.IssueByUID(ctx, peerUID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestIngestFederationEventsConvergesCircularCrossProjectLinks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	_, err := d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	firstIssueUID := newTestUID(t)
	secondIssueUID := newTestUID(t)
	first := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssueUID, nil, "issue.created", 100,
		`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+secondIssueUID+`","author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	firstResult, err := d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, first))
	require.NoError(t, err)
	assert.Equal(t, 1, firstResult.Accepted)
	assertRowCount(ctx, t, d, 0, "link waits for peer issue",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)

	second := ingestEventWithPayload(t, secondProject.UID, secondProject.Name, spokeUID,
		&secondIssueUID, nil, "issue.created", 101,
		`{"uid":"`+secondIssueUID+`","short_id":"`+shortID(secondIssueUID)+`","title":"second","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+firstIssueUID+`","incoming":true,"author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	secondResult, err := d.IngestFederationEvents(ctx, ingestParams(secondProject.ID, spokeUID, second))
	require.NoError(t, err)
	assert.Equal(t, 1, secondResult.Accepted)
	assertRowCount(ctx, t, d, 1, "deferred cross-project link materialized",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)

	unlink := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssueUID, &secondIssueUID, "issue.unlinked", 102,
		`{"issue_uid":"`+firstIssueUID+`","from_uid":"`+firstIssueUID+`","to_uid":"`+secondIssueUID+`","link_from_uid":"`+firstIssueUID+`","link_to_uid":"`+secondIssueUID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        firstProject.ID,
		SpokeInstanceUID: spokeUID,
		Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: unlink}},
	})
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "cross-project unlink reconciled",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)
}

func TestIngestFederationEventsRejectsDeferredCrossProjectParentCycle(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	_, err := d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	firstIssueUID := newTestUID(t)
	secondIssueUID := newTestUID(t)
	first := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssueUID, nil, "issue.created", 100,
		`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"parent","to_issue_uid":"`+secondIssueUID+`","author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, first))
	require.NoError(t, err)

	second := ingestEventWithPayload(t, secondProject.UID, secondProject.Name, spokeUID,
		&secondIssueUID, nil, "issue.created", 101,
		`{"uid":"`+secondIssueUID+`","short_id":"`+shortID(secondIssueUID)+`","title":"second","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"parent","to_issue_uid":"`+firstIssueUID+`","author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(secondProject.ID, spokeUID, second))

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
	assertRowCount(ctx, t, d, 0, "invalid parent cycle is not materialized",
		`SELECT count(*) FROM links WHERE type = 'parent'`)
}

func TestIngestFederationEventsUnlinksDirectionalEdgeThroughDestination(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	_, err := d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	firstIssueUID := newTestUID(t)
	secondIssueUID := newTestUID(t)
	first := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssueUID, nil, "issue.created", 100,
		`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"spoke","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+secondIssueUID+`","author":"spoke"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, first))
	require.NoError(t, err)
	second := ingestIssueCreatedEvent(t, secondProject.UID, secondProject.Name, spokeUID, secondIssueUID, 101)
	_, err = d.IngestFederationEvents(ctx, ingestParams(secondProject.ID, spokeUID, second))
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "directional edge materialized",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)

	unlink := ingestEventWithPayload(t, secondProject.UID, secondProject.Name, spokeUID,
		&secondIssueUID, &firstIssueUID, "issue.unlinked", 102,
		`{"issue_uid":"`+secondIssueUID+`","from_uid":"`+secondIssueUID+`","to_uid":"`+firstIssueUID+`","link_from_uid":"`+firstIssueUID+`","link_to_uid":"`+secondIssueUID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID:        secondProject.ID,
		SpokeInstanceUID: spokeUID,
		Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: unlink}},
	})

	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "destination-side unlink removes storage-oriented edge",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)
}

func TestEnableProjectFederationReconcilesDeferredGroupLinks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID,
		Title:     "first",
		Author:    "tester",
	})
	require.NoError(t, err)
	secondIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: secondProject.ID,
		Title:     "second",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	link := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssue.UID, &secondIssue.UID, "issue.linked", 100,
		`{"issue_uid":"`+firstIssue.UID+`","from_uid":"`+firstIssue.UID+`","to_uid":"`+secondIssue.UID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, link))
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "link waits for standalone peer project",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, secondIssue.UID)

	_, err = d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "enabling peer reconciles deferred link",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, secondIssue.UID)
}

func TestEnableProjectFederationPreservesLinkCreatedAtAndIssueRevisions(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	project := createProject(ctx, t, d, "spoke-project")

	root, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "root", Author: "worker",
	})
	require.NoError(t, err)
	child, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "child", Author: "worker",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
	})
	require.NoError(t, err)
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "peer", Author: "worker",
		Links: []db.InitialLink{
			{Type: "blocks", ToNumber: root.ID},
			{Type: "related", ToNumber: child.ID},
		},
	})
	require.NoError(t, err)

	// Trailing-zero milliseconds (.120Z, .000Z) are produced by SQLite's
	// strftime('%Y-%m-%dT%H:%M:%fZ','now') default on 10% of rows; nanoseconds
	// come from historical imports/snapshots.
	wantDates := map[string]string{
		"parent":  "2026-05-23T12:00:00.120Z",
		"blocks":  "2026-05-23T12:00:00.000Z",
		"related": "2026-04-01T09:10:11.123456789Z",
	}
	for typ, ts := range wantDates {
		res, execErr := d.ExecContext(ctx, `UPDATE links SET created_at = ? WHERE type = ?`, ts, typ)
		require.NoError(t, execErr)
		affected, affErr := res.RowsAffected()
		require.NoError(t, affErr)
		require.Equal(t, int64(1), affected)
	}

	rootBefore, err := d.IssueByID(ctx, root.ID)
	require.NoError(t, err)
	childBefore, err := d.IssueByID(ctx, child.ID)
	require.NoError(t, err)
	peerBefore, err := d.IssueByID(ctx, peer.ID)
	require.NoError(t, err)

	binding, err := d.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)

	rootAfter, err := d.IssueByID(ctx, root.ID)
	require.NoError(t, err)
	childAfter, err := d.IssueByID(ctx, child.ID)
	require.NoError(t, err)
	peerAfter, err := d.IssueByID(ctx, peer.ID)
	require.NoError(t, err)
	assert.Equal(t, rootBefore.Revision, rootAfter.Revision, "EnableProjectFederation must not bump root revision")
	assert.Equal(t, childBefore.Revision, childAfter.Revision, "EnableProjectFederation must not bump child revision")
	assert.Equal(t, peerBefore.Revision, peerAfter.Revision, "EnableProjectFederation must not bump peer revision")

	// Stored links.created_at text and snapshot link created_at must remain exact.
	for typ, want := range wantDates {
		var stored string
		require.NoError(t, d.QueryRowContext(ctx, `SELECT CAST(created_at AS TEXT) FROM links WHERE type = ?`, typ).Scan(&stored))
		assert.Equal(t, want, stored, "stored %s link created_at", typ)
	}
	events, err := d.EventsAfter(ctx, db.EventsAfterParams{
		ProjectID: project.ID, AfterID: binding.ReplayHorizonEventID, Limit: 100,
	})
	require.NoError(t, err)
	gotSnapshotDates := map[string]string{}
	for _, ev := range events {
		if ev.Type != "issue.snapshot" {
			continue
		}
		var doc db.IssueDocumentPayload
		require.NoError(t, json.Unmarshal([]byte(ev.Payload), &doc))
		for _, lk := range doc.Links {
			gotSnapshotDates[lk.Type] = lk.CreatedAt
		}
	}
	assert.Equal(t, wantDates, gotSnapshotDates, "snapshot links must preserve exact created_at text")

	// Re-enabling and materializing must also leave revisions untouched.
	_, err = d.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	require.NoError(t, d.MaterializeFederatedProject(ctx, project.ID))
	rootFinal, err := d.IssueByID(ctx, root.ID)
	require.NoError(t, err)
	assert.Equal(t, rootBefore.Revision, rootFinal.Revision)
}

func TestEnableProjectFederationRejectsUnparseableLinkCreatedAt(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	project := createProject(ctx, t, d, "spoke-project")
	root, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "root", Author: "worker",
	})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "child", Author: "worker",
		Links: []db.InitialLink{{Type: "parent", ToNumber: root.ID}},
	})
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `UPDATE links SET created_at = 'garbage' WHERE type = 'parent'`)
	require.NoError(t, err)

	_, err = d.EnableProjectFederation(ctx, project.ID, "worker")
	require.ErrorContains(t, err, `"garbage"`)
}

func TestFederationMembershipDestinationFirstPreservesIncomingLink(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"hub enable", "spoke adoption"} {
		for _, kind := range []string{"blocks", "parent"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				d := openTestDB(t)
				ctx := t.Context()
				firstProject := createProject(ctx, t, d, "spoke-project")
				secondProject := createProject(ctx, t, d, "peer-project")
				firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: firstProject.ID,
					Title:     "first",
					Author:    "tester",
				})
				require.NoError(t, err)
				secondIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: secondProject.ID,
					Title:     "second",
					Author:    "tester",
				})
				require.NoError(t, err)
				_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
					FromIssueID: firstIssue.ID,
					ToIssueID:   secondIssue.ID,
					Type:        kind,
					Author:      "tester",
				}, db.LinkEventParams{
					EventType:    "issue.linked",
					EventIssueID: firstIssue.ID,
					FromShortID:  firstIssue.ShortID,
					FromUID:      firstIssue.UID,
					ToShortID:    secondIssue.ShortID,
					ToUID:        secondIssue.UID,
					Actor:        "tester",
				})
				require.NoError(t, err)

				enroll := func(project db.Project, hubProjectID int64) {
					t.Helper()
					if mode == "hub enable" {
						_, err := d.EnableProjectFederation(ctx, project.ID, "tester")
						require.NoError(t, err)
						return
					}
					_, err := d.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
						ProjectID:            project.ID,
						HubURL:               "https://hub.example",
						HubProjectID:         hubProjectID,
						HubProjectUID:        newTestUID(t),
						ReplayHorizonEventID: 10,
						Actor:                "bound-agent",
					})
					require.NoError(t, err)
				}

				enroll(secondProject, 42)
				if kind == "parent" {
					want := 0
					if mode == "hub enable" {
						want = 1
					}
					assertRowCount(ctx, t, d, want, "incoming parent link in the destination snapshot",
						`SELECT count(*) FROM events, json_each(events.payload, '$.links') AS link
				  WHERE events.type = 'issue.snapshot' AND events.issue_uid = ?
				    AND json_extract(link.value, '$.type') = 'parent'`, secondIssue.UID)
				}
				enroll(firstProject, 41)
				assertRowCount(ctx, t, d, 1, "source enrollment preserves the link",
					`SELECT count(*) FROM links
					  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = ?`,
					firstIssue.UID, secondIssue.UID, kind)
			})
		}
	}
}

func TestFederationMembershipDifferentOriginsRemoveLocalBoundaryLink(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	peerProject := createProject(ctx, t, d, "peer-project")
	firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID,
		Title:     "first",
		Author:    "tester",
	})
	require.NoError(t, err)
	peerIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: peerProject.ID,
		Title:     "peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: firstIssue.ID,
		ToIssueID:   peerIssue.ID,
		Type:        "blocks",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: firstIssue.ID,
		FromShortID:  firstIssue.ShortID,
		FromUID:      firstIssue.UID,
		ToShortID:    peerIssue.ShortID,
		ToUID:        peerIssue.UID,
		Actor:        "tester",
	})
	require.NoError(t, err)

	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     firstProject.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub-a.example",
		HubProjectID:  41,
		HubProjectUID: firstProject.UID,
		Enabled:       true,
	})
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "first enrollment preserves link to standalone peer",
		`SELECT count(*) FROM links WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, peerIssue.UID)

	_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     peerProject.ID,
		Role:          db.FederationRoleSpoke,
		HubURL:        "https://hub-b.example",
		HubProjectID:  42,
		HubProjectUID: peerProject.UID,
		Enabled:       true,
	})
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "incompatible peer enrollment removes boundary link",
		`SELECT count(*) FROM links WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, peerIssue.UID)
}

func TestUpsertFederationBindingReconcilesChangedGroupMembership(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	standaloneProject := createProject(ctx, t, d, "standalone-project")
	firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID,
		Title:     "first",
		Author:    "tester",
	})
	require.NoError(t, err)
	secondIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: secondProject.ID,
		Title:     "second",
		Author:    "tester",
	})
	require.NoError(t, err)
	secondSibling, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: secondProject.ID,
		Title:     "second sibling",
		Author:    "tester",
	})
	require.NoError(t, err)
	standaloneIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: standaloneProject.ID,
		Title:     "standalone",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)
	secondBinding, err := d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	link := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssue.UID, &secondIssue.UID, "issue.linked", 100,
		`{"issue_uid":"`+firstIssue.UID+`","from_uid":"`+firstIssue.UID+`","to_uid":"`+secondIssue.UID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, link))
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "link exists while both projects are enabled",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, secondIssue.UID)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: firstIssue.ID,
		ToIssueID:   standaloneIssue.ID,
		Type:        "related",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: firstIssue.ID,
		FromShortID:  firstIssue.ShortID,
		FromUID:      firstIssue.UID,
		ToShortID:    standaloneIssue.ShortID,
		ToUID:        standaloneIssue.UID,
		Actor:        "tester",
	})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: secondIssue.ID,
		ToIssueID:   secondSibling.ID,
		Type:        "related",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: secondIssue.ID,
		FromShortID:  secondIssue.ShortID,
		FromUID:      secondIssue.UID,
		ToShortID:    secondSibling.ShortID,
		ToUID:        secondSibling.UID,
		Actor:        "tester",
	})
	require.NoError(t, err)

	_, err = d.UpsertFederationBinding(ctx, secondBinding)
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "no-op upsert preserves unrelated standalone boundary",
		`SELECT count(*) FROM links WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'related'`,
		firstIssue.UID, standaloneIssue.UID)

	secondBinding.Enabled = false
	_, err = d.UpsertFederationBinding(ctx, secondBinding)
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "disabling peer removes old group projection",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, secondIssue.UID)
	assertRowCount(ctx, t, d, 1, "disabling peer preserves unrelated standalone boundary",
		`SELECT count(*) FROM links WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'related'`,
		firstIssue.UID, standaloneIssue.UID)
	assertRowCount(ctx, t, d, 1, "disabling peer preserves detached same-project link",
		`SELECT count(*) FROM links WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'related'`,
		secondIssue.UID, secondSibling.UID)

	secondBinding.Enabled = true
	_, err = d.UpsertFederationBinding(ctx, secondBinding)
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "re-enabling peer restores deferred link",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssue.UID, secondIssue.UID)
}

func TestIngestFederationEvents_Validation(t *testing.T) {
	t.Parallel()
	t.Run("rejects project uid mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		ev := ingestIssueCreatedEvent(t, newTestUID(t), p.Name, spokeUID, newTestUID(t), 100)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects origin mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, newTestUID(t), newTestUID(t), 100)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects bound actor issue.created payload author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.created", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"bad","body":"","author":"mallory","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "wesm"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "wesm",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects bound actor issue.created embedded comment author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.created", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"bad","body":"","author":"wesm","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","comments":[{"comment_uid":"`+newTestUID(t)+`","author":"mallory","body":"spoofed","created_at":"2026-05-23T12:00:00.000Z"}]}`)
		ev.Actor = "wesm"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "wesm",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects bound actor issue.created embedded link author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		peerUID := newTestUID(t)
		peer := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &peerUID, nil,
			"issue.created", 100,
			`{"uid":"`+peerUID+`","short_id":"`+shortID(peerUID)+`","title":"peer","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		peer.Actor = "bound-agent"
		peer.ContentHash = remoteEventHash(t, peer)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.created", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"bad","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+peerUID+`","author":"spoofed-agent"}]}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: peer},
				{SourceEventID: 2, Event: ev},
			},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("rejects bound actor issue.commented payload author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID,
			Title:     "known",
			Author:    "wesm",
		})
		require.NoError(t, err)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issue.UID, nil,
			"issue.commented", 100,
			`{"issue_uid":"`+issue.UID+`","comment_uid":"`+newTestUID(t)+`","author":"mallory","body":"spoofed","created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "wesm"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "wesm",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		comments, err := d.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		assert.Empty(t, comments)
	})

	t.Run("rejects bound actor issue.snapshot first batch payload author mismatch without adoption intent", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"forged","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("allows bound actor issue.snapshot bootstrap historical payload author", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		token := "snapshot-adoption-payload-token"
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        token,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"historical","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)
		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-agent", issue.Author)
		authorized, err := d.AuthorizeFederationToken(ctx, token, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	})

	t.Run("allows bound actor issue.snapshot bootstrap historical comment author", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        "snapshot-adoption-comment-token",
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		commentUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"historical","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","comments":[{"comment_uid":"`+commentUID+`","author":"historical-commenter","body":"historical comment","created_at":"2026-05-23T12:00:00.000Z"}]}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)
		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		comments, err := d.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, commentUID, comments[0].UID)
		assert.Equal(t, "historical-commenter", comments[0].Author)
	})

	t.Run("allows bound actor issue.snapshot bootstrap historical link author", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        "snapshot-adoption-link-token",
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		peerUID := newTestUID(t)
		subjectUID := newTestUID(t)
		peer := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &peerUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+peerUID+`","short_id":"`+shortID(peerUID)+`","title":"peer","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		peer.Actor = "bound-agent"
		peer.ContentHash = remoteEventHash(t, peer)
		subject := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &subjectUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+subjectUID+`","short_id":"`+shortID(subjectUID)+`","title":"subject","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+peerUID+`","author":"historical-linker"}]}`)
		subject.Actor = "bound-agent"
		subject.ContentHash = remoteEventHash(t, subject)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: peer},
				{SourceEventID: 2, Event: subject},
			},
		})

		require.NoError(t, err)
		assert.Equal(t, 2, res.Accepted)
		subjectIssue, err := d.IssueByUID(ctx, subjectUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		links, err := d.LinksByIssue(ctx, subjectIssue.ID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		assert.Equal(t, "historical-linker", links[0].Author)
	})

	t.Run("allows adoption project metadata before historical author snapshots", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "metadata", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		metadata := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, nil, nil,
			"project.metadata_updated", 100,
			`{"project_uid":"`+p.UID+`","diff":{"area":{"from":null,"to":"docs"}}}`)
		metadata.Actor = "bound-agent"
		metadata.ContentHash = remoteEventHash(t, metadata)
		issueUID := newTestUID(t)
		commentUID := newTestUID(t)
		snapshot := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"historical","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","comments":[{"comment_uid":"`+commentUID+`","author":"historical-commenter","body":"historical comment","created_at":"2026-05-23T12:00:00.000Z"}]}`)
		snapshot.Actor = "bound-agent"
		snapshot.ContentHash = remoteEventHash(t, snapshot)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: metadata},
				{SourceEventID: 2, Event: snapshot},
			},
		})

		require.NoError(t, err)
		assert.Equal(t, 2, res.Accepted)
		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-agent", issue.Author)
		comments, err := d.CommentsByIssue(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, "historical-commenter", comments[0].Author)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	})

	t.Run("consumes adoption marker after terminal metadata-only baseline", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "metadata", "only"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		metadata := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, nil, nil,
			"project.metadata_updated", 100,
			`{"project_uid":"`+p.UID+`","diff":{"area":{"from":null,"to":"docs"}}}`)
		metadata.Actor = "bound-agent"
		metadata.ContentHash = remoteEventHash(t, metadata)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: metadata}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"forged","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	})

	t.Run("does not reopen adoption authors after prior baseline events", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		firstMarker := strings.Join([]string{"snapshot", "adoption", "first", "marker"}, "-")
		firstEnrollment, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        firstMarker,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"historical","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          firstEnrollment.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)

		secondMarker := strings.Join([]string{"snapshot", "adoption", "second", "marker"}, "-")
		secondEnrollment, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        secondMarker,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"forged","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           secondEnrollment.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("consumes split adoption marker after baseline snapshots", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "bounded", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"historical","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"forged","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("preserves adoption authors across chunked snapshot baseline", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "chunked", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		secondUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+secondUID+`","author":"historical-linker"}]}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+secondUID+`","short_id":"`+shortID(secondUID)+`","title":"second","body":"","author":"second-historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		second.Actor = "bound-agent"
		second.ContentHash = remoteEventHash(t, second)

		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.True(t, authorized.AllowAdoptionSnapshotAuthors)
		firstIssue, err := d.IssueByUID(ctx, firstUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-agent", firstIssue.Author)
		links, err := d.LinksByIssue(ctx, firstIssue.ID)
		require.NoError(t, err)
		assert.Empty(t, links)

		secondRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, secondRes.Accepted)
		authorized, err = d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		secondIssue, err := d.IssueByUID(ctx, secondUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "second-historical-agent", secondIssue.Author)
		links, err = d.LinksByIssue(ctx, firstIssue.ID)
		require.NoError(t, err)
		require.Len(t, links, 1)
		assert.Equal(t, "historical-linker", links[0].Author)
	})

	t.Run("preserves continuation snapshot payload and bound event actor", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "continuation", "author"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		secondUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)

		second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+secondUID+`","short_id":"`+shortID(secondUID)+`","title":"second","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		second.Actor = "bound-agent"
		second.ContentHash = remoteEventHash(t, second)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
		})

		require.NoError(t, err)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
		firstIssue, err := d.IssueByUID(ctx, firstUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-agent", firstIssue.Author)
		secondIssue, err := d.IssueByUID(ctx, secondUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "spoofed-agent", secondIssue.Author)
		var storedPayload, storedActor string
		require.NoError(t, d.QueryRowContext(ctx,
			`SELECT payload, actor FROM events WHERE uid = ?`, second.EventUID).Scan(&storedPayload, &storedActor))
		assert.JSONEq(t, string(second.Payload), storedPayload)
		assert.Equal(t, "bound-agent", storedActor)
	})

	t.Run("rejects null continuation adoption snapshot entries", func(t *testing.T) {
		cases := []struct {
			name       string
			entryField string
			payload    string
		}{
			{
				name:       "comments",
				entryField: "comments",
				payload:    `{"uid":"%s","short_id":"%s","title":"second","body":"","author":"spoofed-agent","status":"open","metadata":{},"comments":[null],"created_at":"2026-05-23T12:00:00.000Z"}`,
			},
			{
				name:       "links",
				entryField: "links",
				payload:    `{"uid":"%s","short_id":"%s","title":"second","body":"","author":"spoofed-agent","status":"open","metadata":{},"links":[null],"created_at":"2026-05-23T12:00:00.000Z"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				d, ctx, p, spokeUID := setupFederationIngestHub(t)
				markerValue := strings.Join([]string{"snapshot", "adoption", tc.name, "null"}, "-")
				created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
					Token:                        markerValue,
					SpokeInstanceUID:             spokeUID,
					ProjectID:                    &p.ID,
					Capabilities:                 "push",
					Actor:                        "bound-agent",
					AllowAdoptionSnapshotAuthors: true,
				})
				require.NoError(t, err)
				firstUID := newTestUID(t)
				first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
					"issue.snapshot", 100,
					`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
				first.Actor = "bound-agent"
				first.ContentHash = remoteEventHash(t, first)
				_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
					ProjectID:                        p.ID,
					FederationEnrollmentID:           created.Enrollment.ID,
					SpokeInstanceUID:                 spokeUID,
					BoundActor:                       "bound-agent",
					AllowSnapshotAuthorPreservation:  true,
					AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
					AdoptionBaselineEndSourceEventID: 2,
					Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
				})
				require.NoError(t, err)

				secondUID := newTestUID(t)
				payload := fmt.Sprintf(tc.payload, secondUID, shortID(secondUID))
				second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
					"issue.snapshot", 100, payload)
				second.Actor = "bound-agent"
				second.ContentHash = remoteEventHash(t, second)
				var ingestErr error
				require.NotPanics(t, func() {
					_, ingestErr = d.IngestFederationEvents(ctx, db.FederationIngestParams{
						ProjectID:                        p.ID,
						FederationEnrollmentID:           created.Enrollment.ID,
						SpokeInstanceUID:                 spokeUID,
						BoundActor:                       "bound-agent",
						AllowSnapshotAuthorPreservation:  true,
						AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
						AdoptionBaselineEndSourceEventID: 2,
						Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
					})
				})
				require.Error(t, ingestErr)
				assert.ErrorIs(t, ingestErr, db.ErrFederationIngestValidation)
				assert.Contains(t, ingestErr.Error(), tc.entryField)
				assertIngestedEventCount(ctx, t, d, p.ID, 1)
			})
		}
	})

	t.Run("treats completed adoption baseline retry as duplicate only", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "terminal", "retry"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)

		secondUID := newTestUID(t)
		second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+secondUID+`","short_id":"`+shortID(secondUID)+`","title":"second","body":"","author":"second-historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		second.Actor = "bound-agent"
		second.ContentHash = remoteEventHash(t, second)
		completeParams := db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
		}
		res, err := d.IngestFederationEvents(ctx, completeParams)
		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)
		secondIssue, err := d.IssueByUID(ctx, secondUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "second-historical-agent", secondIssue.Author)

		retryParams := completeParams
		retryParams.AllowSnapshotAuthorPreservation = false
		retryRes, err := d.IngestFederationEvents(ctx, retryParams)
		require.NoError(t, err)
		assert.Equal(t, 0, retryRes.Accepted)
		assert.Equal(t, 1, retryRes.Duplicates)
		assert.Equal(t, int64(2), retryRes.PushCursorEventID)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"fresh","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  false,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 3,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 3, Event: forged}},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
	})

	t.Run("rejects open adoption snapshot related envelope future reference", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "related", "future"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		missingUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, &missingUID,
			"issue.snapshot", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assert.Contains(t, err.Error(), "references unknown issue")
		assertIngestedEventCount(ctx, t, d, p.ID, 0)
	})

	t.Run("accepts complete adoption baseline with unresolved open chunk snapshot link", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "missing", "link"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		missingUID := newTestUID(t)
		secondUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+missingUID+`","author":"historical-linker"}]}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+secondUID+`","short_id":"`+shortID(secondUID)+`","title":"second","body":"","author":"second-historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		second.Actor = "bound-agent"
		second.ContentHash = remoteEventHash(t, second)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
		})

		require.NoError(t, err)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
	})

	t.Run("accepts metadata-only complete adoption baseline with unresolved open chunk snapshot link", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "metadata", "missing"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		missingUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+missingUID+`","author":"historical-linker"}]}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		metadata := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, nil, nil,
			"project.metadata_updated", 100,
			`{"project_uid":"`+p.UID+`","metadata":{"area":"docs"}}`)
		metadata.Actor = "bound-agent"
		metadata.ContentHash = remoteEventHash(t, metadata)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: metadata}},
		})

		require.NoError(t, err)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
	})

	t.Run("accepts deferred snapshot link when related envelope also mentions missing issue", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "related", "missing"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		missingUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, &missingUID,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+missingUID+`","author":"historical-linker"}]}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		metadata := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, nil, nil,
			"project.metadata_updated", 100,
			`{"project_uid":"`+p.UID+`","metadata":{"area":"docs"}}`)
		metadata.Actor = "bound-agent"
		metadata.ContentHash = remoteEventHash(t, metadata)
		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: metadata}},
		})

		require.NoError(t, err)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		assertIngestedEventCount(ctx, t, d, p.ID, 2)
	})

	t.Run("recovers v22 imported open adoption baseline without terminal cursor", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "legacy", "terminal"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		secondUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		_, err = d.ExecContext(ctx, `
			UPDATE federation_enrollments
			   SET allow_adoption_snapshot_authors = 1,
			       adoption_baseline_end_source_event_id = 0
			 WHERE id = ?`, created.Enrollment.ID)
		require.NoError(t, err)

		second := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &secondUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+secondUID+`","short_id":"`+shortID(secondUID)+`","title":"second","body":"","author":"second-historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		second.Actor = "bound-agent"
		second.ContentHash = remoteEventHash(t, second)
		secondRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineComplete,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: second}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, secondRes.Accepted)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		secondIssue, err := d.IssueByUID(ctx, secondUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "second-historical-agent", secondIssue.Author)
	})

	t.Run("leaves incomplete adoption baseline deferred but rejects unmarked snapshots", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "incomplete", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		futureUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+futureUID+`","author":"historical-linker"}]}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.True(t, authorized.AllowAdoptionSnapshotAuthors)
		var baselineOpen, nextSourceEventID, endSourceEventID int64
		require.NoError(t, d.QueryRowContext(ctx, `
				SELECT adoption_baseline_open, adoption_baseline_next_source_event_id,
				       adoption_baseline_end_source_event_id
				  FROM federation_enrollments
				 WHERE id = ?`, created.Enrollment.ID).Scan(&baselineOpen, &nextSourceEventID, &endSourceEventID))
		assert.Equal(t, int64(1), baselineOpen)
		assert.Equal(t, int64(2), nextSourceEventID)
		assert.Equal(t, int64(2), endSourceEventID)
		firstIssue, err := d.IssueByUID(ctx, firstUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		links, err := d.LinksByIssue(ctx, firstIssue.ID)
		require.NoError(t, err)
		assert.Empty(t, links)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"unmarked","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects adoption continuation outside original baseline boundary", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "boundary", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 3,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"outside-boundary","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 3,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assert.Contains(t, err.Error(), "outside recorded baseline boundary")
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("ignores legacy wildcard open adoption marker for project push", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		token := strings.Join([]string{"wildcard", "adoption", "open", "marker"}, "-")
		_, err := d.ExecContext(ctx, `
			INSERT INTO federation_enrollments(
			  token_hash, spoke_instance_uid, project_id, capabilities, bound_actor,
			  allow_adoption_snapshot_authors, adoption_baseline_open,
			  adoption_baseline_next_source_event_id, adoption_baseline_end_source_event_id
			)
			VALUES(?, ?, NULL, 'push', 'bound-agent', 1, 1, 2, 3)`,
			db.FederationTokenHash(token), spokeUID)
		require.NoError(t, err)
		authorized, err := d.AuthorizeFederationToken(ctx, token, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)

		issueUID := newTestUID(t)
		ev := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, 101)
		ev.Actor = "bound-agent"
		ev.Payload = jsontext.Value(`{"uid":"` + issueUID + `","short_id":"` + shortID(issueUID) + `","title":"normal","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.ContentHash = remoteEventHash(t, ev)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          authorized.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      authorized.Actor,
			AllowSnapshotAuthorPreservation: authorized.AllowAdoptionSnapshotAuthors,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}},
		})

		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects adoption open chunk at terminal source cursor", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "terminal", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"terminal-open","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 2,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects adoption open chunk with skipped source cursor", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "cursor", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstUID := newTestUID(t)
		first := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &firstUID, nil,
			"issue.snapshot", 100,
			`{"uid":"`+firstUID+`","short_id":"`+shortID(firstUID)+`","title":"first","body":"","author":"historical-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.Actor = "bound-agent"
		first.ContentHash = remoteEventHash(t, first)
		firstRes, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 4,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.Accepted)

		forgedUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &forgedUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+forgedUID+`","short_id":"`+shortID(forgedUID)+`","title":"skipped","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                        p.ID,
			FederationEnrollmentID:           created.Enrollment.ID,
			SpokeInstanceUID:                 spokeUID,
			BoundActor:                       "bound-agent",
			AllowSnapshotAuthorPreservation:  true,
			AdoptionBaseline:                 db.FederationAdoptionBaselineOpen,
			AdoptionBaselineEndSourceEventID: 4,
			Events:                           []db.FederationIngestEvent{{SourceEventID: 3, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("consumes adoption author marker on first accepted non-snapshot ingest", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		markerValue := strings.Join([]string{"snapshot", "adoption", "normal", "marker"}, "-")
		created, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
			Token:                        markerValue,
			SpokeInstanceUID:             spokeUID,
			ProjectID:                    &p.ID,
			Capabilities:                 "push",
			Actor:                        "bound-agent",
			AllowAdoptionSnapshotAuthors: true,
		})
		require.NoError(t, err)
		firstIssueUID := newTestUID(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, firstIssueUID, 100)
		first.Actor = "bound-agent"
		first.Payload = jsontext.Value(`{"uid":"` + firstIssueUID + `","short_id":"` + shortID(firstIssueUID) + `","title":"known","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.ContentHash = remoteEventHash(t, first)

		res, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.Accepted)
		authorized, err := d.AuthorizeFederationToken(ctx, markerValue, p.ID, "push")
		require.NoError(t, err)
		assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
		issueUID := newTestUID(t)
		forged := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"forged","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		forged.Actor = "bound-agent"
		forged.ContentHash = remoteEventHash(t, forged)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:                       p.ID,
			FederationEnrollmentID:          created.Enrollment.ID,
			SpokeInstanceUID:                spokeUID,
			BoundActor:                      "bound-agent",
			AllowSnapshotAuthorPreservation: true,
			Events:                          []db.FederationIngestEvent{{SourceEventID: 2, Event: forged}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects later bound actor issue.snapshot payload author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		firstIssueUID := newTestUID(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, firstIssueUID, 100)
		first.Actor = "bound-agent"
		first.Payload = jsontext.Value(`{"uid":"` + firstIssueUID + `","short_id":"` + shortID(firstIssueUID) + `","title":"known","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.ContentHash = remoteEventHash(t, first)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"forged","body":"","author":"spoofed-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects later bound actor issue.snapshot embedded comment author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		firstIssueUID := newTestUID(t)
		first := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, firstIssueUID, 100)
		first.Actor = "bound-agent"
		first.Payload = jsontext.Value(`{"uid":"` + firstIssueUID + `","short_id":"` + shortID(firstIssueUID) + `","title":"known","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		first.ContentHash = remoteEventHash(t, first)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: first}},
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		commentUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"forged","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","comments":[{"comment_uid":"`+commentUID+`","author":"spoofed-agent","body":"forged comment","created_at":"2026-05-23T12:00:00.000Z"}]}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects later bound actor issue.snapshot embedded link author mismatch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		peerUID := newTestUID(t)
		peer := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, peerUID, 100)
		peer.Actor = "bound-agent"
		peer.Payload = jsontext.Value(`{"uid":"` + peerUID + `","short_id":"` + shortID(peerUID) + `","title":"known","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
		peer.ContentHash = remoteEventHash(t, peer)
		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 1, Event: peer}},
		})
		require.NoError(t, err)
		issueUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.snapshot", 101,
			`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"forged","body":"","author":"bound-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z","links":[{"type":"related","to_issue_uid":"`+peerUID+`","author":"spoofed-agent"}]}`)
		ev.Actor = "bound-agent"
		ev.ContentHash = remoteEventHash(t, ev)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			BoundActor:       "bound-agent",
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: ev}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects project metadata payload for different project uid", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, nil, nil,
			"project.metadata_updated", 100,
			`{"project_uid":"`+newTestUID(t)+`","diff":{"area":{"from":null,"to":"db"}}}`)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
	})

	t.Run("rejects envelope and payload issue uid disagreement", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		envelopeUID := newTestUID(t)
		payloadUID := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &envelopeUID, nil,
			"issue.created", 100,
			`{"uid":"`+payloadUID+`","short_id":"`+shortID(payloadUID)+`","title":"bad","body":"","author":"spoke","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
	})

	t.Run("rejects non-create reference to unknown issue", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		unknown := newTestUID(t)
		ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &unknown, nil,
			"issue.updated", 100,
			`{"issue_uid":"`+unknown+`","title":"bad","updated_at":"2026-05-23T12:00:00.000Z"}`)

		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.Error(t, err)
	})

	t.Run("rejects link whose primary is not an endpoint", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		primaryUID := newTestUID(t)
		create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, primaryUID, 100)
		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, create))
		require.NoError(t, err)

		fromUID := newTestUID(t)
		toUID := newTestUID(t)
		link := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &primaryUID, &toUID,
			"issue.linked", 101,
			`{"issue_uid":"`+primaryUID+`","from_uid":"`+fromUID+`","to_uid":"`+toUID+`","type":"blocks"}`)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: link}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects related issue that is not the opposite endpoint", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		primaryUID := newTestUID(t)
		create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, primaryUID, 100)
		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, create))
		require.NoError(t, err)

		peerUID := newTestUID(t)
		unrelatedUID := newTestUID(t)
		link := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &primaryUID, &unrelatedUID,
			"issue.linked", 101,
			`{"issue_uid":"`+primaryUID+`","from_uid":"`+primaryUID+`","to_uid":"`+peerUID+`","type":"blocks"}`)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: link}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	t.Run("rejects alternate-only link endpoint fields", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		primaryUID := newTestUID(t)
		create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, primaryUID, 100)
		_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, create))
		require.NoError(t, err)

		peerUID := newTestUID(t)
		link := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &primaryUID, &peerUID,
			"issue.linked", 101,
			`{"issue_uid":"`+primaryUID+`","from_issue_uid":"`+primaryUID+`","to_issue_uid":"`+peerUID+`","type":"blocks"}`)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: link}},
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
		assertIngestedEventCount(ctx, t, d, p.ID, 1)
	})

	for _, tc := range []struct {
		name  string
		links string
	}{
		{
			name:  "rejects malformed snapshot links container",
			links: `{}`,
		},
		{
			name:  "rejects malformed snapshot link field",
			links: `[{"type":"blocks","to_issue_uid":"%s","incoming":"yes"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ctx, p, spokeUID := setupFederationIngestHub(t)
			issueUID := newTestUID(t)
			peerUID := newTestUID(t)
			links := tc.links
			if strings.Contains(links, "%s") {
				links = fmt.Sprintf(links, peerUID)
			}
			snapshot := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
				"issue.snapshot", 100,
				`{"uid":"`+issueUID+`","short_id":"`+shortID(issueUID)+`","title":"subject","body":"","author":"spoke","status":"open","metadata":{},"links":`+links+`,"created_at":"2026-05-23T12:00:00.000Z"}`)

			_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, snapshot))

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
			assertIngestedEventCount(ctx, t, d, p.ID, 0)
		})
	}

	for _, tc := range []struct {
		name         string
		payloadField string
	}{
		{
			name:         "rejects non-array links changed uid list",
			payloadField: `"blocks_added_uids":{}`,
		},
		{
			name:         "rejects null links changed uid list",
			payloadField: `"blocks_removed_uids":null`,
		},
		{
			name:         "rejects mixed links changed uid list",
			payloadField: `"related_added_uids":["%s",42]`,
		},
		{
			name:         "rejects non-string links changed parent uid",
			payloadField: `"parent_set_uid":42`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ctx, p, spokeUID := setupFederationIngestHub(t)
			primaryUID := newTestUID(t)
			create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, primaryUID, 100)
			_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, create))
			require.NoError(t, err)

			payloadField := tc.payloadField
			if strings.Contains(payloadField, "%s") {
				payloadField = fmt.Sprintf(payloadField, newTestUID(t))
			}
			changed := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &primaryUID, nil,
				"issue.links_changed", 101,
				`{"issue_uid":"`+primaryUID+`",`+payloadField+`,"updated_at":"2026-05-23T12:01:00.000Z"}`)

			_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID:        p.ID,
				SpokeInstanceUID: spokeUID,
				Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: changed}},
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
			assertIngestedEventCount(ctx, t, d, p.ID, 1)
		})
	}

	for _, tc := range []struct {
		name     string
		linkType string
		peerUID  func(*testing.T, string) string
	}{
		{
			name:     "rejects deferred link with unsupported type",
			linkType: "depends",
			peerUID:  func(t *testing.T, _ string) string { return newTestUID(t) },
		},
		{
			name:     "rejects deferred link with invalid peer uid",
			linkType: "blocks",
			peerUID:  func(*testing.T, string) string { return "not-an-issue-uid" },
		},
		{
			name:     "rejects deferred self link",
			linkType: "blocks",
			peerUID:  func(_ *testing.T, primaryUID string) string { return primaryUID },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, ctx, p, spokeUID := setupFederationIngestHub(t)
			primaryUID := newTestUID(t)
			create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, primaryUID, 100)
			_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, create))
			require.NoError(t, err)

			peerUID := tc.peerUID(t, primaryUID)
			link := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &primaryUID, &peerUID,
				"issue.linked", 101,
				`{"issue_uid":"`+primaryUID+`","from_uid":"`+primaryUID+`","to_uid":"`+peerUID+`","type":"`+tc.linkType+`"}`)

			_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
				ProjectID:        p.ID,
				SpokeInstanceUID: spokeUID,
				Events:           []db.FederationIngestEvent{{SourceEventID: 2, Event: link}},
			})

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
			assertIngestedEventCount(ctx, t, d, p.ID, 1)
		})
	}

	for _, eventType := range []string{"issue.created", "issue.snapshot"} {
		t.Run("rejects fresh "+eventType+" for known issue uid", func(t *testing.T) {
			d, ctx, p, spokeUID := setupFederationIngestHub(t)
			issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID,
				Title:     "hub-owned title",
				Author:    "hub-agent",
			})
			require.NoError(t, err)
			_, err = d.AcquireClaim(ctx, db.AcquireClaimParams{
				ProjectID: p.ID,
				IssueRef:  issue.ShortID,
				Principal: db.ClaimPrincipal{HolderInstanceUID: d.InstanceUID(), Holder: "hub-agent"},
				ClaimKind: "hard",
				Now:       time.Now().UTC(),
			})
			require.NoError(t, err)
			ev := remoteClaimWorkEvent(t, p, spokeUID, issue.UID, nil, eventType, "remote-agent")

			_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederationIngestValidation)
			got, err := d.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			assert.Equal(t, "hub-owned title", got.Title)
			assertEventCount(t, d, "claim.violated", 0)
		})
	}

	t.Run("allows non-create reference created earlier in batch", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		issueUID := newTestUID(t)
		create := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, issueUID, 100)
		update := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
			"issue.updated", 101,
			`{"issue_uid":"`+issueUID+`","title":"after create","updated_at":"2026-05-23T12:01:00.000Z"}`)

		_, err := d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: create},
				{SourceEventID: 2, Event: update},
			},
		})

		require.NoError(t, err)
		issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "after create", issue.Title)
	})

	t.Run("accepts related issue outside federation group without materializing edge", func(t *testing.T) {
		d, ctx, p, spokeUID := setupFederationIngestHub(t)
		foreignProject, err := d.CreateProject(ctx, "foreign")
		require.NoError(t, err)
		foreign, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: foreignProject.ID,
			Title:     "foreign",
			Author:    "tester",
		})
		require.NoError(t, err)
		base := ingestIssueCreatedEvent(t, p.UID, p.Name, spokeUID, newTestUID(t), 100)
		link := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, base.IssueUID, &foreign.UID,
			"issue.linked", 101,
			`{"type":"related","from_uid":"`+*base.IssueUID+`","to_uid":"`+foreign.UID+`"}`)

		_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID:        p.ID,
			SpokeInstanceUID: spokeUID,
			Events: []db.FederationIngestEvent{
				{SourceEventID: 1, Event: base},
				{SourceEventID: 2, Event: link},
			},
		})

		require.NoError(t, err)
		issue, err := d.IssueByUID(ctx, *base.IssueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		links, err := d.LinksByIssue(ctx, issue.ID)
		require.NoError(t, err)
		assert.Empty(t, links)
	})

	for _, eventType := range []string{"issue.moved", "recurrence.created", "recurrence.updated", "recurrence.deleted"} {
		t.Run("rejects "+eventType, func(t *testing.T) {
			d, ctx, p, spokeUID := setupFederationIngestHub(t)
			issueUID := newTestUID(t)
			ev := ingestEventWithPayload(t, p.UID, p.Name, spokeUID, &issueUID, nil,
				eventType, 100, `{"issue_uid":"`+issueUID+`"}`)

			_, err := d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

			require.Error(t, err)
		})
	}
}

func TestIngestClaimCloseReleasesLiveClaim(t *testing.T) {
	t.Parallel()
	t.Run("holder close releases and emits release", func(t *testing.T) {
		d, ctx, p, spokeUID, issue, _ := setupIngestClaimIssue(t)
		_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: p.ID,
			IssueRef:  issue.ShortID,
			Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "remote-agent"},
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID,
			remoteClaimWorkEvent(t, p, spokeUID, issue.UID, nil, "issue.closed", "remote-agent")))

		require.NoError(t, err)
		assertLiveClaimCount(t, d, issue.UID, 0)
		assertEventCount(t, d, "claim.released", 1)
		assertEventCount(t, d, "claim.violated", 0)
	})

	t.Run("non-holder close violates and still releases", func(t *testing.T) {
		d, ctx, p, spokeUID, issue, _ := setupIngestClaimIssue(t)
		_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: p.ID,
			IssueRef:  issue.ShortID,
			Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "holder"},
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)

		_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID,
			remoteClaimWorkEvent(t, p, spokeUID, issue.UID, nil, "issue.closed", "remote-agent")))

		require.NoError(t, err)
		assertLiveClaimCount(t, d, issue.UID, 0)
		assertEventCount(t, d, "claim.violated", 1)
		assertEventCount(t, d, "claim.released", 1)
	})

	t.Run("idempotent retry does not duplicate release", func(t *testing.T) {
		d, ctx, p, spokeUID, issue, _ := setupIngestClaimIssue(t)
		_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: p.ID,
			IssueRef:  issue.ShortID,
			Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "remote-agent"},
			ClaimKind: "hard",
			Now:       time.Now().UTC(),
		})
		require.NoError(t, err)
		ev := remoteClaimWorkEvent(t, p, spokeUID, issue.UID, nil, "issue.closed", "remote-agent")
		_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))
		require.NoError(t, err)

		_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID, ev))

		require.NoError(t, err)
		assertEventCount(t, d, "claim.released", 1)
	})
}

func TestIngestClaimViolationWorkMutationCoverage(t *testing.T) {
	t.Parallel()
	for _, eventType := range []string{
		"issue.updated", "issue.assigned", "issue.unassigned", "issue.assignment_renewed",
		"issue.assignment_expired",
		"issue.priority_set", "issue.priority_cleared",
		"issue.closed", "issue.reopened", "issue.soft_deleted", "issue.restored",
		"issue.labeled", "issue.unlabeled", "issue.linked", "issue.unlinked",
		"issue.links_changed", "issue.metadata_updated",
	} {
		t.Run(eventType, func(t *testing.T) {
			d, ctx, p, spokeUID, issue, peer := setupIngestClaimIssue(t)
			_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
				ProjectID: p.ID,
				IssueRef:  issue.ShortID,
				Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "holder"},
				ClaimKind: "hard",
				Now:       time.Now().UTC(),
			})
			require.NoError(t, err)

			_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID,
				remoteClaimWorkEvent(t, p, spokeUID, issue.UID, &peer.UID, eventType, "remote-agent")))

			require.NoError(t, err)
			assertEventCount(t, d, "claim.violated", 1)
		})
	}

	for _, eventType := range []string{"project.metadata_updated"} {
		t.Run(eventType, func(t *testing.T) {
			d, ctx, p, spokeUID, issue, peer := setupIngestClaimIssue(t)
			_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
				ProjectID: p.ID,
				IssueRef:  issue.ShortID,
				Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "holder"},
				ClaimKind: "hard",
				Now:       time.Now().UTC(),
			})
			require.NoError(t, err)

			_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID,
				remoteClaimWorkEvent(t, p, spokeUID, issue.UID, &peer.UID, eventType, "remote-agent")))

			require.NoError(t, err)
			assertEventCount(t, d, "claim.violated", 0)
		})
	}
}

func TestIngestClaimViolationAuditsCompatibleCrossProjectPeer(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: firstProject.ID,
		Title:     "first",
		Author:    "tester",
	})
	require.NoError(t, err)
	secondIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: secondProject.ID,
		Title:     "second",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, firstProject.ID, "tester")
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, secondProject.ID, "tester")
	require.NoError(t, err)
	_, err = d.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: secondProject.ID,
		IssueRef:  secondIssue.ShortID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: newTestUID(t), Holder: "holder"},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)

	spokeUID := newTestUID(t)
	link := ingestEventWithPayload(t, firstProject.UID, firstProject.Name, spokeUID,
		&firstIssue.UID, &secondIssue.UID, "issue.linked", 100,
		`{"issue_uid":"`+firstIssue.UID+`","from_uid":"`+firstIssue.UID+`","to_uid":"`+secondIssue.UID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(firstProject.ID, spokeUID, link))

	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "peer claim violation emitted in owning project",
		`SELECT count(*) FROM events
		  WHERE project_id = ? AND issue_uid = ? AND type = 'claim.violated'`,
		secondProject.ID, secondIssue.UID)
}

func TestIngestClaimViolationExpiresTimedClaimBeforeAudit(t *testing.T) {
	t.Parallel()
	d, ctx, p, spokeUID, issue, _ := setupIngestClaimIssue(t)
	_, err := d.AcquireClaim(ctx, db.AcquireClaimParams{
		ProjectID: p.ID,
		IssueRef:  issue.ShortID,
		Principal: db.ClaimPrincipal{HolderInstanceUID: spokeUID, Holder: "remote-agent"},
		ClaimKind: "timed",
		TTL:       time.Minute,
		Now:       time.Now().Add(-2 * time.Minute).UTC(),
	})
	require.NoError(t, err)

	_, err = d.IngestFederationEvents(ctx, ingestParams(p.ID, spokeUID,
		remoteClaimWorkEvent(t, p, spokeUID, issue.UID, nil, "issue.updated", "remote-agent")))

	require.NoError(t, err)
	assertLiveClaimCount(t, d, issue.UID, 0)
	assertEventCount(t, d, "claim.expired", 1)
	assertEventCount(t, d, "claim.violated", 0)
}

func TestMaterializeFederatedProject(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	remoteProjectUID := p.UID
	issueUID := newTestUID(t)
	relatedUID := newTestUID(t)
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        remoteProjectUID,
		ReplayHorizonEventID: 1,
		PullCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)

	issueSnapshot := `{
		"uid":"` + issueUID + `",
		"short_id":"` + shortID(issueUID) + `",
		"title":"materialized",
		"body":"body",
		"author":"alice",
		"owner":"alice",
		"assignment_expires_on":"2026-05-23T12:30:00.000Z",
		"priority":1,
		"status":"open",
		"metadata":{"area":"db"},
		"labels":["area:db"],
		"links":[{"type":"related","to_issue_uid":"` + relatedUID + `"}],
		"comments":[{"comment_uid":"` + newTestUID(t) + `","author":"bob","body":"note","created_at":"2026-05-23T12:00:02.000Z"}],
		"created_at":"2026-05-23T12:00:00.000Z",
		"updated_at":"2026-05-23T12:00:09.000Z"
	}`
	relatedSnapshot := `{
		"uid":"` + relatedUID + `",
		"short_id":"` + shortID(relatedUID) + `",
		"title":"related",
		"body":"",
		"author":"alice",
		"status":"open",
		"metadata":{},
		"created_at":"2026-05-23T12:00:00.000Z"
	}`
	for _, ev := range []db.RemoteEvent{
		remoteEvent(t, remoteProjectUID, "hub", nil, nil, "project.federation_enabled", "remote-agent", 99,
			`{"project_uid":"`+remoteProjectUID+`","project_name":"hub","metadata":{"area":"federation"}}`),
		remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil, "issue.snapshot", "remote-agent", 100, issueSnapshot),
		remoteEvent(t, remoteProjectUID, "hub", &relatedUID, nil, "issue.snapshot", "remote-agent", 101, relatedSnapshot),
		remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil, "issue.assignment_renewed", "alice", 102,
			`{"owner":"alice","old_assignment_expires_on":"2026-05-23T12:30:00.000Z","assignment_expires_on":"2026-05-23T13:00:00.000Z","updated_at":"2026-05-23T12:10:00.000Z"}`),
	} {
		inserted, err := d.InsertRemoteEvent(ctx, p.ID, ev)
		require.NoError(t, err)
		require.True(t, inserted)
	}

	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}

	issue, err := d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "materialized", issue.Title)
	assert.Equal(t, "body", issue.Body)
	require.NotNil(t, issue.Owner)
	assert.Equal(t, "alice", *issue.Owner)
	require.NotNil(t, issue.AssignmentExpiresOn)
	assert.Equal(t, "2026-05-23T13:00:00.000Z", issue.AssignmentExpiresOn.UTC().Format(db.EventTimestampFormat))
	require.NotNil(t, issue.Priority)
	assert.Equal(t, int64(1), *issue.Priority)
	assert.Equal(t, "2026-05-23T12:10:00.000Z", issue.UpdatedAt.UTC().Format(db.EventTimestampFormat))
	assert.JSONEq(t, `{"area":"db"}`, string(issue.Metadata))
	project, err := d.ProjectByID(ctx, p.ID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"area":"federation"}`, string(project.Metadata))
	projectRevision := project.Revision
	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}
	unchangedProject, err := d.ProjectByID(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, projectRevision, unchangedProject.Revision, "duplicate materialization must not bump project revision")

	events, err := d.EventsAfter(ctx, db.EventsAfterParams{ProjectID: p.ID, Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, events)
	var resolvedIssueEvent bool
	for _, event := range events {
		if event.Type == "issue.snapshot" && event.IssueUID != nil && *event.IssueUID == issueUID {
			resolvedIssueEvent = event.IssueShortID != nil
		}
	}
	assert.True(t, resolvedIssueEvent, "stored remote issue events should resolve to materialized issue display ids")

	var commentBody string
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT body FROM comments WHERE issue_id = ?`, issue.ID).Scan(&commentBody))
	assert.Equal(t, "note", commentBody)
	assertRowCount(ctx, t, d, 1, "label materialized",
		`SELECT count(*) FROM issue_labels WHERE issue_id = ? AND label = 'area:db'`, issue.ID)
	assertRowCount(ctx, t, d, 1, "link materialized",
		`SELECT count(*) FROM links
		   WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
			     AND type = 'related'`, p.ID)

	expired := remoteEvent(t, remoteProjectUID, "hub", &issueUID, nil, "issue.assignment_expired", "system", 103,
		`{"previous_owner":"alice","owner":null,"assignment_expires_on":"2026-05-23T13:00:00.000Z","updated_at":"2026-05-23T13:00:00.000Z"}`)
	inserted, err := d.InsertRemoteEvent(ctx, p.ID, expired)
	require.NoError(t, err)
	require.True(t, inserted)
	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}
	issue, err = d.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Nil(t, issue.Owner)
	assert.Nil(t, issue.AssignmentExpiresOn)
}

func TestMaterializeFederatedProjectGroupsCrossProjectLinksByHubOrigin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		firstURL  string
		secondURL string
		wantLinks int
	}{
		{
			name:      "same normalized hub origin",
			firstURL:  "https://Hub.Example:443/path-a",
			secondURL: "https://hub.example/path-b",
			wantLinks: 1,
		},
		{
			name:      "different hub origin",
			firstURL:  "https://hub-a.example",
			secondURL: "https://hub-b.example",
			wantLinks: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			ctx := t.Context()
			firstProject := createProject(ctx, t, d, "spoke-project")
			secondProject := createProject(ctx, t, d, "peer-project")
			_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:     firstProject.ID,
				Role:          db.FederationRoleSpoke,
				HubURL:        tc.firstURL,
				HubProjectID:  41,
				HubProjectUID: firstProject.UID,
				Enabled:       true,
			})
			require.NoError(t, err)
			_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:     secondProject.ID,
				Role:          db.FederationRoleSpoke,
				HubURL:        tc.secondURL,
				HubProjectID:  42,
				HubProjectUID: secondProject.UID,
				Enabled:       true,
			})
			require.NoError(t, err)

			firstIssueUID := newTestUID(t)
			secondIssueUID := newTestUID(t)
			firstSnapshot := remoteEvent(t, firstProject.UID, firstProject.Name,
				&firstIssueUID, nil, "issue.snapshot", "remote-agent", 100,
				`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"remote-agent","status":"open","metadata":{},"links":[{"type":"related","to_issue_uid":"`+secondIssueUID+`","author":"remote-agent"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
			secondSnapshot := remoteEvent(t, secondProject.UID, secondProject.Name,
				&secondIssueUID, nil, "issue.snapshot", "remote-agent", 101,
				`{"uid":"`+secondIssueUID+`","short_id":"`+shortID(secondIssueUID)+`","title":"second","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
			inserted, err := d.InsertRemoteEvent(ctx, firstProject.ID, firstSnapshot)
			require.NoError(t, err)
			require.True(t, inserted)
			inserted, err = d.InsertRemoteEvent(ctx, secondProject.ID, secondSnapshot)
			require.NoError(t, err)
			require.True(t, inserted)

			if err := d.MaterializeFederatedProject(ctx, firstProject.ID); err != nil {
				require.NoError(t, err)
			}
			if err := d.MaterializeFederatedProject(ctx, secondProject.ID); err != nil {
				require.NoError(t, err)
			}

			assertRowCount(ctx, t, d, tc.wantLinks, "cross-project link count",
				`SELECT count(*) FROM links
				  WHERE type = 'related'
				    AND (from_issue_uid = ? OR to_issue_uid = ?)
				    AND (from_issue_uid = ? OR to_issue_uid = ?)`,
				firstIssueUID, firstIssueUID, secondIssueUID, secondIssueUID)
		})
	}
}

func TestMaterializeFederatedProject_ReconcilesExistingRowsAndEdges(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issue, createdEvent, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "local title",
		Body:      "local body",
		Author:    "alice",
	})
	require.NoError(t, err)
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "peer",
		Author:    "alice",
	})
	require.NoError(t, err)
	comment, _, err := d.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "alice",
		Body:    "local comment",
	})
	require.NoError(t, err)
	_, _, err = d.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
		EventType: "issue.labeled",
		Label:     "area:db",
		Actor:     "alice",
	})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: issue.ID,
		ToIssueID:   peer.ID,
		Type:        "related",
		Author:      "alice",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: issue.ID,
		FromShortID:  issue.ShortID,
		FromUID:      issue.UID,
		ToShortID:    peer.ShortID,
		ToUID:        peer.UID,
		Actor:        "alice",
	})
	require.NoError(t, err)
	upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, true)

	updatePayload := `{"issue_uid":"` + issue.UID + `","title":"remote title","body":"remote body","updated_at":"2026-05-23T12:10:00.000Z"}`
	remoteUpdate := remoteEvent(t, p.UID, "hub", &issue.UID, nil,
		"issue.updated", "remote-agent", createdEvent.HLCPhysicalMS+100, updatePayload)
	inserted, err := d.InsertRemoteEvent(ctx, p.ID, remoteUpdate)
	require.NoError(t, err)
	require.True(t, inserted)

	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}
	reconciled, err := d.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, issue.ID, reconciled.ID)
	assert.Equal(t, issue.ShortID, reconciled.ShortID)
	assert.Equal(t, "remote title", reconciled.Title)
	assert.Equal(t, "remote body", reconciled.Body)
	assert.Greater(t, reconciled.Revision, issue.Revision)
	assert.Greater(t, contentRev(ctx, t, d, issue.ID), contentRev(ctx, t, d, peer.ID),
		"federated title/body update must mark embeddings stale")
	reconciledRevision := reconciled.Revision

	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}
	unchanged, err := d.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, reconciledRevision, unchanged.Revision, "duplicate materialization must not bump issue revision")

	_, err = d.DB.ExecContext(ctx, `UPDATE issues SET title = 'drifted title' WHERE id = ?`, issue.ID)
	require.NoError(t, err)
	require.NoError(t, d.MaterializeFederatedProject(ctx, p.ID))
	repaired, err := d.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "remote title", repaired.Title)
	assert.Equal(t, issue.ShortID, repaired.ShortID)

	var eventIssueID int64
	require.NoError(t, d.QueryRowContext(ctx,
		`SELECT issue_id FROM events WHERE id = ?`, createdEvent.ID).Scan(&eventIssueID))
	assert.Equal(t, issue.ID, eventIssueID)

	assertRowCount(ctx, t, d, 1, "comment reconciled by uid",
		`SELECT count(*) FROM comments WHERE uid = ? AND issue_id = ?`, comment.UID, issue.ID)
	assertRowCount(ctx, t, d, 1, "label reconciled by key",
		`SELECT count(*) FROM issue_labels WHERE issue_id = ? AND label = 'area:db'`, issue.ID)
	assertRowCount(ctx, t, d, 1, "link reconciled by uid key",
		`SELECT count(*) FROM links
		   WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
		     AND type = 'related'`, p.ID)
}

func TestMaterializeFederatedProjectExtendsCollidingIncomingShortIDs(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBinding(ctx, t, d, p, true)
	uidA := "01HZNQ7VFPK1XGD8R5MABCD4EC"
	uidB := "01HZNQ7VFPK1XGD8R5MABXD4EC"
	for i, issueUID := range []string{uidA, uidB} {
		payload := `{
			"uid":"` + issueUID + `",
			"short_id":"d4ec",
			"title":"remote ` + strconv.Itoa(i) + `",
			"body":"",
			"author":"remote-agent",
			"status":"open",
			"metadata":{},
			"created_at":"2026-05-23T12:00:00.000Z"
		}`
		ev := remoteEvent(t, p.UID, "hub", &issueUID, nil,
			"issue.snapshot", "remote-agent", int64(100+i), payload)
		inserted, err := d.InsertRemoteEvent(ctx, p.ID, ev)
		require.NoError(t, err)
		require.True(t, inserted)
	}

	if err := d.MaterializeFederatedProject(ctx, p.ID); err != nil {
		require.NoError(t, err)
	}

	a, err := d.IssueByUID(ctx, uidA, db.IncludeDeletedYes)
	require.NoError(t, err)
	b, err := d.IssueByUID(ctx, uidB, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "d4ec", a.ShortID)
	assert.NotEqual(t, a.ShortID, b.ShortID)
	assert.Greater(t, len(b.ShortID), len("d4ec"))
	assert.True(t, strings.HasSuffix(uidB, strings.ToUpper(b.ShortID)))

	require.NoError(t, d.MaterializeFederatedProject(ctx, p.ID))
	replayed, err := d.IssueByUID(ctx, uidB, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, b.ShortID, replayed.ShortID)
}

func TestFederatedSpokeWriteGatePushDisabledRejectsAndPushEnabledPermits(t *testing.T) {
	t.Parallel()
	cases := map[string]func(context.Context, *sqlitestore.Store, db.Project, db.Issue, db.Issue) error{
		"create issue": func(ctx context.Context, d *sqlitestore.Store, p db.Project, _, _ db.Issue) error {
			_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: p.ID,
				Title:     "new local work",
				Author:    "tester",
			})
			return err
		},
		"edit issue": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			title := "edited"
			_, _, _, err := d.EditIssue(ctx, db.EditIssueParams{
				IssueID: issue.ID,
				Title:   &title,
				Actor:   "tester",
			})
			return err
		},
		"comment": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, _, err := d.CreateComment(ctx, db.CreateCommentParams{
				IssueID: issue.ID,
				Author:  "tester",
				Body:    "local comment",
			})
			return err
		},
		"label": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, _, err := d.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{
				EventType: "issue.labeled",
				Label:     "area:db",
				Actor:     "tester",
			})
			return err
		},
		"link": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, peer db.Issue) error {
			_, _, err := d.CreateLinkAndEvent(ctx, db.CreateLinkParams{
				FromIssueID: issue.ID,
				ToIssueID:   peer.ID,
				Type:        "related",
				Author:      "tester",
			}, db.LinkEventParams{
				EventType:    "issue.linked",
				EventIssueID: issue.ID,
				FromShortID:  issue.ShortID,
				FromUID:      issue.UID,
				ToShortID:    peer.ShortID,
				ToUID:        peer.UID,
				Actor:        "tester",
			})
			return err
		},
		"close": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, _, _, err := d.CloseIssue(ctx, issue.ID, "done", "tester", "", nil)
			return err
		},
		"soft delete": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, _, _, err := d.SoftDeleteIssue(ctx, issue.ID, "tester", "")
			return err
		},
		"issue metadata": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
				IssueID:    issue.ID,
				IfMatchRev: new(issue.Revision),
				Actor:      "tester",
				Patch: map[string]jsontext.Value{
					"definitely_not_a_key": jsontext.Value(`"value"`),
				},
			})
			return err
		},
		"import batch": func(ctx context.Context, d *sqlitestore.Store, p db.Project, _, _ db.Issue) error {
			ts := time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC)
			_, _, err := d.ImportBatch(ctx, db.ImportBatchParams{
				ProjectID: p.ID,
				Source:    "beads",
				Actor:     "tester",
				Items: []db.ImportItem{{
					ExternalID: "a",
					Title:      "imported",
					Author:     "tester",
					Status:     "open",
					CreatedAt:  ts,
					UpdatedAt:  ts,
				}},
			})
			return err
		},
		"reopen": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, issue, _ db.Issue) error {
			_, _, _, err := d.ReopenIssue(ctx, issue.ID, "tester")
			return err
		},
		"project metadata": func(ctx context.Context, d *sqlitestore.Store, p db.Project, _ db.Issue, _ db.Issue) error {
			_, err := d.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
				ProjectID:  p.ID,
				IfMatchRev: new(p.Revision),
				Actor:      "tester",
				Patch: map[string]jsontext.Value{
					"definitely_not_a_key": jsontext.Value(`"value"`),
				},
			})
			return err
		},
	}

	for name, run := range cases {
		t.Run(name+"/push disabled rejects", func(t *testing.T) {
			d, ctx, p, issue, peer := setupFederatedWriteGateProject(t, name)
			upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, false)

			err := run(ctx, d, p, issue, peer)

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
		})
		t.Run(name+"/push enabled permits", func(t *testing.T) {
			d, ctx, p, issue, peer := setupFederatedWriteGateProject(t, name)
			upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, true)

			err := run(ctx, d, p, issue, peer)

			require.NoError(t, err)
		})
	}

	t.Run("disabled binding does not block writes", func(t *testing.T) {
		d, ctx, p, _, _ := setupFederatedWriteGateProject(t, "create issue")
		upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, false, false)

		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID,
			Title:     "local work",
			Author:    "tester",
		})

		require.NoError(t, err)
	})

	t.Run("hub binding permits writes", func(t *testing.T) {
		d, ctx, p, _, _ := setupFederatedWriteGateProject(t, "create issue")
		upsertTestHubFederationBinding(ctx, t, d, p, true)

		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: p.ID,
			Title:     "hub work",
			Author:    "tester",
		})

		require.NoError(t, err)
	})
}

func TestFederatedSpokeRestartStoppedRecurrence(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "review", Author: "tester"})
	require.NoError(t, err)
	in := db.CreateRecurrenceForIssueIn{
		IssueID: issue.ID,
		Recurrence: db.CreateRecurrenceIn{
			ProjectID: p.ID, Actor: "tester", Rule: "FREQ=WEEKLY", DTStart: "2027-02-01", Timezone: "UTC",
			Template: db.RecurrenceTemplate{Title: issue.Title},
		},
	}
	out, err := d.CreateRecurrenceForIssue(ctx, in)
	require.NoError(t, err)
	upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, true)
	_, err = d.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
		RecurrenceID: out.Recurrence.ID, IfMatchRev: out.Recurrence.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	_, err = d.CreateRecurrenceForIssue(ctx, in)
	require.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
}

func TestFederatedSpokeRejectsRecurrence(t *testing.T) {
	t.Parallel()
	cases := map[string]func(context.Context, *sqlitestore.Store, db.Project, db.Recurrence) error{
		"create recurrence": func(ctx context.Context, d *sqlitestore.Store, p db.Project, _ db.Recurrence) error {
			_, _, err := d.CreateRecurrence(ctx, db.CreateRecurrenceIn{
				ProjectID: p.ID,
				Actor:     "tester",
				Rule:      "FREQ=DAILY;COUNT=1",
				DTStart:   "2026-05-23",
				Timezone:  "UTC",
				Template: db.RecurrenceTemplate{
					Title: "next",
				},
			})
			return err
		},
		"patch recurrence": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, rec db.Recurrence) error {
			title := "patched"
			_, err := d.PatchRecurrence(ctx, db.PatchRecurrenceIn{
				RecurrenceID: rec.ID,
				IfMatchRev:   rec.Revision,
				Actor:        "tester",
				Update:       db.RecurrenceUpdate{TemplateTitle: &title},
			})
			return err
		},
		"delete recurrence": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, rec db.Recurrence) error {
			_, err := d.SoftDeleteRecurrence(ctx, db.SoftDeleteRecurrenceIn{
				RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: "tester",
			})
			return err
		},
		"materialize recurrence": func(ctx context.Context, d *sqlitestore.Store, _ db.Project, rec db.Recurrence) error {
			_, err := d.MaterializeNext(ctx, rec.ID, "", "tester")
			return err
		},
	}

	cases["patch pull-only recurrence"] = cases["patch recurrence"]
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			d, ctx, p := setupTestProject(t)
			var rec db.Recurrence
			var err error
			if name != "create recurrence" {
				rec, _, err = d.CreateRecurrence(ctx, db.CreateRecurrenceIn{
					ProjectID: p.ID,
					Actor:     "tester",
					Rule:      "FREQ=DAILY;COUNT=1",
					DTStart:   "2026-05-23",
					Timezone:  "UTC",
					Template: db.RecurrenceTemplate{
						Title: "template",
					},
				})
				require.NoError(t, err)
			}
			unsupported := name == "create recurrence" || name == "patch recurrence"
			upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, unsupported)

			err = run(ctx, d, p, rec)

			require.Error(t, err)
			assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
			assert.Equal(t, unsupported, errors.Is(err, db.ErrFederatedSpokeUnsupported))
		})
	}
}

func TestFederatedMoveUnsupported(t *testing.T) {
	t.Parallel()
	t.Run("source federated", func(t *testing.T) {
		d, ctx, source := setupTestProject(t)
		target, err := d.CreateProject(ctx, "target")
		require.NoError(t, err)
		issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: source.ID,
			Title:     "move me",
			Author:    "tester",
		})
		require.NoError(t, err)
		upsertTestHubFederationBinding(ctx, t, d, source, true)

		_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID:       issue.ID,
			FromProjectID: source.ID,
			ToProjectID:   target.ID,
			IfMatchRev:    issue.Revision,
			Actor:         "tester",
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederatedMoveUnsupported)
		assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
	})

	t.Run("target federated", func(t *testing.T) {
		d, ctx, source := setupTestProject(t)
		target, err := d.CreateProject(ctx, "target")
		require.NoError(t, err)
		issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: source.ID,
			Title:     "move me",
			Author:    "tester",
		})
		require.NoError(t, err)
		upsertTestSpokeFederationBindingWithPush(ctx, t, d, target, true, true)

		_, err = d.MoveIssueProject(ctx, db.MoveIssueProjectIn{
			IssueID:       issue.ID,
			FromProjectID: source.ID,
			ToProjectID:   target.ID,
			IfMatchRev:    issue.Revision,
			Actor:         "tester",
		})

		require.Error(t, err)
		assert.ErrorIs(t, err, db.ErrFederatedMoveUnsupported)
		assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
	})
}

func TestFederatedSpokeRejectsHardPurge(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "purge me",
		Author:    "tester",
	})
	require.NoError(t, err)
	upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, true, true)

	_, err = d.PurgeIssue(ctx, issue.ID, "tester", nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrFederatedReadOnly)
	assert.ErrorIs(t, err, db.ErrFederatedSpokeUnsupported)
}

func TestBoundFederationActor_OverridesCreateLinkAndEventAuthor(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBindingWithPushActor(ctx, t, d, p, true, true, "wesm")
	from, _ := createTesterIssue(ctx, t, d, p.ID, "from")
	to, _ := createTesterIssue(ctx, t, d, p.ID, "to")

	link, evt, err := d.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{
			FromIssueID: from.ID,
			ToIssueID:   to.ID,
			Type:        "blocks",
			Author:      "mallory",
		},
		db.LinkEventParams{
			EventType:    "issue.linked",
			EventIssueID: from.ID,
			FromShortID:  from.ShortID,
			FromUID:      from.UID,
			ToShortID:    to.ShortID,
			ToUID:        to.UID,
			Actor:        "mallory",
		})

	require.NoError(t, err)
	assert.Equal(t, "wesm", link.Author)
	assert.Equal(t, "wesm", evt.Actor)
}

func TestBoundFederationActor_OverridesEditIssueAtomicLinkAuthor(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)
	upsertTestSpokeFederationBindingWithPushActor(ctx, t, d, p, true, true, "wesm")
	subject, _ := createTesterIssue(ctx, t, d, p.ID, "subject")
	target, _ := createTesterIssue(ctx, t, d, p.ID, "target")

	res, err := d.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:   subject.ID,
		Actor:     "mallory",
		AddBlocks: []int64{target.ID},
	})

	require.NoError(t, err)
	link, err := d.LinkByEndpoints(ctx, subject.ID, target.ID, "blocks")
	require.NoError(t, err)
	assert.Equal(t, "wesm", link.Author)
	require.Len(t, res.Events, 1)
	assert.Equal(t, "issue.links_changed", res.Events[0].Type)
	assert.Equal(t, "wesm", res.Events[0].Actor)
}

type federationSnapshotPayload struct {
	UID                 string         `json:"uid"`
	ShortID             string         `json:"short_id"`
	Title               string         `json:"title"`
	Body                string         `json:"body"`
	Author              string         `json:"author"`
	Owner               *string        `json:"owner"`
	AssignmentExpiresOn *string        `json:"assignment_expires_on"`
	Priority            *int64         `json:"priority"`
	Status              string         `json:"status"`
	ClosedReason        *string        `json:"closed_reason"`
	ClosedAt            *string        `json:"closed_at"`
	DeletedAt           *string        `json:"deleted_at"`
	Metadata            jsontext.Value `json:"metadata"`
	Labels              []string       `json:"labels"`
	Links               []struct {
		Type       string `json:"type"`
		ToIssueUID string `json:"to_issue_uid"`
		Author     string `json:"author"`
	} `json:"links"`
	Comments []struct {
		CommentUID string `json:"comment_uid"`
		Author     string `json:"author"`
		Body       string `json:"body"`
		CreatedAt  string `json:"created_at"`
	} `json:"comments"`
}

func newTestUID(t *testing.T) string {
	t.Helper()
	v, err := katauid.New()
	require.NoError(t, err)
	return v
}

func shortID(uid string) string {
	return strings.ToLower(uid[len(uid)-4:])
}

func upsertTestHubFederationBinding(ctx context.Context, t *testing.T, d *sqlitestore.Store, p db.Project, enabled bool) {
	t.Helper()
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     p.ID,
		Role:          db.FederationRoleHub,
		HubProjectUID: p.UID,
		Enabled:       enabled,
	})
	require.NoError(t, err)
}

func upsertTestSpokeFederationBinding(ctx context.Context, t *testing.T, d *sqlitestore.Store, p db.Project, enabled bool) {
	t.Helper()
	upsertTestSpokeFederationBindingWithPush(ctx, t, d, p, enabled, false)
}

func upsertTestSpokeFederationBindingWithPush(
	ctx context.Context, t *testing.T, d *sqlitestore.Store, p db.Project, enabled, pushEnabled bool,
) {
	t.Helper()
	upsertTestSpokeFederationBindingWithPushActor(ctx, t, d, p, enabled, pushEnabled, "tester")
}

func upsertTestSpokeFederationBindingWithPushActor(
	ctx context.Context, t *testing.T, d *sqlitestore.Store, p db.Project, enabled, pushEnabled bool, actor string,
) {
	t.Helper()
	binding := db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        newTestUID(t),
		ReplayHorizonEventID: 1,
		PushEnabled:          pushEnabled,
		Enabled:              enabled,
	}
	if pushEnabled {
		binding.Actor = actor
	}
	_, err := d.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
}

func setupFederatedWriteGateProject(
	t *testing.T, opName string,
) (*sqlitestore.Store, context.Context, db.Project, db.Issue, db.Issue) {
	t.Helper()
	d, ctx, p := setupTestProject(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "replicated",
		Author:    "tester",
	})
	require.NoError(t, err)
	if opName == "reopen" {
		issue, _, _, err = d.CloseIssue(ctx, issue.ID, "done", "tester", "", nil)
		require.NoError(t, err)
	}
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	return d, ctx, p, issue, peer
}

func setupFederationIngestHub(t *testing.T) (*sqlitestore.Store, context.Context, db.Project, string) {
	t.Helper()
	d, ctx, p := setupTestProject(t)
	_, err := d.EnableProjectFederation(ctx, p.ID, "tester")
	require.NoError(t, err)
	return d, ctx, p, newTestUID(t)
}

func setupIngestClaimIssue(t *testing.T) (*sqlitestore.Store, context.Context, db.Project, string, db.Issue, db.Issue) {
	t.Helper()
	d, ctx, p, spokeUID := setupFederationIngestHub(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "claim ingest target",
		Author:    "tester",
	})
	require.NoError(t, err)
	peer, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: p.ID,
		Title:     "claim ingest peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	return d, ctx, p, spokeUID, issue, peer
}

func ingestParams(projectID int64, spokeUID string, ev db.RemoteEvent) db.FederationIngestParams {
	return db.FederationIngestParams{
		ProjectID:        projectID,
		SpokeInstanceUID: spokeUID,
		Events: []db.FederationIngestEvent{{
			SourceEventID: 1,
			Event:         ev,
		}},
	}
}

func remoteClaimWorkEvent(
	t *testing.T,
	project db.Project,
	spokeUID string,
	issueUID string,
	relatedIssueUID *string,
	eventType string,
	actor string,
) db.RemoteEvent {
	t.Helper()
	payload := remoteClaimWorkPayload(issueUID, relatedIssueUID, eventType)
	var envelopeIssueUID *string
	if eventType != "project.metadata_updated" {
		envelopeIssueUID = &issueUID
	}
	ev := remoteEvent(t, project.UID, project.Name, envelopeIssueUID, relatedIssueUID,
		eventType, actor, time.Now().UnixMilli(), payload)
	ev.OriginInstanceUID = spokeUID
	ev.ContentHash = remoteEventHash(t, ev)
	return ev
}

func remoteClaimWorkPayload(issueUID string, relatedIssueUID *string, eventType string) string {
	switch eventType {
	case "issue.created", "issue.snapshot":
		return `{"uid":"` + issueUID + `","short_id":"` + shortID(issueUID) + `","title":"remote","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.updated":
		return `{"issue_uid":"` + issueUID + `","title":"remote"}`
	case "issue.assigned":
		return `{"issue_uid":"` + issueUID + `","owner":"remote-agent"}`
	case "issue.unassigned":
		return `{"issue_uid":"` + issueUID + `","owner":null}`
	case "issue.assignment_renewed":
		return `{"issue_uid":"` + issueUID + `","owner":"remote-agent","old_assignment_expires_on":"2026-05-23T12:30:00.000Z","assignment_expires_on":"2026-05-23T13:00:00.000Z"}`
	case "issue.assignment_expired":
		return `{"issue_uid":"` + issueUID + `","previous_owner":"holder","owner":null,"assignment_expires_on":"2026-05-23T12:30:00.000Z","updated_at":"2026-05-23T12:30:00.000Z"}`
	case "issue.priority_set":
		return `{"issue_uid":"` + issueUID + `","priority":1}`
	case "issue.priority_cleared":
		return `{"issue_uid":"` + issueUID + `","old_priority":1}`
	case "issue.closed":
		return `{"issue_uid":"` + issueUID + `","reason":"done","closed_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.reopened":
		return `{"issue_uid":"` + issueUID + `","reopened_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.soft_deleted":
		return `{"issue_uid":"` + issueUID + `","deleted_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.restored":
		return `{"issue_uid":"` + issueUID + `","restored_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.commented":
		return `{"issue_uid":"` + issueUID + `","comment_uid":"01HZNQ7VFPK1XGD8R5MABCD4EZ","author":"remote-agent","body":"comment","created_at":"2026-05-23T12:00:00.000Z"}`
	case "issue.labeled", "issue.unlabeled":
		return `{"issue_uid":"` + issueUID + `","label":"area:db"}`
	case "issue.linked", "issue.unlinked":
		related := ""
		if relatedIssueUID != nil {
			related = *relatedIssueUID
		}
		return `{"issue_uid":"` + issueUID + `","from_uid":"` + issueUID + `","to_uid":"` + related + `","type":"related"}`
	case "issue.links_changed":
		related := ""
		if relatedIssueUID != nil {
			related = *relatedIssueUID
		}
		return `{"issue_uid":"` + issueUID + `","related_added_uids":["` + related + `"]}`
	case "issue.metadata_updated":
		return `{"issue_uid":"` + issueUID + `","diff":{"area":{"from":null,"to":"db"}}}`
	case "project.metadata_updated":
		return `{"diff":{"area":{"from":null,"to":"db"}}}`
	default:
		return `{"issue_uid":"` + issueUID + `"}`
	}
}

func ingestIssueCreatedEvent(
	t *testing.T,
	projectUID, projectName, spokeUID, issueUID string,
	hlcPhysicalMS int64,
) db.RemoteEvent {
	t.Helper()
	payload := `{"uid":"` + issueUID + `","short_id":"` + shortID(issueUID) + `","title":"spoke work","body":"","author":"spoke","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`
	return ingestEventWithPayload(t, projectUID, projectName, spokeUID, &issueUID, nil,
		"issue.created", hlcPhysicalMS, payload)
}

func ingestEventWithPayload(
	t *testing.T,
	projectUID, projectName, spokeUID string,
	issueUID, relatedIssueUID *string,
	eventType string,
	hlcPhysicalMS int64,
	payload string,
) db.RemoteEvent {
	t.Helper()
	ev := remoteEvent(t, projectUID, projectName, issueUID, relatedIssueUID,
		eventType, "spoke", hlcPhysicalMS, payload)
	ev.OriginInstanceUID = spokeUID
	ev.ContentHash = remoteEventHash(t, ev)
	return ev
}

func assertIngestedEventCount(ctx context.Context, t *testing.T, d *sqlitestore.Store, projectID int64, want int) {
	t.Helper()
	var got int
	require.NoError(t, d.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM events
		 WHERE project_id = ?
		   AND type NOT IN ('project.created', 'project.federation_enabled')`, projectID).Scan(&got))
	assert.Equal(t, want, got)
}

func remoteEvent(
	t *testing.T,
	projectUID, projectName string,
	issueUID, relatedIssueUID *string,
	eventType, actor string,
	hlcPhysicalMS int64,
	payload string,
) db.RemoteEvent {
	t.Helper()
	eventUID := newTestUID(t)
	originUID := newTestUID(t)
	ev := db.RemoteEvent{
		EventUID:          eventUID,
		OriginInstanceUID: originUID,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          issueUID,
		RelatedIssueUID:   relatedIssueUID,
		Type:              eventType,
		Actor:             actor,
		Payload:           jsontext.Value(payload),
		HLCPhysicalMS:     hlcPhysicalMS,
		HLCCounter:        0,
		CreatedAt:         time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	}
	ev.ContentHash = remoteEventHash(t, ev)
	return ev
}

func remoteEventHash(t *testing.T, ev db.RemoteEvent) string {
	t.Helper()
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Payload:           ev.Payload,
	})
	require.NoError(t, err)
	return hash
}

func TestCountActiveFederationEnrollments(t *testing.T) {
	t.Parallel()
	d, ctx, p := setupTestProject(t)

	got, err := d.CountActiveFederationEnrollments(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), got, "no enrollments yet")

	_, err = d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "project-scoped-token",
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	_, err = d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "global-token",
		SpokeInstanceUID: newTestUID(t),
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	revoked, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "revoked-token",
		SpokeInstanceUID: newTestUID(t),
		ProjectID:        &p.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	require.NoError(t, d.RevokeFederationEnrollment(ctx, revoked.Enrollment.ID))

	got, err = d.CountActiveFederationEnrollments(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), got, "active project + active global counted; revoked excluded")
}

// newTestSpokeProject creates a project with a spoke federation binding and a
// sync status row, returning the projectID and projectUID.
func newTestSpokeProject(t *testing.T, d *sqlitestore.Store) (int64, string) {
	t.Helper()
	ctx := t.Context()
	p := createProject(ctx, t, d, "spoke-project")
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://hub.example:7373",
		HubProjectID:         42,
		HubProjectUID:        newTestUID(t),
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, d.RecordFederationSyncPullStarted(ctx, p.ID, time.Now().UTC()))
	return p.ID, p.UID
}

// newTestStandaloneProject creates a plain project with no federation binding.
func newTestStandaloneProject(t *testing.T, d *sqlitestore.Store) int64 {
	t.Helper()
	ctx := t.Context()
	p := createProject(ctx, t, d, "standalone-project")
	return p.ID
}

// newTestHubProject creates a project with a hub federation binding.
func newTestHubProject(t *testing.T, d *sqlitestore.Store) int64 {
	t.Helper()
	ctx := t.Context()
	p := createProject(ctx, t, d, "hub-project")
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:     p.ID,
		Role:          db.FederationRoleHub,
		HubProjectUID: p.UID,
		Enabled:       true,
	})
	require.NoError(t, err)
	return p.ID
}

func TestLeaveFederationReplicaDetachesSpoke(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	projectID, projectUID := newTestSpokeProject(t, d)

	res, err := d.LeaveFederationReplica(ctx, projectID)
	if err != nil {
		t.Fatalf("leave: %v", err)
	}
	if res.ProjectUID != projectUID || res.Role != db.FederationRoleSpoke {
		t.Fatalf("unexpected result: %+v", res)
	}
	if _, err := d.FederationBindingByProject(ctx, projectID); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("binding should be gone, got %v", err)
	}
	if _, err := d.ProjectByID(ctx, projectID); err != nil {
		t.Fatalf("project should survive detach: %v", err)
	}
}

func TestLeaveFederationReplicaPreservesDetachedProjectState(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	firstProject := createProject(ctx, t, d, "spoke-project")
	secondProject := createProject(ctx, t, d, "peer-project")
	for _, project := range []db.Project{firstProject, secondProject} {
		_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:     project.ID,
			Role:          db.FederationRoleSpoke,
			HubURL:        "https://hub.example/projects/" + project.Name,
			HubProjectID:  project.ID,
			HubProjectUID: project.UID,
			Enabled:       true,
		})
		require.NoError(t, err)
	}

	firstIssueUID := newTestUID(t)
	secondIssueUID := newTestUID(t)
	thirdIssueUID := newTestUID(t)
	firstSnapshot := remoteEvent(t, firstProject.UID, firstProject.Name,
		&firstIssueUID, nil, "issue.snapshot", "remote-agent", 100,
		`{"uid":"`+firstIssueUID+`","short_id":"`+shortID(firstIssueUID)+`","title":"first","body":"","author":"remote-agent","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+secondIssueUID+`","author":"remote-agent"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	secondSnapshot := remoteEvent(t, secondProject.UID, secondProject.Name,
		&secondIssueUID, nil, "issue.snapshot", "remote-agent", 101,
		`{"uid":"`+secondIssueUID+`","short_id":"`+shortID(secondIssueUID)+`","title":"second","body":"","author":"remote-agent","status":"open","metadata":{},"links":[{"type":"blocks","to_issue_uid":"`+thirdIssueUID+`","author":"remote-agent"}],"created_at":"2026-05-23T12:00:00.000Z"}`)
	thirdSnapshot := remoteEvent(t, secondProject.UID, secondProject.Name,
		&thirdIssueUID, nil, "issue.snapshot", "remote-agent", 102,
		`{"uid":"`+thirdIssueUID+`","short_id":"`+shortID(thirdIssueUID)+`","title":"third","body":"","author":"remote-agent","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`)
	inserted, err := d.InsertRemoteEvent(ctx, firstProject.ID, firstSnapshot)
	require.NoError(t, err)
	require.True(t, inserted)
	inserted, err = d.InsertRemoteEvent(ctx, secondProject.ID, secondSnapshot)
	require.NoError(t, err)
	require.True(t, inserted)
	inserted, err = d.InsertRemoteEvent(ctx, secondProject.ID, thirdSnapshot)
	require.NoError(t, err)
	require.True(t, inserted)
	if err := d.MaterializeFederatedProject(ctx, firstProject.ID); err != nil {
		require.NoError(t, err)
	}
	if err := d.MaterializeFederatedProject(ctx, secondProject.ID); err != nil {
		require.NoError(t, err)
	}
	assertRowCount(ctx, t, d, 1, "link exists before leaving group",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)
	assertRowCount(ctx, t, d, 1, "same-project link exists before leaving group",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		secondIssueUID, thirdIssueUID)

	_, err = d.LeaveFederationReplica(ctx, secondProject.ID)

	require.NoError(t, err)
	assertRowCount(ctx, t, d, 0, "leaving peer removes former group link",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstIssueUID, secondIssueUID)
	assertRowCount(ctx, t, d, 1, "leaving preserves the detached project's same-project link",
		`SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		secondIssueUID, thirdIssueUID)
}

func TestLeaveFederationReplicaIdempotentWhenStandalone(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	projectID := newTestStandaloneProject(t, d)
	res, err := d.LeaveFederationReplica(ctx, projectID)
	if err != nil {
		t.Fatalf("leave on standalone should be nil error, got %v", err)
	}
	if res.ProjectID != projectID || res.Role != "" {
		t.Fatalf("standalone leave should report empty role, got %+v", res)
	}
}

func TestLeaveFederationReplicaRejectsHub(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	projectID := newTestHubProject(t, d)
	if _, err := d.LeaveFederationReplica(ctx, projectID); !errors.Is(err, db.ErrFederationNotSpoke) {
		t.Fatalf("want ErrFederationNotSpoke, got %v", err)
	}
}

// TestLeaveFederationReplicaMissingProjectIsNotFound guards the daemon route's
// 404 mapping: a missing project must surface db.ErrNotFound, not a wrapped
// sql.ErrNoRows (which would slip past errors.Is and yield a 500).
func TestLeaveFederationReplicaMissingProjectIsNotFound(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	if _, err := d.LeaveFederationReplica(ctx, 999999); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("want db.ErrNotFound for missing project, got %v", err)
	}
}

// TestQuarantineRecordingNoOpsWithoutBinding: an in-flight push sync that
// loaded the binding before a leave can receive the hub's poison response
// after the leave committed. Recording must no-op like the sync-status
// writers so the race cannot recreate active quarantine state for a
// standalone (or archived) project and block a later rejoin.
func TestQuarantineRecordingNoOpsWithoutBinding(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	p := createProject(ctx, t, d, "spoke-project")
	_, err := d.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            p.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:7373",
		HubProjectID:         42,
		HubProjectUID:        p.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	// Leave deletes the binding and quarantine rows; the poisoned push
	// response lands afterwards.
	_, err = d.LeaveFederationReplica(ctx, p.ID)
	require.NoError(t, err)

	got, err := d.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    p.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: 7,
		LastEventID:  9,
		EventUIDs:    []string{"evt-7"},
		Error:        "hub rejected batch",
		CreatedAt:    time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "post-leave quarantine recording must no-op, not error")
	assert.Zero(t, got.ID, "no quarantine row should be created without a binding")

	active, err := d.ActiveFederationQuarantinesByProject(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, active, "leave racing a poisoned push must not recreate quarantine state")
}

func TestSyncStatusWritersNoOpWithoutBinding(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	projectID := newTestStandaloneProject(t, d)

	if err := d.RecordFederationSyncPullSuccess(ctx, projectID, time.Now().UTC()); err != nil {
		t.Fatalf("record: %v", err)
	}
	if err := d.RecordFederationSyncError(ctx, projectID, errors.New("x"), time.Now().UTC()); err != nil {
		t.Fatalf("record err: %v", err)
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`SELECT count(*) FROM federation_sync_status WHERE project_id = ?`, projectID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected no sync_status row without a binding, got %d", n)
	}
}

// A batch with no link-affecting event skips the binding-group link fold. The
// materialized link state must be left exactly as it was, and the rest of the
// projection must still be rebuilt.
func TestIngestWithoutLinkAffectingEventsPreservesMaterializedLinks(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	ctx := t.Context()
	project := createProject(ctx, t, d, "spoke-project")
	firstIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "first",
		Author:    "tester",
	})
	require.NoError(t, err)
	secondIssue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "second",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = d.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)

	const linkCount = `SELECT count(*) FROM links
		  WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`

	spokeUID := newTestUID(t)
	link := ingestEventWithPayload(t, project.UID, project.Name, spokeUID,
		&firstIssue.UID, &secondIssue.UID, "issue.linked", 100,
		`{"issue_uid":"`+firstIssue.UID+`","from_uid":"`+firstIssue.UID+
			`","to_uid":"`+secondIssue.UID+`","type":"blocks"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(project.ID, spokeUID, link))
	require.NoError(t, err)
	assertRowCount(ctx, t, d, 1, "link-affecting event materializes the link",
		linkCount, firstIssue.UID, secondIssue.UID)

	comment := ingestEventWithPayload(t, project.UID, project.Name, spokeUID,
		&firstIssue.UID, nil, "issue.commented", 101,
		`{"issue_uid":"`+firstIssue.UID+`","comment_uid":"`+newTestUID(t)+
			`","author":"tester","body":"follow-up","created_at":"2026-05-23T12:00:00.000Z"}`)
	_, err = d.IngestFederationEvents(ctx, ingestParams(project.ID, spokeUID, comment))
	require.NoError(t, err)

	assertRowCount(ctx, t, d, 1, "comment-only ingest leaves materialized links intact",
		linkCount, firstIssue.UID, secondIssue.UID)
	assertRowCount(ctx, t, d, 1, "comment-only ingest still rebuilds the rest of the projection",
		`SELECT count(*) FROM comments WHERE issue_id = ? AND body = 'follow-up'`,
		firstIssue.ID)
}

func remoteEventFromStored(event db.Event) db.RemoteEvent {
	return db.RemoteEvent{
		EventUID:          event.UID,
		OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID:        event.ProjectUID,
		ProjectName:       event.ProjectName,
		IssueUID:          event.IssueUID,
		RelatedIssueUID:   event.RelatedIssueUID,
		Type:              event.Type,
		Actor:             event.Actor,
		HLCPhysicalMS:     event.HLCPhysicalMS,
		HLCCounter:        event.HLCCounter,
		ContentHash:       event.ContentHash,
		Payload:           jsontext.Value(event.Payload),
		CreatedAt:         event.CreatedAt,
	}
}

func TestIngestLegacySnapshotRequiresOrdinaryChildAuthority(t *testing.T) {
	for _, childActor := range []string{"spoke", "child-worker"} {
		t.Run(childActor, func(t *testing.T) {
			d, ctx, project, spokeUID := setupFederationIngestHub(t)
			childProject, err := d.CreateProject(ctx, "child-project")
			require.NoError(t, err)
			_, err = d.EnableProjectFederation(ctx, childProject.ID, "tester")
			require.NoError(t, err)
			child, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: childProject.ID, Title: "Child", Author: childActor})
			require.NoError(t, err)
			parentGrant, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				Token: "parent-snapshot-enrollment", SpokeInstanceUID: spokeUID, ProjectID: &project.ID,
				Capabilities: "pull,push", Actor: "spoke", AllowAdoptionSnapshotAuthors: true,
			})
			require.NoError(t, err)
			childGrant, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
				Token: "child-snapshot-enrollment", SpokeInstanceUID: spokeUID, ProjectID: &childProject.ID,
				Capabilities: "pull,push", Actor: childActor,
			})
			require.NoError(t, err)

			parentUID := newTestUID(t)
			payload := db.IssueDocumentPayload{
				UID: parentUID, ShortID: shortID(parentUID), Title: "Parent", Author: "spoke",
				Status: "open", Metadata: jsontext.Value(`{}`), CreatedAt: "2026-05-23T12:00:00.000Z",
				Links: []db.IssueDocumentLink{
					{Type: "parent", ToIssueUID: child.UID, Incoming: true, Author: "spoke"},
					{Type: "blocks", ToIssueUID: child.UID, Author: "spoke"},
				},
			}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			event := ingestEventWithPayload(t, project.UID, project.Name, spokeUID, &parentUID, nil, "issue.snapshot", 100, string(raw))
			params := ingestParams(project.ID, spokeUID, event)
			params.FederationEnrollmentID = parentGrant.Enrollment.ID
			params.BoundActor = "spoke"
			params.AllowSnapshotAuthorPreservation = true
			params.MoveSourceEnrollmentIDs = map[string]int64{childProject.UID: childGrant.Enrollment.ID}
			params.AuthorizeReference = func(context.Context, db.Transaction, db.FederationEnrollment, db.Project) error { return nil }

			result, err := d.IngestFederationEvents(ctx, params)
			if childActor != params.BoundActor {
				require.ErrorIs(t, err, db.ErrFederationMoveSourceUnauthorized)
				_, err = d.IssueByUID(ctx, parentUID, db.IncludeDeletedNo)
				require.ErrorIs(t, err, db.ErrNotFound)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.Accepted)
			link, err := d.ParentOf(ctx, child.ID)
			require.NoError(t, err)
			require.Equal(t, parentUID, link.ToIssueUID)
		})
	}
}
