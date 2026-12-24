package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkProviderClosedRecurrence pins that a provider's done close advances the
// repeat of a synced issue exactly once, in one-way content imports and in
// separate two-way status observations.
func checkProviderClosedRecurrence(t *testing.T, store db.Storage) error {
	for _, mode := range []string{"one-way", "two-way"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			project, err := store.CreateProject(ctx, "synced-repeat-"+mode)
			require.NoError(t, err)
			binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{
				ProjectID: project.ID, Provider: "github", SourceKey: "github:" + mode, RemoteID: mode,
				DisplayName: "example-owner/example-repo", Config: jsontext.Value(`{"status_sync":"` + mode + `"}`), IntervalSeconds: 60,
			})
			require.NoError(t, err)
			at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
			importStatus := func(status, reason string) []db.Event {
				t.Helper()
				at = at.Add(time.Hour)
				item := db.ImportItem{ExternalID: "issue-id:1", Title: "Weekly report", Author: "user-a", Status: status, CreatedAt: at.Add(-24 * time.Hour), UpdatedAt: at}
				if status == "closed" {
					item.ClosedReason, item.ClosedAt = &reason, &at
				}
				_, events, err := store.ImportBatch(ctx, db.ImportBatchParams{ProjectID: project.ID, Source: binding.SourceKey, Actor: "github-sync", SourceOwnsContent: true, Items: []db.ImportItem{item}})
				require.NoError(t, err)
				return events
			}
			importStatus("open", "")
			mapping, err := store.ImportMappingBySource(ctx, project.ID, binding.SourceKey, "issue", "issue-id:1")
			require.NoError(t, err)
			require.NotNil(t, mapping.IssueID)
			issue, err := store.IssueByID(ctx, *mapping.IssueID)
			require.NoError(t, err)

			observe := importStatus
			if mode == "two-way" {
				started := time.Now().UTC().Truncate(time.Millisecond)
				_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, "github", started, started.Add(-time.Hour))
				require.NoError(t, err)
				require.True(t, claimed)
				observe = func(status, reason string) []db.Event {
					t.Helper()
					at = at.Add(time.Hour)
					_, events, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
						Guard:     db.IssueSyncImportGuard{BindingID: binding.ID, Provider: "github", StartedAt: started},
						MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: issue.UID,
						Observation: db.IssueStatusObservation{Raw: &status, Version: at}, Status: status, ClosedReason: reason,
					})
					require.NoError(t, err)
					return events
				}
			}
			created, err := store.CreateRecurrenceForIssue(ctx, db.CreateRecurrenceForIssueIn{
				IssueID: issue.ID, IfMatchRev: &issue.Revision,
				Recurrence: db.CreateRecurrenceIn{ProjectID: project.ID, Actor: "user-a", Rule: "FREQ=WEEKLY", DTStart: "2026-10-12", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "Weekly report"}},
			})
			require.NoError(t, err)
			occurrences := func() []string {
				t.Helper()
				issues, err := store.ListIssues(ctx, db.ListIssuesParams{ProjectID: project.ID})
				require.NoError(t, err)
				var keys []string
				for _, listed := range issues {
					if listed.RecurrenceID != nil && *listed.RecurrenceID == created.Recurrence.ID && listed.OccurrenceKey != nil {
						keys = append(keys, *listed.OccurrenceKey)
					}
				}
				return keys
			}

			// Another reason stops the series, as it does in Kata.
			require.Len(t, observe("closed", "wontfix"), 1)
			require.Equal(t, []string{"2026-10-12"}, occurrences())
			observe("open", "")

			// Imports still update a deleted task, but closing it advances nothing.
			if mode == "one-way" {
				_, _, _, err = store.SoftDeleteIssue(ctx, issue.ID, "user-a", "")
				require.NoError(t, err)
				require.Len(t, observe("closed", "done"), 1)
				require.Empty(t, occurrences())
				_, _, _, err = store.RestoreIssue(ctx, issue.ID, "user-a")
				require.NoError(t, err)
				observe("open", "")
			}
			events := observe("closed", "done")
			types := make([]string, 0, len(events))
			for _, event := range events {
				types = append(types, event.Type)
			}
			require.Equal(t, []string{"issue.updated", "issue.created", "recurrence.materialized"}, types)
			want := []string{"2026-10-12", "2026-10-19"}
			require.ElementsMatch(t, want, occurrences())

			// Seeing the close again, or a reopen and another close, adds nothing.
			observe("closed", "done")
			observe("open", "")
			observe("closed", "done")
			require.ElementsMatch(t, want, occurrences())
		})
	}
	return nil
}
