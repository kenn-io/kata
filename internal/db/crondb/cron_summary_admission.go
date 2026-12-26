package crondb

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"reflect"

	"go.kenn.io/kata/internal/db"
)

func checkCronSummaryBinding(ctx context.Context, tx *sql.Tx, projectID int64) error {
	admission, checked := ctx.Value(db.CronSummaryBindingKey{}).(db.CronSummaryBinding)
	return checkCronBindingFence(ctx, tx, projectID, admission.Expected, checked, db.ErrCronSummaryAdmissionRequired)
}

func checkCronRunFeatureAdmission(ctx context.Context, tx *sql.Tx, projectID int64, needSessions, needSummaryV2 bool) error {
	if !needSessions && !needSummaryV2 {
		return nil
	}
	sessionsAdmission, sessionsChecked := ctx.Value(db.CronSessionsBindingKey{}).(db.CronSessionsBinding)
	summaryAdmission, summaryChecked := ctx.Value(db.CronSummaryBindingKey{}).(db.CronSummaryBinding)
	if (needSessions && !sessionsChecked) || (needSummaryV2 && !summaryChecked) {
		return checkCronBindingFence(ctx, tx, projectID, nil, false, &db.CronRunAdmissionRequiredError{Sessions: needSessions, SummaryV2: needSummaryV2})
	}
	if needSessions {
		if err := checkCronBindingFence(ctx, tx, projectID, sessionsAdmission.Expected, true, nil); err != nil {
			return err
		}
	}
	if needSummaryV2 {
		if err := checkCronBindingFence(ctx, tx, projectID, summaryAdmission.Expected, true, nil); err != nil {
			return err
		}
	}
	return nil
}

func checkCronBindingFence(ctx context.Context, tx *sql.Tx, projectID int64, expected *db.FederationBinding, checked bool, requiredErr error) error {
	var current db.FederationBinding
	var relay sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT role,hub_url,hub_project_id,hub_project_uid,push_enabled,bound_actor,allow_insecure,enabled,relay_config FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&current.Role, &current.HubURL, &current.HubProjectID, &current.HubProjectUID, &current.PushEnabled, &current.Actor, &current.AllowInsecure, &current.Enabled, &relay)
	if errors.Is(err, sql.ErrNoRows) && (!checked || expected == nil) {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return db.ErrUnsupportedEventFeatures
	}
	if err != nil {
		return err
	}
	if relay.Valid {
		if err := json.Unmarshal([]byte(relay.String), &current.RelayConfig); err != nil {
			return err
		}
	}
	if !checked {
		if current.Enabled && current.Role == db.FederationRoleSpoke {
			return requiredErr
		}
		return nil
	}
	b := expected
	if b == nil || b.Role != current.Role || b.HubURL != current.HubURL || b.HubProjectID != current.HubProjectID || b.HubProjectUID != current.HubProjectUID || b.PushEnabled != current.PushEnabled || b.Actor != current.Actor || b.AllowInsecure != current.AllowInsecure || b.Enabled != current.Enabled || !reflect.DeepEqual(b.RelayConfig, current.RelayConfig) {
		return db.ErrUnsupportedEventFeatures
	}
	return nil
}
