package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"reflect"
)

// ErrCronSummaryAdmissionRequired requests an upstream check after rollback.
var ErrCronSummaryAdmissionRequired = errors.New("structured cron summary admission required")

// ErrCronSessionsAdmissionRequired requests an upstream check for session
// references after rollback.
var ErrCronSessionsAdmissionRequired = errors.New("cron run sessions admission required")

// CronRunAdmissionRequiredError identifies which retained run features require
// upstream hub confirmation before committing on a spoke.
type CronRunAdmissionRequiredError struct {
	Sessions  bool
	SummaryV2 bool
}

func (e *CronRunAdmissionRequiredError) Error() string {
	if e.Sessions {
		return ErrCronSessionsAdmissionRequired.Error()
	}
	return ErrCronSummaryAdmissionRequired.Error()
}

func (e *CronRunAdmissionRequiredError) Unwrap() []error {
	var errs []error
	if e.Sessions {
		errs = append(errs, ErrCronSessionsAdmissionRequired)
	}
	if e.SummaryV2 {
		errs = append(errs, ErrCronSummaryAdmissionRequired)
	}
	return errs
}

type cronSummaryBindingKey struct{}
type cronSummaryBinding struct{ expected *FederationBinding }

type cronSessionsBindingKey struct{}
type cronSessionsBinding struct{ expected *FederationBinding }

// WithCronSummaryBinding fences the exact endpoint whose support was checked.
// A nil binding also fences standalone admission against a concurrent join.
func WithCronSummaryBinding(ctx context.Context, expected *FederationBinding) context.Context {
	return context.WithValue(ctx, cronSummaryBindingKey{}, cronSummaryBinding{expected})
}

// WithCronSessionsBinding fences the exact endpoint whose session support was
// checked. A nil binding also fences standalone admission against a concurrent join.
func WithCronSessionsBinding(ctx context.Context, expected *FederationBinding) context.Context {
	return context.WithValue(ctx, cronSessionsBindingKey{}, cronSessionsBinding{expected})
}

func checkCronSummaryBinding(ctx context.Context, tx *sql.Tx, projectID int64) error {
	admission, checked := ctx.Value(cronSummaryBindingKey{}).(cronSummaryBinding)
	return checkCronBindingFence(ctx, tx, projectID, admission.expected, checked, ErrCronSummaryAdmissionRequired)
}

func checkCronRunFeatureAdmission(ctx context.Context, tx *sql.Tx, projectID int64, needSessions, needSummaryV2 bool) error {
	if !needSessions && !needSummaryV2 {
		return nil
	}
	sessionsAdmission, sessionsChecked := ctx.Value(cronSessionsBindingKey{}).(cronSessionsBinding)
	summaryAdmission, summaryChecked := ctx.Value(cronSummaryBindingKey{}).(cronSummaryBinding)
	if (needSessions && !sessionsChecked) || (needSummaryV2 && !summaryChecked) {
		return checkCronBindingFence(ctx, tx, projectID, nil, false, &CronRunAdmissionRequiredError{Sessions: needSessions, SummaryV2: needSummaryV2})
	}
	if needSessions {
		if err := checkCronBindingFence(ctx, tx, projectID, sessionsAdmission.expected, true, nil); err != nil {
			return err
		}
	}
	if needSummaryV2 {
		if err := checkCronBindingFence(ctx, tx, projectID, summaryAdmission.expected, true, nil); err != nil {
			return err
		}
	}
	return nil
}

func checkCronBindingFence(ctx context.Context, tx *sql.Tx, projectID int64, expected *FederationBinding, checked bool, requiredErr error) error {
	var current FederationBinding
	var relay sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT role,hub_url,hub_project_id,hub_project_uid,push_enabled,bound_actor,allow_insecure,enabled,relay_config FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&current.Role, &current.HubURL, &current.HubProjectID, &current.HubProjectUID, &current.PushEnabled, &current.Actor, &current.AllowInsecure, &current.Enabled, &relay)
	if errors.Is(err, sql.ErrNoRows) && (!checked || expected == nil) {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnsupportedEventFeatures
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
		if current.Enabled && current.Role == FederationRoleSpoke {
			return requiredErr
		}
		return nil
	}
	b := expected
	if b == nil || b.Role != current.Role || b.HubURL != current.HubURL || b.HubProjectID != current.HubProjectID || b.HubProjectUID != current.HubProjectUID || b.PushEnabled != current.PushEnabled || b.Actor != current.Actor || b.AllowInsecure != current.AllowInsecure || b.Enabled != current.Enabled || !reflect.DeepEqual(b.RelayConfig, current.RelayConfig) {
		return ErrUnsupportedEventFeatures
	}
	return nil
}
