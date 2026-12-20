package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkImportStatusFreshness rejects an older completion after a fresh read of
// the same open raw value, while retaining independently queued delivery.
func checkImportStatusFreshness(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-status-freshness")
	require.NoError(t, err)
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	bind := func(provider, mode string) db.IssueSyncBinding {
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		return binding
	}
	origin := bind("ticktick", "one-way")
	sibling := bind("github", "two-way")
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, base.Add(time.Hour), base)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: base.Add(time.Hour)}
	open, closed := "0", "2"
	item := db.ImportItem{ExternalID: "task", Title: "Example", Author: "ticktick-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "ticktick-sync", IssueSyncGuard: &guard, Items: []db.ImportItem{item}, ImportStatusObservations: map[string]db.IssueStatusObservation{"task": {Raw: &open, Version: base}}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", "task")
	require.NoError(t, err)
	linked, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ObjectType: "issue", ExternalID: "issue", IssueID: mapping.IssueID})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssueWithEvents(ctx, *mapping.IssueID, "done", "worker", "", nil)
	require.NoError(t, err)
	_, reopened, changed, err := store.ReopenIssue(ctx, *mapping.IssueID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	require.NotNil(t, reopened)
	sqlStore := store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	// A legacy mapping has raw status but no effective checkpoint.
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=NULL WHERE id=$1`, mapping.ID)
	require.NoError(t, err)
	batch.ImportStatusObservations["task"] = db.IssueStatusObservation{Raw: &open, Version: base.Add(3 * time.Minute)}
	_, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	var stamp string
	require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT CAST(observed_status_at AS TEXT) FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&stamp))
	observed, err := time.Parse(time.RFC3339Nano, stamp)
	require.NoError(t, err)
	require.True(t, observed.Equal(base.Add(3*time.Minute)))
	var effective *string
	require.NoError(t, sqlStore.QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&effective))
	require.Equal(t, new("open"), effective)
	batch.ImportStatusObservations["task"] = db.IssueStatusObservation{Raw: &closed, Version: base.Add(2 * time.Minute)}
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "closed", new("done"), new(base.Add(2*time.Minute))
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", issue.Status)
	require.Equal(t, reopened.UID, issueStatusPendingUID(t, store, linked.ID))

	// Equal-time conflicting reads are invalid; a genuinely newer completion
	// advances both the raw watermark and effective classification.
	batch.ImportStatusObservations["task"] = db.IssueStatusObservation{Raw: &closed, Version: base.Add(3 * time.Minute)}
	_, _, err = store.ImportBatch(ctx, batch)
	require.ErrorIs(t, err, db.ErrImportValidation)
	batch.ImportStatusObservations["task"] = db.IssueStatusObservation{Raw: &closed, Version: base.Add(4 * time.Minute)}
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Len(t, events, 1)
	state, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, mapping.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", state.State.ObservedEffectiveStatus)
	require.Equal(t, base.Add(4*time.Minute), state.State.Observed.Version)
	require.Equal(t, events[0].UID, issueStatusPendingUID(t, store, linked.ID))

	// A completion timestamp can change the raw value without changing the
	// source's effective classification or overriding a later native reopen.
	_, reopened, changed, err = store.ReopenIssue(ctx, *mapping.IssueID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	require.NotNil(t, reopened)
	completedLater := "2:later"
	batch.ImportStatusObservations["task"] = db.IssueStatusObservation{Raw: &completedLater, Version: base.Add(5 * time.Minute)}
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	issue, err = store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", issue.Status)
	require.Equal(t, reopened.UID, issueStatusPendingUID(t, store, linked.ID))
	return nil
}

// checkImportStatusCloseClearsAssignmentExpiry models the status-only update
// produced when TickTick changes from two-way to one-way status sync. Closing
// keeps the local owner permanently and removes the deadline from both the row
// and the replayable issue.updated event.
func checkImportStatusCloseClearsAssignmentExpiry(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "import-status-expiry")
	require.NoError(t, err)
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	externalID := "task:example"
	batch := db.ImportBatchParams{
		ProjectID: project.ID, Source: "ticktick:example", Actor: "ticktick-sync",
		Items: []db.ImportItem{{
			ExternalID: externalID, Title: "Source task", Body: "Source body", Author: "ticktick-unknown",
			Status: "open", CreatedAt: base.Add(-time.Hour), UpdatedAt: base,
		}},
	}
	created, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, created.Created)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", externalID)
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)
	claim, err := store.ClaimOwner(ctx, db.ClaimOwnerParams{IssueID: *mapping.IssueID, Actor: "worker", TTL: time.Minute, Now: base})
	require.NoError(t, err)
	require.NotNil(t, claim.Issue.AssignmentExpiresOn)
	deadline := *claim.Issue.AssignmentExpiresOn

	// The source reports completion without a new content version.
	rawStatus := "2"
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{externalID: {Raw: &rawStatus, Version: base.Add(time.Minute)}}
	batch.Items[0].Status, batch.Items[0].ClosedReason = "closed", new("done")
	batch.Items[0].ClosedAt = new(base)
	result, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Updated)
	require.Len(t, events, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
	require.Equal(t, "closed", payload["status"])
	value, present := payload["assignment_expires_on"]
	require.True(t, present, "the status event must carry the assignment deadline clear")
	require.Nil(t, value)

	closed, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "closed", closed.Status)
	require.Equal(t, new("worker"), closed.Owner)
	require.Nil(t, closed.AssignmentExpiresOn)
	folded, err := foldProjectIssues(ctx, store, project.ID)
	require.NoError(t, err)
	replayed := folded.Issues[closed.UID]
	require.Equal(t, closed.Status, replayed.Status)
	require.Equal(t, closed.Owner, replayed.Owner)
	require.Nil(t, replayed.AssignmentExpiresOn, "the event log must replay the cleared deadline")

	sweep, err := store.ExpireAssignments(ctx, db.ExpireAssignmentsParams{
		ProjectID: project.ID, Now: deadline.Add(time.Minute),
	})
	require.NoError(t, err)
	require.Empty(t, sweep, "a later sweep must not expire the retained owner")
	afterSweep, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, new("worker"), afterSweep.Owner)
	require.Nil(t, afterSweep.AssignmentExpiresOn)
	return nil
}

// checkImportStatusObservationAcknowledgement verifies a committed workflow
// observation cannot be replayed over a later local reopen.
func checkImportStatusObservationAcknowledgement(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "import-status-ack")
	require.NoError(t, err)
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	externalID := "task:example"
	batch := db.ImportBatchParams{
		ProjectID: project.ID, Source: "ticktick:example", Actor: "ticktick-sync",
		Items: []db.ImportItem{{
			ExternalID: externalID, Title: "Source task", Body: "Source body", Author: "ticktick-unknown",
			Status: "open", CreatedAt: base.Add(-time.Hour), UpdatedAt: base,
		}},
	}
	created, _, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, created.Created)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", externalID)
	require.NoError(t, err)
	require.NotNil(t, mapping.IssueID)

	observedAt := base.Add(10 * time.Minute)
	rawStatus := "2"
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{
		externalID: {Raw: &rawStatus, Version: observedAt},
	}
	batch.Items[0].Status = "closed"
	batch.Items[0].ClosedReason = new("done")
	batch.Items[0].ClosedAt = &observedAt
	closed, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, closed.Updated)
	require.Len(t, events, 1)

	_, _, changed, err := store.ReopenIssue(ctx, *mapping.IssueID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	opened, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", opened.Status)

	// Retrying the same checkpoint after a failed binding finalizer must not
	// re-close the issue after the owner has reopened it locally.
	batch.ImportStatusObservations[externalID] = db.IssueStatusObservation{Raw: &rawStatus, Version: observedAt.Add(time.Hour)}
	retried, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, retried.Unchanged)
	require.Empty(t, events)
	stillOpen, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", stillOpen.Status)
	return nil
}

// checkImportStatusKeepsLocalClosure verifies that a provider completion of an
// issue already closed locally keeps the local close reason and time, while a
// later provider reopen still applies.
func checkImportStatusKeepsLocalClosure(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "import-status-local-closure")
	require.NoError(t, err)
	base := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	externalID := "task:example"
	open := "0"
	batch := db.ImportBatchParams{
		ProjectID: project.ID, Source: "ticktick:example", Actor: "ticktick-sync",
		ImportStatusObservations: map[string]db.IssueStatusObservation{externalID: {Raw: &open, Version: base}},
		Items: []db.ImportItem{{
			ExternalID: externalID, Title: "Source task", Body: "Source body", Author: "ticktick-unknown",
			Status: "open", CreatedAt: base.Add(-time.Hour), UpdatedAt: base,
		}},
	}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, batch.Source, "issue", externalID)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssueWithEvents(ctx, *mapping.IssueID, "wontfix", "worker", "", nil)
	require.NoError(t, err)
	local, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)

	completed := "2"
	completedAt := base.Add(time.Hour)
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{externalID: {Raw: &completed, Version: completedAt}}
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "closed", new("done"), &completedAt
	result, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Unchanged)
	require.Empty(t, events)
	got, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	require.Equal(t, local.ClosedReason, got.ClosedReason)
	require.Equal(t, local.ClosedAt, got.ClosedAt)

	reopenedAt := base.Add(2 * time.Hour)
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{externalID: {Raw: &open, Version: reopenedAt}}
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "open", nil, nil
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	reopened, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "open", reopened.Status, "the completion was acknowledged, so a provider reopen is a real change")
	return nil
}

// Plane state-group edits leave work-item timestamps unchanged. Derived status
// may refresh only while the source still owns the stored scalar version.
func checkImportDerivedStatus(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "example-derived-status")
	require.NoError(t, err)
	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	batch := db.ImportBatchParams{ProjectID: p.ID, Source: "plane:example", Actor: "plane-sync", Items: []db.ImportItem{{ExternalID: "work-item:example", Title: "Source task", Body: "Source body", Author: "plane-unknown", Owner: new("plane:example-person"), Priority: new(int64(2)), Status: "open", CreatedAt: at.Add(-time.Hour), UpdatedAt: at}}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, p.ID, batch.Source, "issue", batch.Items[0].ExternalID)
	require.NoError(t, err)
	initial, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	// Existing import callers cannot gain equal-version status authority.
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "closed", new("done"), &at
	r, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, r.Unchanged)
	require.Empty(t, events)
	batch.ReconcileStatusForUnchanged = true
	// Unrelated same-version fields must never hitchhike on derived status.
	batch.Items[0].Body = "Untrusted same-version body"
	batch.Items[0].Owner = nil
	batch.Items[0].Priority = nil
	previous := initial
	for _, reason := range []string{"done", "wontfix", "", "done"} {
		item := &batch.Items[0]
		item.Status, item.ClosedReason, item.ClosedAt = "open", nil, nil
		if reason != "" {
			item.Status, item.ClosedReason, item.ClosedAt = "closed", new(reason), &at
		}
		r, events, err = store.ImportBatch(ctx, batch)
		require.NoError(t, err)
		require.Equal(t, 1, r.Updated)
		require.Len(t, events, 1)
		require.Equal(t, "issue.updated", events[0].Type)
		require.Equal(t, "plane-sync", events[0].Actor)
		var payload map[string]any
		require.NoError(t, json.Unmarshal([]byte(events[0].Payload), &payload))
		if item.Status != previous.Status {
			require.Equal(t, item.Status, payload["status"])
		} else {
			require.NotContains(t, payload, "status")
		}
		require.NotContains(t, payload, "body")
		require.NotContains(t, payload, "owner")
		require.NotContains(t, payload, "priority")
		if reason == "" {
			require.Nil(t, payload["closed_reason"])
			require.Nil(t, payload["closed_at"])
		} else {
			require.Equal(t, reason, payload["closed_reason"])
		}
		got, err := store.IssueByID(ctx, initial.ID)
		require.NoError(t, err)
		require.Equal(t, item.Status, got.Status)
		require.Equal(t, item.ClosedReason, got.ClosedReason)
		require.Equal(t, initial.Title, got.Title)
		require.Equal(t, initial.Body, got.Body)
		require.Equal(t, initial.Owner, got.Owner)
		require.Equal(t, initial.Priority, got.Priority)
		require.True(t, got.UpdatedAt.Equal(at))
		if got.Status != previous.Status {
			require.Greater(t, got.Revision, previous.Revision)
		}
		previous = got
		r, events, err = store.ImportBatch(ctx, batch)
		require.NoError(t, err)
		require.Equal(t, 1, r.Unchanged)
		require.Empty(t, events)
	}
	// An older source cannot reopen an issue or move the source observation back.
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "open", nil, nil
	batch.Items[0].UpdatedAt = at.Add(-time.Minute)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	got, err := store.IssueByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", got.Status)
	batch.Items[0].UpdatedAt = at
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: initial.ID, Body: new("Newer local work"), Actor: "editor"})
	require.NoError(t, err)
	local, err := store.IssueByID(ctx, initial.ID)
	require.NoError(t, err)
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	got, err = store.IssueByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, local, got)
	rawStatus := "0"
	batch.ImportStatusObservations = map[string]db.IssueStatusObservation{batch.Items[0].ExternalID: {Raw: &rawStatus, Version: at.Add(time.Hour)}}
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "open", nil, nil
	r, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Equal(t, 1, r.Updated)
	require.Len(t, events, 1)
	got, err = store.IssueByID(ctx, initial.ID)
	require.NoError(t, err)
	require.Equal(t, "open", got.Status)
	require.Equal(t, local.Title, got.Title)
	require.Equal(t, local.Body, got.Body)
	require.Equal(t, local.UpdatedAt, got.UpdatedAt)
	return nil
}

type claimedDerivedStatusFixture struct {
	batch           db.ImportBatchParams
	mapping, linked db.ImportMapping
	sibling         db.IssueSyncBinding
	closed          db.Issue
	at              time.Time
}

func checkDerivedImportClosureReason(t *testing.T, store db.Storage) error {
	for _, provider := range []string{"plane", "github"} {
		t.Run(provider, func(t *testing.T) {
			checkSourceClosureReason(t, store, provider)
		})
	}
	return nil
}

func checkSourceClosureReason(t *testing.T, store db.Storage, provider string) {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-closure-"+provider)
	require.NoError(t, err)
	at := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, at.Add(time.Hour), at)
	require.NoError(t, err)
	require.True(t, claimed)
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: binding.SourceKey, Actor: "sync", IssueSyncGuard: &db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: at.Add(time.Hour)}, ReconcileStatusForUnchanged: provider == "plane", Items: []db.ImportItem{{ExternalID: "item", Title: "Task", Author: "sync", Status: "closed", ClosedReason: new("done"), ClosedAt: &at, CreatedAt: at, UpdatedAt: at}}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", "item")
	require.NoError(t, err)
	sibling, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "ticktick", SourceKey: "ticktick:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	linked, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ObjectType: "issue", ExternalID: "issue", IssueID: mapping.IssueID})
	require.NoError(t, err)
	batch.Items[0].ClosedReason = new("wontfix")
	if provider == "github" {
		batch.Items[0].UpdatedAt = at.Add(time.Minute)
	}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.NotNil(t, issue.ClosedReason)
	require.Equal(t, "wontfix", *issue.ClosedReason)
	require.Empty(t, issueStatusPendingUID(t, store, linked.ID))
	localTitle := "Local edit"
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &localTitle, Actor: "worker"})
	require.NoError(t, err)
	batch.Items[0].ClosedReason = new("done")
	batch.Items[0].UpdatedAt = at.Add(2 * time.Minute)
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	issue, err = store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.NotNil(t, issue.ClosedReason)
	require.Equal(t, "wontfix", *issue.ClosedReason)
}

func checkRepeatedImportPreservesClosure(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newClaimedDerivedStatusFixture(t, store)
	b := f.batch
	b.Items[0].Status, b.Items[0].ClosedReason, b.Items[0].ClosedAt = "closed", new("done"), &f.at
	_, _, err := store.ImportBatch(ctx, b)
	require.NoError(t, err)
	b.Items[0].Title = "Updated title"
	b.Items[0].UpdatedAt = time.Now().UTC().Add(time.Hour)
	_, _, err = store.ImportBatch(ctx, b)
	require.NoError(t, err)
	got, err := store.IssueByID(ctx, *f.mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "Updated title", got.Title)
	require.Equal(t, f.closed.ClosedReason, got.ClosedReason)
	require.Equal(t, f.closed.ClosedAt, got.ClosedAt)
	return nil
}

func checkLegacyNewerImportDelivers(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	f := newClaimedDerivedStatusFixture(t, store)
	_, _, _, err := store.ReopenIssue(ctx, *f.mapping.IssueID, "worker")
	require.NoError(t, err)
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *f.mapping.IssueID, Title: new("Local edit"), Actor: "worker"})
	require.NoError(t, err)
	sqlStore := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = sqlStore.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status=NULL WHERE id=$1`, f.mapping.ID)
	require.NoError(t, err)
	b := f.batch
	b.Items[0].UpdatedAt = f.at.Add(time.Minute)
	b.Items[0].Status, b.Items[0].ClosedReason, b.Items[0].ClosedAt = "closed", new("done"), &f.at
	_, events, err := store.ImportBatch(ctx, b)
	require.NoError(t, err)
	issue, err := store.IssueByID(ctx, *f.mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, "closed", issue.Status)
	require.Equal(t, "Local edit", issue.Title)
	require.NotEmpty(t, events)
	pending := events[len(events)-1].UID
	require.Equal(t, pending, issueStatusPendingUID(t, store, f.linked.ID))
	_, events, err = store.ImportBatch(ctx, b)
	require.NoError(t, err)
	require.Empty(t, events)
	require.Equal(t, pending, issueStatusPendingUID(t, store, f.linked.ID))
	return nil
}

func newClaimedDerivedStatusFixture(t *testing.T, store db.Storage) claimedDerivedStatusFixture {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-derived-transition")
	require.NoError(t, err)
	at := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
	origin, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "plane", SourceKey: "plane:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, at.Add(time.Hour), at)
	require.NoError(t, err)
	require.True(t, claimed)
	guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: at.Add(time.Hour)}
	item := db.ImportItem{ExternalID: "item", Title: "Source task", Author: "plane-sync", Status: "open", CreatedAt: at, UpdatedAt: at}
	batch := db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "plane-sync", IssueSyncGuard: &guard, ReconcileStatusForUnchanged: true, Items: []db.ImportItem{item}}
	_, _, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, *mapping.IssueID, "wontfix", "worker", "Completed task", nil)
	require.NoError(t, err)
	closed, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	sibling, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	linked, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ExternalID: "issue", ObjectType: "issue", IssueID: mapping.IssueID})
	require.NoError(t, err)
	return claimedDerivedStatusFixture{batch: batch, mapping: mapping, linked: linked, sibling: sibling, closed: closed, at: at}
}

// A live same-version reclassification can propagate even across a newer
// native edit, without taking ownership of that edit's workflow fields.
func checkClaimedDerivedStatusTransition(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	fixture := newClaimedDerivedStatusFixture(t, store)
	batch, mapping, linked := fixture.batch, fixture.mapping, fixture.linked
	closed, sibling, at := fixture.closed, fixture.sibling, fixture.at
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "closed", new("done"), &at
	_, events, err := store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Len(t, events, 1)
	state, err := store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, closed, state)
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = "open", nil, nil
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Len(t, events, 1)
	desired, ok := db.IssueStatusEventDesiredForSource(events[0].Type, []byte(events[0].Payload), sibling.SourceKey)
	require.True(t, ok)
	require.Equal(t, "open", desired)
	state, err = store.IssueByID(ctx, *mapping.IssueID)
	require.NoError(t, err)
	require.Equal(t, closed, state, "a newer native close survives the source transition")
	require.Equal(t, events[0].UID, issueStatusPendingUID(t, store, linked.ID))
	_, events, err = store.ImportBatch(ctx, batch)
	require.NoError(t, err)
	require.Empty(t, events)
	return nil
}

func checkClaimedDerivedStatusBoundary(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	fixture := newClaimedDerivedStatusFixture(t, store)
	batch, mapping, at := fixture.batch, fixture.mapping, fixture.at
	guard := *batch.IssueSyncGuard
	// A cached, synthetic, or stale-claim item cannot establish a new
	// classification or acquire delivery authority at the same source version.
	candidate := batch
	candidate.Items = append([]db.ImportItem(nil), batch.Items...)
	candidate.Items[0].Status, candidate.Items[0].ClosedReason, candidate.Items[0].ClosedAt = "closed", new("done"), &at
	candidate.IssueSyncGuard = nil
	_, events, err := store.ImportBatch(ctx, candidate)
	require.NoError(t, err)
	require.Empty(t, events)
	candidate.IssueSyncGuard = &guard
	candidate.ReconcileLabelsForUnchanged = map[string][]string{}
	_, events, err = store.ImportBatch(ctx, candidate)
	require.NoError(t, err)
	require.Empty(t, events)
	staleGuard := guard
	staleGuard.StartedAt = staleGuard.StartedAt.Add(time.Second)
	stale := batch
	stale.Items = append([]db.ImportItem(nil), batch.Items...)
	stale.Items[0].Status, stale.Items[0].ClosedReason, stale.Items[0].ClosedAt = "closed", new("done"), &at
	stale.IssueSyncGuard = &staleGuard
	_, _, err = store.ImportBatch(ctx, stale)
	require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
	var effective *string
	require.NoError(t, store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}).QueryRowContext(ctx, `SELECT observed_effective_status FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&effective))
	require.Equal(t, new("open"), effective)

	return nil
}

// checkClaimedTransitionAfterTitleEdit separates source status from a newer local title.
func checkClaimedTransitionAfterTitleEdit(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	for _, withSibling := range []bool{false, true} {
		name := "example-title-only"
		if withSibling {
			name = "example-title-sibling"
		}
		t.Run(name, func(t *testing.T) {
			project, err := store.CreateProject(ctx, name)
			require.NoError(t, err)
			base := time.Date(2020, 9, 1, 10, 0, 0, 0, time.UTC)
			origin, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "linear", SourceKey: "linear:00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", RemoteID: "00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"one-way"}`), IntervalSeconds: 60})
			require.NoError(t, err)
			_, claimed, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, base.Add(time.Hour), base)
			require.NoError(t, err)
			require.True(t, claimed)
			guard := db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: base.Add(time.Hour)}
			item := db.ImportItem{ExternalID: "item", Title: "Source task", Author: "linear-sync", Status: "open", CreatedAt: base, UpdatedAt: base}
			batch := db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "linear-sync", IssueSyncGuard: &guard, SourceOwnsOwner: true, Items: []db.ImportItem{item}}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			mapping, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
			require.NoError(t, err)
			var linked db.ImportMapping
			if withSibling {
				sibling, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
				require.NoError(t, err)
				linked, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: sibling.SourceKey, ExternalID: "issue", ObjectType: "issue", IssueID: mapping.IssueID})
				require.NoError(t, err)
			}
			_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: *mapping.IssueID, Title: new("Local title"), Actor: "editor"})
			require.NoError(t, err)
			local, err := store.IssueByID(ctx, *mapping.IssueID)
			require.NoError(t, err)
			closedAt := base.Add(time.Minute)
			batch.Items[0].Owner = new("source-owner")
			batch.Items[0].UpdatedAt, batch.Items[0].Status, batch.Items[0].ClosedReason, batch.Items[0].ClosedAt = closedAt, "closed", new("done"), &closedAt
			_, events, err := store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			issue, err := store.IssueByID(ctx, *mapping.IssueID)
			require.NoError(t, err)
			require.Equal(t, "Local title", issue.Title)
			require.Equal(t, "closed", issue.Status, "a source transition applies after an unrelated local title edit; sibling=%v", withSibling)
			require.Len(t, events, 1)
			require.Equal(t, new("source-owner"), issue.Owner)
			require.Equal(t, local.UpdatedAt, issue.UpdatedAt)
			if withSibling {
				require.Equal(t, events[0].UID, issueStatusPendingUID(t, store, linked.ID))
			}
			_, events, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
	return nil
}
