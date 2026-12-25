package sqlitestore

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/notification"
)

// A reminder that a synced copy's upload removed stays handled after a later
// reply to the same recipient is written and cleared.
func TestReconcileDueNotificationKeepsARestatedRemovalAfterALaterReply(t *testing.T) {
	ctx := t.Context()
	d, project, _ := incrementalTestStore(t)
	issue, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "scheduled", Author: "tester",
		Metadata: map[string]jsontext.Value{"scheduled_on": []byte(`"2020-01-01"`)},
	})
	require.NoError(t, err)
	key := notification.MetadataKey("tester")
	due := db.ReconcileDueNotificationIn{IssueID: issue.ID, Now: time.Now(), DefaultTimezone: "UTC"}
	sent, err := d.ReconcileDueNotification(ctx, due)
	require.NoError(t, err)
	require.NotNil(t, sent.Event)

	spokeUID := mustNewUID(t)
	enrollment, err := d.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spokeUID, ProjectID: &project.ID, Actor: "tester",
		Capabilities: "pull,push", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	newer := time.Now().Add(time.Minute).UTC()
	copyWithoutReminder := db.RemoteEvent{
		EventUID: mustNewUID(t), OriginInstanceUID: spokeUID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueUID: &issue.UID, Type: "issue.snapshot", Actor: "tester",
		Payload: jsontext.Value(fmt.Sprintf(
			`{"uid":%q,"short_id":%q,"title":"scheduled","body":"","author":"tester","status":"open","metadata":{"scheduled_on":"2020-01-01"},"created_at":"2026-05-23T11:00:00.000Z","updated_at":%q}`,
			issue.UID, issue.ShortID, newer.Format(db.EventTimestampFormat))),
		HLCPhysicalMS: newer.UnixMilli(), CreatedAt: newer,
	}
	signRemoteEvent(t, &copyWithoutReminder)
	_, err = d.IngestFederationEvents(ctx, db.FederationIngestParams{
		EventFeatures: db.SupportedEventFeatures, ProjectID: project.ID,
		FederationEnrollmentID: enrollment.Enrollment.ID, SpokeInstanceUID: spokeUID, BoundActor: "tester",
		AllowSnapshotAuthorPreservation: true, AdoptionBaseline: db.FederationAdoptionBaselineComplete,
		AdoptionBaselineEndSourceEventID: 1,
		Events:                           []db.FederationIngestEvent{{SourceEventID: 1, Event: copyWithoutReminder}},
	})
	require.NoError(t, err)
	var restated int
	require.NoError(t, d.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE issue_id=? AND type=?`,
		issue.ID, db.RepeatedImportEventType).Scan(&restated))
	require.Equal(t, 1, restated)

	reply, err := notification.LinkValue(notification.Identity{Actor: "bob"}, mustNewUID(t), "reply")
	require.NoError(t, err)
	for _, value := range []jsontext.Value{reply, jsontext.Value("null")} {
		out, err := d.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
			IssueID: issue.ID, Actor: "bob", Patch: map[string]jsontext.Value{key: value},
		})
		require.NoError(t, err)
		require.NotNil(t, out.Event)
	}

	again, err := d.ReconcileDueNotification(ctx, due)
	require.NoError(t, err)
	assert.Nil(t, again.Event, "the removed reminder is not sent again")
}
