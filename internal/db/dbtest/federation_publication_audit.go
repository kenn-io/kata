package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federationpublication"
)

func runFederationPublicationAuditHistory(t *testing.T, target db.Storage, backend Backend) {
	for _, kind := range []string{"claim", "schedule"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			source := backend.Open(t)
			t.Cleanup(func() { _ = source.Close() })
			project, _, err := source.CreateProjectAndEvent(ctx, "audit-"+kind, "writer")
			require.NoError(t, err)
			issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Audit", Author: "writer", Metadata: map[string]jsontext.Value{"scheduled_on": jsontext.Value(`"2026-09-16"`)}})
			require.NoError(t, err)
			var eventUIDs []string
			if kind == "claim" {
				now := time.Now().UTC()
				principal := db.ClaimPrincipal{HolderInstanceUID: source.InstanceUID(), Holder: "writer", ClientKind: "agent"}
				acquired, err := source.AcquireClaim(ctx, db.AcquireClaimParams{ProjectID: project.ID, IssueRef: issue.ShortID, Principal: principal, ClaimKind: "hard", Now: now})
				require.NoError(t, err)
				released, err := source.ReleaseClaim(ctx, db.ReleaseClaimParams{ProjectID: project.ID, IssueRef: issue.ShortID, Principal: principal, Now: now.Add(time.Second)})
				require.NoError(t, err)
				eventUIDs = []string{acquired.Event.UID, released.Event.UID}
			} else {
				var floor time.Time
				reached, err := source.ReconcileDueNotification(ctx, db.ReconcileDueNotificationIn{IssueID: issue.ID, Now: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), DefaultTimezone: "UTC", ScheduledReachedFloor: &floor})
				require.NoError(t, err)
				require.NotNil(t, reached.Reached)
				eventUIDs = []string{reached.Reached.UID}
			}
			document, err := federationpublication.Capture(ctx, source, project.ID, db.FederationPublication{OperationUID: map[string]string{"claim": "01K00000000000000000000005", "schedule": "01K00000000000000000000006"}[kind], SourceInstanceUID: source.InstanceUID(), ProjectUID: project.UID, TargetInstanceUID: target.InstanceUID(), ProjectName: project.Name})
			require.NoError(t, err)
			result, err := target.(db.FederationPublicationStore).PublishFederationProject(ctx, document, "publisher")
			require.NoError(t, err)
			events, err := target.EventsByUIDs(ctx, result.Project.ID, eventUIDs)
			require.NoError(t, err)
			require.Len(t, events, len(eventUIDs))
			types := make([]string, 0, len(events))
			for _, event := range events {
				types = append(types, event.Type)
			}
			if kind == "claim" {
				require.ElementsMatch(t, []string{"claim.acquired", "claim.released"}, types)
			} else {
				require.Equal(t, []string{"issue.scheduled_reached"}, types)
			}
		})
	}
}
