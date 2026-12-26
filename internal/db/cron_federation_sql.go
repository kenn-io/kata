package db

import (
	"context"
	"database/sql"
)

// RequireAdoptionEventFeatures checks the emitted baseline when it contains
// session or literal argv workflow evidence. Baselines without those gated
// features retain existing adoption compatibility.
func RequireAdoptionEventFeatures(advertised string, events []CronEvent) error {
	required := ""
	for _, event := range events {
		features, err := PayloadRequiredFeatures(event.Type, event.Payload)
		if err != nil {
			return err
		}
		required = MergeEventFeatures(required, features)
	}
	needsSessions := RequireEventFeatures(required, CronRunSessionsEventFeature) == nil
	needsArgv := RequireEventFeatures(required, CronWorkflowArgvEventFeature) == nil
	if !needsSessions && !needsArgv {
		return nil
	}
	return RequireEventFeatures(advertised, required)
}

// ProjectPendingCronEventFeatures returns gated cron event features (sessions
// or literal argv workflows) required by local-origin unresolved cron events
// that a direct push-enabled rejoin will re-offer from cursor zero.
func ProjectPendingCronEventFeatures(ctx context.Context, tx *sql.Tx, projectID int64, originInstanceUID string) (string, error) {
	//nolint:gosec // Only fixed federation SQL is concatenated; project and origin UID are bound.
	rows, err := tx.QueryContext(ctx, `SELECT e.type, e.payload FROM events e
WHERE e.project_id=$1
  AND e.origin_instance_uid=$2
  AND e.type LIKE 'cron.%'
  AND (e.type IN ('cron.run.observed','cron.run.snapshot') OR e.type LIKE 'cron.workflow.%')
  AND `+FederationUnacknowledgedEventSQL("e"), projectID, originInstanceUID)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	required := ""
	for rows.Next() {
		var kind, payload string
		if err := rows.Scan(&kind, &payload); err != nil {
			return "", err
		}
		if WorkflowDefinitionEvent(kind) {
			argv, err := payloadHasArgvWorkflow(kind, payload)
			if err != nil {
				return "", err
			}
			if argv {
				required = MergeEventFeatures(required, CronWorkflowArgvEventFeature)
			}
			continue
		}
		feature, err := RunSessionFeature(kind, payload)
		if err != nil {
			return "", err
		}
		if feature != "" {
			required = MergeEventFeatures(required, feature)
		}
	}
	return required, rows.Err()
}
