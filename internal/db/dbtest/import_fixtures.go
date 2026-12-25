package dbtest

import (
	"context"
	"encoding/json/jsontext"

	"go.kenn.io/kata/internal/db"
)

// FoldProjectIssues folds one project's event log into its replay projection.
func FoldProjectIssues(ctx context.Context, store db.Storage, projectID int64) (db.FoldProjection, error) {
	events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: projectID, Limit: 1000})
	if err != nil {
		return db.FoldProjection{}, err
	}
	foldEvents := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		foldEvents = append(foldEvents, db.FoldEvent{
			UID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
			ProjectUID: event.ProjectUID, IssueUID: PointerString(event.IssueUID),
			RelatedIssueUID: PointerString(event.RelatedIssueUID), Type: event.Type,
			Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter,
			CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat),
			Payload:   jsontext.Value(event.Payload),
		})
	}
	return db.FoldEvents(foldEvents), nil
}

// ImportLabelNames returns the names of the labels, in order.
func ImportLabelNames(labels []db.IssueLabel) []string {
	output := make([]string, len(labels))
	for index := range labels {
		output[index] = labels[index].Label
	}
	return output
}

// PointerString returns the string that value points to, or "".
func PointerString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// These identify the records in the replay fixtures.
const (
	ReplayProjectUID  = "01HZZZZZZZZZZZZZZZZZZZZZ11"
	ReplayIssueUID    = "01HZZZZZZZZZZZZZZZZZZZZZ12"
	ReplayEventUID    = "01HZZZZZZZZZZZZZZZZZZZZZ13"
	ReplayInstanceUID = "01HZZZZZZZZZZZZZZZZZZZZZ14"
)
