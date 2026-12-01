package db

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/cron"
)

// RemoveCronAccessTeamTx removes a deleted team's UID from all local policies.
// The caller holds the exclusive access epoch lock and bumps that epoch once.
func RemoveCronAccessTeamTx(ctx context.Context, tx interface {
	Transaction
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, teamUID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM meta WHERE substr(key,1,$1)=$2`, len(CronAccessPolicyPrefix), CronAccessPolicyPrefix)
	if err != nil {
		return err
	}
	var policies []ProjectCronAccessPolicy
	err = func() error {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var key, raw string
			if err := rows.Scan(&key, &raw); err != nil {
				return err
			}
			policy, err := DecodeCronAccessPolicy(strings.TrimPrefix(key, CronAccessPolicyPrefix), []byte(raw))
			if err != nil {
				return err
			}
			changed := false
			for _, grant := range []*CronGrant{&policy.Define, &policy.Observe} {
				if slices.Contains(grant.TeamUIDs, teamUID) {
					grant.TeamUIDs = slices.DeleteFunc(grant.TeamUIDs, func(value string) bool { return value == teamUID })
					changed = true
				}
			}
			if changed {
				if policy.Revision == math.MaxInt64 {
					return errors.New("cron policy revision exhausted")
				}
				policy.Revision++
				policies = append(policies, policy)
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return err
	}
	for _, policy := range policies {
		raw, err := encodeCronAccessPolicy(policy)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=$1 WHERE key=$2`, raw, CronAccessPolicyPrefix+policy.ProjectUID); err != nil {
			return err
		}
	}
	return nil
}

// CheckCronMergeAccessTx rejects a merge that broadens either local cron grant.
// Team-set containment is conservative: membership overlap does not establish
// future authority equivalence between two independent teams.
func CheckCronMergeAccessTx(ctx context.Context, tx Transaction, sourceUID, targetUID string) error {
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

// CronMergeAccessPolicyError names the cron grants a merge would broaden. It
// matches ErrProjectMergeAccessPolicy so callers that only need the refusal,
// and both backends, keep one decision.
type CronMergeAccessPolicyError struct {
	Grants []string
}

func (e *CronMergeAccessPolicyError) Error() string {
	return ErrProjectMergeAccessPolicy.Error() + ": cron " + strings.Join(e.Grants, " and ") + " grant"
}

func (e *CronMergeAccessPolicyError) Unwrap() error { return ErrProjectMergeAccessPolicy }

// CheckCronMergeCallerTx requires the caller to hold the target project's
// grants for the cron content a merge moves into it, the same grants the write
// paths demand: define for live execute jobs and workflows, observe for run
// reports. Archived definitions and notify jobs move without a grant, as they
// do not need one to be written. A check that does not enforce (the daemon
// owner, internal callers) is never constrained. The merge transaction holds
// the project access lock, so the target's grants cannot change underneath.
func CheckCronMergeCallerTx(ctx context.Context, tx interface {
	Transaction
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, check CronAccessCheck, source, target Project) error {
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

func cronProjectHoldsExecutable(ctx context.Context, tx interface {
	Transaction
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64) (bool, error) {
	// Any live workflow is executable: writing one always needs define.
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

// DeleteCronAccessPolicyTx retires authority only on hard deletion or merge.
// Projection resets and ordinary archival retain it.
func DeleteCronAccessPolicyTx(ctx context.Context, tx interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, projectUID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=$1`, CronAccessPolicyPrefix+projectUID)
	return err
}

// RetargetCronAccessPolicyTx preserves this daemon's policy during an adopted
// project's UID rewrite. This does not import policy from the other daemon.
func RetargetCronAccessPolicyTx(ctx context.Context, tx Transaction, oldUID, newUID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE meta SET key=$1 WHERE key=$2`, CronAccessPolicyPrefix+newUID, CronAccessPolicyPrefix+oldUID)
	return err
}
