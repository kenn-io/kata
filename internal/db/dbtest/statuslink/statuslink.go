// Package statuslink holds storage conformance checks for linked tracker tasks.
package statuslink

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func linkPending(t *testing.T, store db.Storage, source string) string {
	t.Helper()
	for m, err := range store.ExportImportMappings(t.Context(), db.ExportFilter{}) {
		require.NoError(t, err)
		if m.Source == source {
			if m.PendingEventUID == nil {
				return ""
			}
			return *m.PendingEventUID
		}
	}
	t.Fatal("missing mapping", source)
	return ""
}

// Fanout checks that a status change from one linked tracker reaches the others.
func Fanout(collect func(context.Context, db.Storage, db.ExportFilter) ([]db.ImportRecord, error)) func(*testing.T, db.Storage) error {
	return func(t *testing.T, store db.Storage) error {
		return fanout(t, store, collect)
	}
}

func fanout(t *testing.T, store db.Storage, collect func(context.Context, db.Storage, db.ExportFilter) ([]db.ImportRecord, error)) error {
	for _, viaImport := range []bool{false, true} {
		name := "observation"
		if viaImport {
			name = "import"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, name)
			require.NoError(t, err)
			bind := func(provider, config string) db.IssueSyncBinding {
				b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: provider, SourceKey: provider + ":" + name, RemoteID: name, DisplayName: name, Config: []byte(config), IntervalSeconds: 60})
				require.NoError(t, err)
				return b
			}
			origin := bind("github", `{"status_sync":"two-way"}`)
			target := bind("todoist", `{"status_sync":"two-way","link_only":true}`)
			now := time.Now().UTC().Truncate(time.Millisecond)
			item := db.ImportItem{ExternalID: "issue:example", Title: "Task", Body: "Description", Author: "worker", Status: "open", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)}
			batch := db.ImportBatchParams{ProjectID: project.ID, Source: origin.SourceKey, Actor: "github-sync", Items: []db.ImportItem{item}}
			_, _, err = store.ImportBatch(ctx, batch)
			require.NoError(t, err)
			m, err := store.ImportMappingBySource(ctx, project.ID, origin.SourceKey, "issue", item.ExternalID)
			require.NoError(t, err)
			p := store.(db.IssuePublicationStore)
			req := db.IssuePublicationClaimParams{ProjectID: project.ID, IssueID: *m.IssueID, Provider: target.Provider, Link: true, Now: now, StaleBefore: now.Add(-time.Hour)}
			c, err := p.ClaimIssuePublication(ctx, req)
			require.NoError(t, err)
			linked, _, err := p.AttachIssuePublication(ctx, db.IssuePublicationAttach{Guard: c.Guard, Link: true, Actor: "worker", Remote: db.IssuePublicationRemote{ExternalID: "task:123", Version: now, Status: "open"}})
			require.NoError(t, err)
			require.NoError(t, p.ReleaseIssuePublication(ctx, c.Guard))
			published, err := p.ClaimIssuePublication(ctx, db.IssuePublicationClaimParams{ProjectID: project.ID, IssueID: req.IssueID, Provider: origin.Provider})
			require.NoError(t, err)
			require.Equal(t, m.ID, published.Mapping.ID)
			if viaImport {
				batch.Items[0].Status = "closed"
				batch.Items[0].ClosedReason = new("done")
				batch.Items[0].ClosedAt = &now
				batch.Items[0].UpdatedAt = now.Add(time.Minute)
				_, _, err = store.ImportBatch(ctx, batch)
				require.NoError(t, err)
			} else {
				_, ok, err := store.ClaimIssueSyncBinding(ctx, origin.ID, origin.Provider, now, req.StaleBefore)
				require.NoError(t, err)
				require.True(t, ok)
				changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{Guard: db.IssueSyncImportGuard{BindingID: origin.ID, Provider: origin.Provider, StartedAt: now}, MappingID: m.ID, ExternalID: m.ExternalID, IssueUID: c.Issue.UID, Status: "closed", Observation: db.IssueStatusObservation{Raw: new("closed"), Version: now}})
				require.NoError(t, err)
				require.True(t, changed)
			}
			require.Empty(t, linkPending(t, store, origin.SourceKey))
			pending := linkPending(t, store, target.SourceKey)
			require.NotEmpty(t, pending)
			records, err := collect(ctx, store, db.ExportFilter{IncludeDeleted: true})
			require.NoError(t, err)
			require.NoError(t, store.ImportReplay(ctx, records, db.ImportOptions{PreserveIssueSyncBindingEnabled: true}))
			require.Equal(t, pending, linkPending(t, store, target.SourceKey))
			_, ok, err := store.ClaimIssueSyncBinding(ctx, target.ID, target.Provider, now, req.StaleBefore)
			require.NoError(t, err)
			require.True(t, ok)
			guard := db.IssueSyncImportGuard{BindingID: target.ID, Provider: target.Provider, StartedAt: now}
			current, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, linked.ID)
			require.NoError(t, err)
			require.Equal(t, "closed", db.IssueStatusEventDesired(*current.PendingEvent))
			if !viaImport {
				_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
				require.ErrorIs(t, err, db.ErrIssueSyncAlreadyRunning)
				req.StaleBefore = now.Add(time.Hour)
				_, _, err = p.UnlinkIssueStatus(ctx, req, "worker")
				require.NoError(t, err)
			}
		})
	}
	return nil
}
