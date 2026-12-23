package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation/federationtest"
)

// R4/A9: supported root recurrence operations must leave ordinary issue sync working.
func TestRelayRootRecurrenceKeepsContentFlow(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			root := federationtest.NewRecoveryRoot(t, backend)
			personal := federationtest.NewRelayMatrixNode(t, backend, "personal-member")
			federationtest.EnrollRelayMatrixReplica(t, root, personal, "personal-alias", true)
			federationtest.SyncRelayMatrixNode(t, personal)
			rec, event, err := root.Store.CreateRecurrence(t.Context(), db.CreateRecurrenceIn{ProjectID: root.Project.ID, Rule: "FREQ=DAILY", DTStart: "2026-10-04", Timezone: "UTC", Actor: root.Account, Template: db.RecurrenceTemplate{Title: "Daily ordinary work"}})
			require.NoError(t, err)
			require.Equal(t, "recurrence.created", event.Type)
			title := "Updated daily ordinary work"
			_, err = root.Store.PatchRecurrence(t.Context(), db.PatchRecurrenceIn{RecurrenceID: rec.ID, IfMatchRev: rec.Revision, Actor: root.Account, Update: db.RecurrenceUpdate{TemplateTitle: &title}})
			require.NoError(t, err)
			materialized, err := root.Store.MaterializeNext(t.Context(), rec.ID, "2026-10-03", root.Account)
			require.NoError(t, err)
			require.NotEmpty(t, materialized.NewIssueUID)
			current, err := root.Store.GetRecurrenceByID(t.Context(), rec.ID)
			require.NoError(t, err)
			_, err = root.Store.SoftDeleteRecurrence(t.Context(), db.SoftDeleteRecurrenceIn{RecurrenceID: rec.ID, IfMatchRev: current.Revision, Actor: root.Account})
			require.NoError(t, err)
			issue, _, err := root.Store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: root.Project.ID, Title: "Content after recurrence", Author: root.Account})
			require.NoError(t, err)
			federationtest.SyncRelayMatrixNode(t, personal)
			_, err = personal.Store.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			received, err := personal.Store.IssueByUID(t.Context(), materialized.NewIssueUID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, title, received.Title)
			localRecurrences, err := personal.Store.ListRecurrencesByProject(t.Context(), personal.Project.ID)
			require.NoError(t, err)
			require.Empty(t, localRecurrences, "recurrence scheduling remains with its source instance")
		})
	}
}
