package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

type cronLifecycleQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type cronEventQuery interface {
	cronLifecycleQuery
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// DeleteCronProject removes the project's cron projections during purge.
func DeleteCronProject(ctx context.Context, q cronLifecycleQuery, projectID int64) error {
	for _, table := range []string{"cron_runs", "cron_jobs", "cron_workflows"} {
		if _, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE project_id=$1", projectID); err != nil {
			return err
		}
	}
	return nil
}

// MergeProjects moves cron projections in the project merge transaction. Each
// moved job keeps its effective discard cutoff as a target job cutoff, so a
// merge never delivers occurrences an operator discarded on the source.
// The same target metadata write takes over the source's ordinary metadata, so
// both arrive as one revision and one event. It returns that event, if any.
func (a CronSQL) MergeProjects(ctx context.Context, tx *sql.Tx, source, target db.Project, actor string) (*db.Event, error) {
	for _, project := range []*db.Project{&source, &target} {
		if err := LockCronProject(ctx, tx, project.ID); err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT metadata,revision FROM projects WHERE id=$1`, project.ID).Scan(&project.Metadata, &project.Revision); err != nil {
			return nil, err
		}
	}
	if err := checkCronMergePause(ctx, tx, source, target); err != nil {
		return nil, err
	}
	patch, err := mergedCronPassovers(ctx, tx, source, target)
	if err != nil {
		return nil, err
	}
	copied, _, err := db.MergeProjectMetadata(source.Metadata, target.Metadata)
	if err != nil {
		return nil, fmt.Errorf("merge project metadata: %w", err)
	}
	maps.Copy(patch, copied)
	if err := rebindCronEventProjectUIDs(ctx, tx, source, target); err != nil {
		return nil, err
	}
	for _, table := range []string{"cron_jobs", "cron_workflows", "cron_runs"} {
		//nolint:gosec // Table identifier comes from the fixed three-table list; values are bound.
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET project_id=$1 WHERE project_id=$2", target.ID, source.ID); err != nil {
			return nil, err
		}
	}
	if len(patch) == 0 {
		return nil, nil
	}
	out, err := a.writeCronProjectMetadataTx(ctx, tx, target, actor, patch)
	if err != nil || !out.Changed {
		return nil, err
	}
	return &out.Event, nil
}

// checkCronMergePause refuses a merge that would start jobs the source's cron
// pause holds back. The pause is project policy and does not move, so enabled
// jobs would follow an unpaused target. Disabled and deleted jobs stay quiet.
func checkCronMergePause(ctx context.Context, tx *sql.Tx, source, target db.Project) error {
	if db.CronProjectPauseFromMetadata(source.Metadata) == nil || db.CronProjectPauseFromMetadata(target.Metadata) != nil {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT definition_json FROM cron_jobs WHERE project_id=$1 AND deleted_at IS NULL`, source.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var document string
		if err := rows.Scan(&document); err != nil {
			return err
		}
		// A definition this version cannot read might be enabled, so it refuses too.
		if job, err := cron.DecodeJob([]byte(document)); err != nil || job.Enabled {
			return &db.CronPauseMergeError{SourceProject: source.Name, TargetProject: target.Name}
		}
	}
	return rows.Err()
}

// mergedCronPassovers returns target job cutoffs for every source job whose
// effective source cutoff is later than the one the target already applies.
func mergedCronPassovers(ctx context.Context, tx *sql.Tx, source, target db.Project) (map[string]jsontext.Value, error) {
	sourceValues, err := cronMetadataValues(source.Metadata)
	if err != nil {
		sourceValues = nil
	}
	targetValues, err := cronMetadataValues(target.Metadata)
	if err != nil {
		return nil, fmt.Errorf("%w: target project metadata is invalid", cron.ErrInvalid)
	}
	rows, err := tx.QueryContext(ctx, `SELECT uid FROM cron_jobs WHERE project_id=$1 ORDER BY uid`, source.ID)
	if err != nil {
		return nil, err
	}
	var jobs []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		jobs = append(jobs, uid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	patch := map[string]jsontext.Value{}
	for _, uid := range jobs {
		state := db.CronPassoverFromMetadata(source.Metadata, uid)
		if state == nil {
			continue
		}
		if state.Invalid {
			return nil, &db.CronPassoverMergeError{SourceProject: source.Name, JobUID: uid, ProjectWide: !cronPassoverMalformed(sourceValues, db.CronPassoverMetadataPrefix+uid)}
		}
		if current := db.CronPassoverFromMetadata(target.Metadata, uid); current != nil && !current.Invalid && !current.Through.Before(state.Through) {
			continue
		}
		raw := sourceValues[db.CronPassoverMetadataKey]
		if state.Scope == "job" {
			raw = sourceValues[db.CronPassoverMetadataPrefix+uid]
		}
		key := db.CronPassoverMetadataPrefix + uid
		folded, err := db.FoldCronPassover(targetValues[key], raw)
		if err != nil {
			return nil, err
		}
		patch[key] = folded
	}
	return patch, nil
}

func rebindCronEventProjectUIDs(ctx context.Context, q cronEventQuery, source, target db.Project) error {
	rows, err := q.QueryContext(ctx, "SELECT id, payload FROM events WHERE project_id=$1 AND type LIKE 'cron.%' ORDER BY id", source.ID)
	if err != nil {
		return fmt.Errorf("list cron events for project merge: %w", err)
	}
	type eventPayload struct {
		id  int64
		raw string
	}
	var events []eventPayload
	for rows.Next() {
		var event eventPayload
		if err := rows.Scan(&event.id, &event.raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan cron event for project merge: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate cron events for project merge: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close cron event rows for project merge: %w", err)
	}

	for _, event := range events {
		var payload map[string]jsontext.Value
		if err := json.Unmarshal([]byte(event.raw), &payload); err != nil {
			return fmt.Errorf("decode cron event %d for project merge: %w", event.id, err)
		}
		if payload == nil {
			return fmt.Errorf("decode cron event %d for project merge: expected JSON object", event.id)
		}
		uid, err := json.Marshal(target.UID)
		if err != nil {
			return fmt.Errorf("encode target project UID for cron event %d: %w", event.id, err)
		}
		payload["project_uid"] = jsontext.Value(uid)
		updated, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode cron event %d for project merge: %w", event.id, err)
		}
		if _, err := q.ExecContext(ctx, "UPDATE events SET payload=$1 WHERE id=$2", string(updated), event.id); err != nil {
			return fmt.Errorf("rebind cron event %d to target project: %w", event.id, err)
		}
	}
	return nil
}

// LockCronProject serializes ordinary project mutations before their
// binding and credential fences, using the same ordering on both backends.
func LockCronProject(ctx context.Context, tx db.Transaction, projectID int64) error {
	result, err := tx.ExecContext(ctx, `UPDATE projects SET name=name WHERE id=$1`, projectID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return db.ErrNotFound
	}
	return nil
}
