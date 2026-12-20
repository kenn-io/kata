package dbtest

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func issueStatusPendingUID(t *testing.T, store db.Storage, mappingID int64) string {
	t.Helper()
	var uid *string
	require.NoError(t, store.(interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}).QueryRowContext(t.Context(), `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, mappingID).Scan(&uid))
	if uid == nil {
		return ""
	}
	return *uid
}

// checkIssueStatusFanOut covers one issue mapped under several bindings: a
// status change arriving from one binding queues a write on the issue's other
// two-way mappings and never on its origin.
func checkIssueStatusFanOut(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	fixture, err := createIssueFixture(ctx, store, "example-project", "Mapped task", "worker", nil)
	require.NoError(t, err)
	issue := fixture.Issue
	type target struct {
		binding db.IssueSyncBinding
		mapping db.ImportMapping
	}
	bind := func(provider, remote, mode string) target {
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
			ProjectID: fixture.Project.ID, Provider: provider, SourceKey: provider + ":" + remote,
			RemoteID: remote, DisplayName: "Example tasks", AddSource: true,
			Config: jsontext.Value(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60,
		})
		require.NoError(t, err)
		mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: fixture.Project.ID, Source: binding.SourceKey, ExternalID: provider + "-item", ObjectType: "issue", IssueID: &issue.ID})
		require.NoError(t, err)
		return target{binding: binding, mapping: mapping}
	}
	origin := bind("notion", "first", "two-way")
	sibling := bind("github", "example-source", "two-way")
	undelivered := bind("notion", "second", "two-way")
	oneWay := bind("linear", "00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", "one-way")
	paused := bind("plane", "example-source", "two-way")
	_, err = store.DisableIssueSyncBindingByID(ctx, paused.binding.ID)
	require.NoError(t, err)
	pending := func(tg target) string { return issueStatusPendingUID(t, store, tg.mapping.ID) }
	base := issue.CreatedAt.Add(time.Minute).UTC()
	claim := func(tg target, at time.Time) db.IssueSyncImportGuard {
		_, claimed, err := store.ClaimIssueSyncBinding(ctx, tg.binding.ID, tg.binding.Provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		return db.IssueSyncImportGuard{BindingID: tg.binding.ID, Provider: tg.binding.Provider, StartedAt: at}
	}
	writer := store.(db.IssueStatusWriter)
	reader := store.(db.IssueStatusReader)
	done := "done"

	originGuard := claim(origin, base)
	observe := func(at time.Time, status, serviced string) (bool, []db.Event) {
		changed, events, err := writer.ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: originGuard, MappingID: origin.mapping.ID, ExternalID: origin.mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &done, Version: at}, Status: status, ServicedEventUID: serviced})
		require.NoError(t, err)
		return changed, events
	}
	changed, events := observe(base, "closed", "")
	require.True(t, changed)
	require.Len(t, events, 1)
	inbound := events[0]
	require.Empty(t, pending(origin), "the originating mapping gets no intent, so there is no echo")
	require.Equal(t, inbound.UID, pending(sibling), "a two-way sibling receives the inbound close")
	require.Equal(t, inbound.UID, pending(undelivered), "a second source of the originating provider also receives the close")
	require.Empty(t, pending(oneWay), "one-way siblings receive no intent")
	require.Equal(t, inbound.UID, pending(paused), "paused two-way siblings retain intent")

	// A live regrouping can change the effective status while both the raw
	// option and provider timestamp remain unchanged. It queues delivery but
	// cannot rewrite already-matching native close metadata.
	sqlWriter := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	_, err = sqlWriter.ExecContext(ctx, `UPDATE import_mappings SET observed_effective_status='open' WHERE id=$1`, origin.mapping.ID)
	require.NoError(t, err)
	before, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	changed, events = observe(base, "closed", "")
	require.False(t, changed)
	require.Len(t, events, 1)
	inbound = events[0]
	require.Empty(t, pending(origin))
	require.Equal(t, inbound.UID, pending(sibling))
	require.Equal(t, inbound.UID, pending(undelivered))
	after, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	changed, events = observe(base, "closed", "")
	require.False(t, changed)
	require.Empty(t, events)

	// Corrupt state must not deliver an inbound event back to its source.
	_, err = sqlWriter.ExecContext(ctx, `UPDATE import_mappings SET pending_event_uid=$1 WHERE id=$2`, inbound.UID, origin.mapping.ID)
	require.NoError(t, err)
	_, err = reader.IssueStatusMappingByID(ctx, originGuard, origin.mapping.ID)
	require.ErrorIs(t, err, db.ErrImportValidation)
	_, err = sqlWriter.ExecContext(ctx, `UPDATE import_mappings SET pending_event_uid=NULL WHERE id=$1`, origin.mapping.ID)
	require.NoError(t, err)

	// The sibling's worker sees the inbound event as its pending status write,
	// and its acknowledgement clears only that mapping; a sibling whose write
	// has not gone through keeps it.
	siblingGuard := claim(sibling, base)
	current, err := reader.IssueStatusMappingByID(ctx, siblingGuard, sibling.mapping.ID)
	require.NoError(t, err)
	require.NotNil(t, current.PendingEvent)
	require.Equal(t, inbound.UID, current.PendingEvent.UID)
	ack := db.IssueStatusObservationParams{Guard: siblingGuard, MappingID: sibling.mapping.ID, ExternalID: sibling.mapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &done, Version: base}, Status: "open", ServicedEventUID: inbound.UID}
	_, _, err = writer.ObserveIssueStatus(ctx, ack)
	require.ErrorIs(t, err, db.ErrImportValidation, "an acknowledgement must match the status the event asks for")
	ack.Status = "closed"
	changed, events, err = writer.ObserveIssueStatus(ctx, ack)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, events)
	require.Empty(t, pending(sibling))
	require.Equal(t, inbound.UID, pending(undelivered))

	_, _, changed, err = store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	require.True(t, changed)

	// Content imported through another two-way binding closes the issue; the
	// other mappings receive that change and the importer's own does not. Its
	// mapping is added after the reopen so only the import can fill it.
	importer := bind("todoist", "example-source", "two-way")
	reopenedIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	importerGuard := claim(importer, base)
	closedAt := reopenedIssue.UpdatedAt.Add(time.Minute).UTC()
	item := db.ImportItem{ExternalID: importer.mapping.ExternalID, Title: issue.Title, Body: issue.Body, Author: "todoist-sync", CreatedAt: issue.CreatedAt, UpdatedAt: closedAt, Status: "closed", ClosedReason: &done, ClosedAt: &closedAt}
	_, imported, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: fixture.Project.ID, Source: importer.binding.SourceKey, Actor: "todoist-sync", IssueSyncGuard: &importerGuard, Items: []db.ImportItem{item}})
	require.NoError(t, err)
	require.Len(t, imported, 1)
	closedIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", closedIssue.Status)
	require.Equal(t, imported[0].UID, pending(origin))
	require.Equal(t, imported[0].UID, pending(sibling))
	require.Equal(t, imported[0].UID, pending(undelivered))
	require.Empty(t, pending(importer), "the importing mapping gets no intent, so there is no echo")
	require.Empty(t, pending(oneWay))
	require.Equal(t, imported[0].UID, pending(paused))

	// An unguarded import retains existing delivery intent, even when its
	// newer content includes a different status.
	_, _, changed, err = store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	require.NotEmpty(t, pending(importer))
	openIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	closedAt = openIssue.UpdatedAt.Add(time.Minute)
	item.UpdatedAt, item.ClosedAt = closedAt, &closedAt
	prior := pending(importer)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: fixture.Project.ID, Source: importer.binding.SourceKey, Actor: "todoist-sync", IssueSyncGuard: &importerGuard, ManageStatusSeparately: true, Items: []db.ImportItem{item}})
	require.NoError(t, err)
	require.Equal(t, prior, pending(importer), "a guarded two-way import preserves pending precedence")
	closedAt = closedAt.Add(time.Minute)
	item.UpdatedAt, item.ClosedAt = closedAt, &closedAt
	_, imported, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: fixture.Project.ID, Source: importer.binding.SourceKey, Actor: "todoist-sync", Items: []db.ImportItem{item}})
	require.NoError(t, err)
	require.Len(t, imported, 1)
	require.Equal(t, prior, pending(importer), "unguarded imports cannot clear origin intent")
	require.Equal(t, prior, pending(sibling))
	require.Equal(t, prior, pending(paused))
	require.Empty(t, pending(oneWay))
	// A project attached as a spoke must not enqueue inbound tracker changes.
	spokeProject, err := store.CreateProject(ctx, "example-spoke")
	require.NoError(t, err)
	spokeIssue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: spokeProject.ID, Title: "Spoke task", Author: "worker"})
	require.NoError(t, err)
	spokeBinding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: spokeProject.ID, Provider: "github", SourceKey: "github:spoke", RemoteID: "spoke", DisplayName: "Spoke", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
	require.NoError(t, err)
	spokeMapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: spokeProject.ID, Source: spokeBinding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &spokeIssue.ID})
	require.NoError(t, err)
	_, err = store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: spokeProject.ID, Source: "linear:spoke", ExternalID: "item", ObjectType: "issue", IssueID: &spokeIssue.ID})
	require.NoError(t, err)
	// Model a restored legacy spoke with an existing sync binding; current setup rejects it.
	_, err = sqlWriter.ExecContext(ctx, `INSERT INTO federation_bindings(project_id,role,hub_url,hub_project_id,hub_project_uid,bound_actor,push_enabled) VALUES($1,'spoke','https://hub.example',$2,$3,'worker',1)`, spokeProject.ID, fixture.Project.ID, fixture.Project.UID)
	require.NoError(t, err)
	spokeAt := spokeIssue.UpdatedAt.Add(time.Minute)
	_, _, err = store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: spokeProject.ID, Source: "linear:spoke", Actor: "worker", Items: []db.ImportItem{{ExternalID: "item", Title: spokeIssue.Title, Author: "worker", CreatedAt: spokeIssue.CreatedAt, UpdatedAt: spokeAt, Status: "closed", ClosedAt: &spokeAt}}})
	require.NoError(t, err)
	require.Empty(t, pending(target{mapping: spokeMapping}), "spokes do not enqueue inbound status delivery")
	return nil
}

// checkIssueStatusFanOutSettles preserves a linked close across repeated
// one-way imports, including an import with newer content.
func checkIssueStatusFanOutSettles(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	bind := func(provider, remote, mode string) db.IssueSyncBinding {
		binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":" + remote, RemoteID: remote, DisplayName: "Example tasks", Config: jsontext.Value(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		return binding
	}
	owner := bind("linear", "00000000-0000-0000-0000-000000000001/00000000-0000-0000-0000-000000000002", "one-way")
	link := bind("github", "example-source", "two-way")
	paused := bind("todoist", "example-source", "two-way")
	_, err = store.DisableIssueSyncBindingByID(ctx, paused.ID)
	require.NoError(t, err)
	version := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	claim := func(binding db.IssueSyncBinding) db.IssueSyncImportGuard {
		_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, version.Add(time.Hour), version)
		require.NoError(t, err)
		require.True(t, claimed)
		return db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: version.Add(time.Hour)}
	}
	ownerGuard, linkGuard := claim(owner), claim(link)
	item := db.ImportItem{ExternalID: "linear-item", Title: "Mapped task", Author: "linear-sync", CreatedAt: version, UpdatedAt: version, Status: "open"}
	importOwner := func() []db.Event {
		_, events, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: owner.SourceKey, Actor: "linear-sync", IssueSyncGuard: &ownerGuard, ReconcileStatusForUnchanged: true, Items: []db.ImportItem{item}})
		require.NoError(t, err)
		return events
	}
	importOwner()
	ownerMapping, err := store.ImportMappingBySource(ctx, project.ID, owner.SourceKey, "issue", item.ExternalID)
	require.NoError(t, err)
	require.NotNil(t, ownerMapping.IssueID)
	issue, err := store.IssueByID(ctx, *ownerMapping.IssueID)
	require.NoError(t, err)
	linkMapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: link.SourceKey, ExternalID: "github-item", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	pausedMapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: paused.SourceKey, ExternalID: "todoist-item", ObjectType: "issue", IssueID: &issue.ID})
	require.NoError(t, err)
	pending := func(mappingID int64) string { return issueStatusPendingUID(t, store, mappingID) }
	read := 0
	observeLink := func(status, serviced string) []db.Event {
		read++
		raw := status
		_, events, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: linkGuard, MappingID: linkMapping.ID, ExternalID: linkMapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: version.Add(time.Duration(read) * time.Minute)}, Status: status, ServicedEventUID: serviced})
		require.NoError(t, err)
		return events
	}

	// A repeated source value cannot undo a close or replace its pending intent.
	closed := observeLink("closed", "")
	require.Len(t, closed, 1)
	require.Equal(t, closed[0].UID, pending(pausedMapping.ID))
	require.Empty(t, importOwner())
	require.Empty(t, pending(linkMapping.ID), "the originating link receives no echo")
	require.Equal(t, closed[0].UID, pending(pausedMapping.ID))
	item.Title = "Updated title"
	item.UpdatedAt = version.Add(30 * time.Minute)
	require.Len(t, importOwner(), 1)
	require.Equal(t, closed[0].UID, pending(pausedMapping.ID))
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", current.Status)
	require.Equal(t, item.Title, current.Title)
	ownerState, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, ownerGuard, ownerMapping.ID)
	require.NoError(t, err)
	require.Empty(t, ownerState.State.PendingEventUID, "the one-way origin receives no echo")

	// The paused sibling catches up and acknowledges exactly the close intent.
	paused = bind("todoist", "example-source", "two-way")
	pausedGuard := claim(paused)
	raw := "closed"
	_, events, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: pausedGuard, MappingID: pausedMapping.ID, ExternalID: pausedMapping.ExternalID, IssueUID: issue.UID, Observation: db.IssueStatusObservation{Raw: &raw, Version: version.Add(time.Hour)}, Status: "closed", ServicedEventUID: closed[0].UID})
	require.NoError(t, err)
	require.Empty(t, events)
	require.Empty(t, pending(pausedMapping.ID))
	for range 3 {
		require.Empty(t, importOwner())
		require.Empty(t, observeLink("closed", ""))
	}
	settled, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, "closed", settled.Status)

	// A newly classified source transition still reaches siblings when Kata
	// already has that status, without changing the native workflow fields.
	item.Status, item.ClosedReason, item.ClosedAt = "closed", new("done"), &item.UpdatedAt
	transition := importOwner()
	require.Len(t, transition, 1)
	desired, ok := db.IssueStatusEventDesiredForSource(transition[0].Type, []byte(transition[0].Payload), link.SourceKey)
	require.True(t, ok)
	require.Equal(t, "closed", desired)
	require.Equal(t, transition[0].UID, pending(linkMapping.ID))
	require.Equal(t, transition[0].UID, pending(pausedMapping.ID))
	unchanged, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, settled, unchanged)
	require.Empty(t, importOwner())
	require.Equal(t, transition[0].UID, pending(linkMapping.ID))

	// A source transition and a content update share one event when Kata
	// already matches the source's new status.
	_, _, changed, err := store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	require.True(t, changed)
	reopenedIssue, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	item.Status, item.ClosedReason, item.ClosedAt = "open", nil, nil
	item.Title = "Another title"
	item.UpdatedAt = reopenedIssue.UpdatedAt.Add(time.Minute)
	contentTransition := importOwner()
	require.Len(t, contentTransition, 1)
	desired, ok = db.IssueStatusEventDesiredForSource(contentTransition[0].Type, []byte(contentTransition[0].Payload), link.SourceKey)
	require.True(t, ok)
	require.Equal(t, "open", desired)
	retitled, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	require.Equal(t, item.Title, retitled.Title)
	require.Equal(t, contentTransition[0].UID, pending(linkMapping.ID))
	require.Equal(t, contentTransition[0].UID, pending(pausedMapping.ID))
	return nil
}
