package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/cron"
)

// CronPermissionError names the missing grant for clients while preserving the
// stable ErrCronPermissionDenied classification.
type CronPermissionError struct{ Grant string }

func (e *CronPermissionError) Error() string { return "cron permission denied: " + e.Grant }
func (e *CronPermissionError) Unwrap() error { return ErrCronPermissionDenied }

// CronMergeAccessPolicyError names the cron grants a merge would broaden.
type CronMergeAccessPolicyError struct {
	Grants []string
}

func (e *CronMergeAccessPolicyError) Error() string {
	return ErrProjectMergeAccessPolicy.Error() + ": cron " + strings.Join(e.Grants, " and ") + " grant"
}

func (e *CronMergeAccessPolicyError) Unwrap() error { return ErrProjectMergeAccessPolicy }

// requiresCronJobDefineGrant reuses IsDisableOnlyCronJobUpdate so pure
// enabled-to-disabled pauses of execute jobs stay exempt without duplicating
// JSON normalization logic.
func requiresCronJobDefineGrant(oldName, nextName string, oldDef, nextDef *cron.JobDefinition, lifecycle bool) bool {
	if (oldDef == nil || oldDef.Action.Kind != "execute") && (nextDef == nil || nextDef.Action.Kind != "execute") {
		return false
	}
	if !lifecycle && oldDef != nil && nextDef != nil && oldDef.Enabled && IsDisableOnlyCronJobUpdate(oldName, nextName, *oldDef, *nextDef) {
		return false
	}
	return true
}

// RequireCronGrant evaluates ordinary authority within the caller's transaction.
// The caller holds the shared access epoch lock until commit.
func RequireCronGrant(ctx context.Context, tx Transaction, projectUID, actor, grant string) error {
	access, err := ReadCronActorAccess(ctx, tx, projectUID, actor)
	if err != nil {
		return err
	}
	allowed := grant == "define" && access.Define || grant == "observe" && access.Observe
	if !allowed {
		return &CronPermissionError{Grant: grant}
	}
	return nil
}

func (a CronSQL) checkCronGrant(ctx context.Context, tx *sql.Tx, projectUID string, check CronAccessCheck, grant string) error {
	if !check.Enforce {
		return nil
	}
	if a.LockAccess == nil {
		return errors.New("cron access lock unavailable")
	}
	if err := a.LockAccess(ctx, tx); err != nil {
		return err
	}
	return RequireCronGrant(ctx, tx, projectUID, check.Actor, grant)
}

func (a CronSQL) checkDefinitionGrant(ctx context.Context, tx *sql.Tx, projectUID string, req cronPutRequest, current cronRow, fresh bool) error {
	if !req.access.Enforce {
		return nil
	}
	required := true
	if req.job {
		next := req.definition.(cron.JobDefinition)
		var old *cron.JobDefinition
		if !fresh {
			previous, err := cron.DecodeJob(current.document)
			if err != nil {
				return err
			}
			old = &previous
		}
		lifecycle := req.deleted || current.DeletedAt != nil
		required = requiresCronJobDefineGrant(current.Name, req.name, old, &next, lifecycle)
	}
	if !required {
		return nil
	}
	return a.checkCronGrant(ctx, tx, projectUID, req.access, "define")
}

// CheckCronMergeAccessTx rejects a merge that broadens either local cron grant.
func CheckCronMergeAccessTx(ctx context.Context, tx cronAccessTx, sourceUID, targetUID string) error {
	source, err := ReadCronAccessPolicy(ctx, tx, sourceUID)
	if err != nil {
		return err
	}
	target, err := ReadCronAccessPolicy(ctx, tx, targetUID)
	if err != nil {
		return err
	}
	noWider := func(source, target CronGrant) bool {
		if source.Mode == "any" {
			return true
		}
		if target.Mode != "teams" {
			return false
		}
		for _, team := range target.TeamUIDs {
			if !slices.Contains(source.TeamUIDs, team) {
				return false
			}
		}
		return true
	}
	var widened []string
	if !noWider(source.Define, target.Define) {
		widened = append(widened, "define")
	}
	if !noWider(source.Observe, target.Observe) {
		widened = append(widened, "observe")
	}
	if len(widened) > 0 {
		return &CronMergeAccessPolicyError{Grants: widened}
	}
	return nil
}

// CheckCronMergeCallerTx requires the caller to hold the target project's
// grants for the cron content a merge moves into it.
func CheckCronMergeCallerTx(ctx context.Context, tx cronAccessTx, check CronAccessCheck, source, target Project) error {
	if !check.Enforce {
		return nil
	}
	executable, err := cronProjectHoldsExecutable(ctx, tx, source.ID)
	if err != nil {
		return err
	}
	if executable {
		if err := RequireCronGrant(ctx, tx, target.UID, check.Actor, "define"); err != nil {
			return err
		}
	}
	var reports int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM cron_runs WHERE project_id=$1 LIMIT 1) AS reported`, source.ID).Scan(&reports); err != nil {
		return err
	}
	if reports > 0 {
		return RequireCronGrant(ctx, tx, target.UID, check.Actor, "observe")
	}
	return nil
}

func cronProjectHoldsExecutable(ctx context.Context, tx cronAccessTx, projectID int64) (bool, error) {
	var workflows int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM cron_workflows WHERE project_id=$1 AND deleted_at IS NULL LIMIT 1) AS live`, projectID).Scan(&workflows); err != nil {
		return false, err
	}
	if workflows > 0 {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT definition_json FROM cron_jobs WHERE project_id=$1 AND deleted_at IS NULL`, projectID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var document string
		if err := rows.Scan(&document); err != nil {
			return false, err
		}
		job, err := cron.DecodeJob([]byte(document))
		if err != nil {
			return false, err
		}
		if job.Action.Kind == "execute" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// RequireFederationCronGrant checks fresh downstream events using the
// authenticated hop actor while preserving source authorship. Legacy and relay
// ingest both hold the access epoch lock through commit.
func RequireFederationCronGrant(ctx context.Context, tx Transaction, projectID int64, projectUID, actor string, event RemoteEvent) error {
	grant := ""
	switch {
	case event.Type == "cron.run.observed" || event.Type == "cron.run.snapshot":
		grant = "observe"
	case strings.HasPrefix(event.Type, "cron.workflow.") && IsCronDefinitionEvent(event.Type):
		grant = "define"
	case strings.HasPrefix(event.Type, "cron.job.") && IsCronDefinitionEvent(event.Type):
		var incoming CronDefinitionEvent
		if err := json.Unmarshal(event.Payload, &incoming, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
		}
		next, err := cron.DecodeJob(incoming.Definition)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
		}
		var old *cron.JobDefinition
		current, err := scanCron(tx.QueryRowContext(ctx, "SELECT "+cronDefinitionColumns+" FROM cron_jobs WHERE uid=$1 AND project_id=$2", incoming.UID, projectID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil {
			previous, err := cron.DecodeJob(current.document)
			if err != nil {
				return err
			}
			old = &previous
		}
		lifecycle := event.Type != "cron.job.updated" || incoming.DeletedAt != nil || current.DeletedAt != nil
		if requiresCronJobDefineGrant(current.Name, incoming.Name, old, &next, lifecycle) {
			grant = "define"
		}
	default:
		return nil
	}
	if grant == "" {
		return nil
	}
	if err := RequireCronGrant(ctx, tx, projectUID, actor, grant); err != nil {
		if errors.Is(err, ErrCronPermissionDenied) {
			return fmt.Errorf("%w: %w", ErrFederationIngestValidation, err)
		}
		return err
	}
	return nil
}

// FederationEventNeedsCronGrant reports whether a pushed event of this kind
// changes recurring jobs or their runs.
func FederationEventNeedsCronGrant(kind string) bool {
	return kind == "cron.run.observed" || kind == "cron.run.snapshot" || IsCronDefinitionEvent(kind)
}

var _ cronAccessRowQuerier = (*sql.Tx)(nil)
