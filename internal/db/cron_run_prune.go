package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// CronPrunedEventMetadataPrefix retains pruned observation event hashes in
// daemon-local meta (<prefix><project_uid>.<event_uid> -> content_hash) so
// direct writable replicas retrying unacknowledged pushes after pruning are
// acknowledged as duplicates instead of recreating deleted runs.
const CronPrunedEventMetadataPrefix = "cron_pruned_event."

// PruneCronRuns selects one batch of old terminal run evidence at its authority.
// Before is an absolute instant. The daemon additionally enforces a 24h age.
type PruneCronRuns struct {
	ProjectID           int64
	Actor               string
	Before              time.Time
	Keep, Limit         int
	JobUID, WorkflowUID string
	DryRun              bool
}

// CronRunPruneGroup describes one job or workflow group in the selected batch.
type CronRunPruneGroup struct {
	JobUID          *string        `json:"job_uid,omitempty"`
	WorkflowUID     *string        `json:"workflow_uid,omitempty"`
	Name            string         `json:"name,omitempty"`
	Pruned          int            `json:"pruned"`
	Retained        int            `json:"retained"`
	Counts          map[string]int `json:"counts"`
	OldestCreatedAt time.Time      `json:"oldest_created_at"`
	NewestCreatedAt time.Time      `json:"newest_created_at"`
}

// CronRunPruneResult reports the selected batch for preview or deletion.
type CronRunPruneResult struct {
	AuditEvent          *Event              `json:"-"`
	ResetAfterEventID   int64               `json:"-"`
	DryRun              bool                `json:"dry_run"`
	Pruned              int                 `json:"pruned"`
	Retained            int                 `json:"retained"`
	EventsDeleted       int                 `json:"events_deleted"`
	More                bool                `json:"more"`
	ReplicasWillRebuild bool                `json:"replicas_will_rebuild,omitempty"`
	Groups              []CronRunPruneGroup `json:"groups"`
}

type pruneRun struct {
	uid, kind, group, status string
	created                  time.Time
}

// PruneRuns atomically removes a bounded number of eligible terminal runs and
// records a project stream reset. Ranking inspects the full project within a
// 30-second deadline, while run deletion chunks bound bind-parameter counts.
func (a CronSQL) PruneRuns(ctx context.Context, in PruneCronRuns) (CronRunPruneResult, error) {
	if in.Keep == 0 {
		in.Keep = 10
	}
	if in.Limit == 0 {
		in.Limit = 5000
	}
	in.Before = in.Before.UTC()
	in.JobUID = strings.ToUpper(in.JobUID)
	in.WorkflowUID = strings.ToUpper(in.WorkflowUID)
	if in.Before.IsZero() || in.Before.Year() < 1 || in.Before.Year() > 9999 ||
		in.Keep < 1 || in.Keep > 1000 || in.Limit < 1 || in.Limit > 20000 ||
		(in.JobUID != "" && !cronUID(in.JobUID)) || (in.WorkflowUID != "" && !cronUID(in.WorkflowUID)) ||
		(in.JobUID != "" && in.WorkflowUID != "") || strings.TrimSpace(in.Actor) == "" {
		return CronRunPruneResult{}, fmt.Errorf("%w: invalid prune window, keep, limit, group or actor", cron.ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var result CronRunPruneResult
	err := a.transactProject(ctx, in.ProjectID, func(tx *sql.Tx) error {
		// Reset retry-local results: serializable transactions can run again.
		result = CronRunPruneResult{DryRun: in.DryRun, Groups: []CronRunPruneGroup{}}
		if !HasTransactionFence(ctx) {
			if err := LockCronProject(ctx, tx, in.ProjectID); err != nil {
				return err
			}
		}
		project := Project{ID: in.ProjectID}
		if err := tx.QueryRowContext(ctx, `SELECT uid,name FROM projects WHERE id=$1 AND deleted_at IS NULL AND name<>$2`, in.ProjectID, SystemProjectName).Scan(&project.UID, &project.Name); err != nil {
			if err == sql.ErrNoRows {
				return ErrNotFound
			}
			return err
		}
		if err := CheckProjectAccessTransaction(ctx, tx, project.UID); err != nil {
			return err
		}
		if err := requireCronRootTx(ctx, tx, in.ProjectID); err != nil {
			return err
		}
		if a.PruneGate != nil {
			if err := a.PruneGate(ctx, tx, project); err != nil {
				return err
			}
		}
		actor, err := a.effectiveMutationActor(ctx, tx, in.ProjectID, in.Actor)
		if err != nil {
			return err
		}
		groupTotals, totalInScope, err := countScopedCronRuns(ctx, tx, in)
		if err != nil {
			return err
		}
		selected, more, err := a.selectPruneRuns(ctx, tx, in)
		if err != nil {
			return err
		}
		result.More = more
		result.Pruned = len(selected)
		result.Retained = totalInScope - len(selected)
		if len(selected) == 0 {
			return nil
		}
		groups := map[string]int{}
		ids := make([]string, 0, len(selected))
		for _, r := range selected {
			ids = append(ids, r.uid)
			key := r.kind + ":" + r.group
			index, ok := groups[key]
			if !ok {
				g := CronRunPruneGroup{
					Counts:          map[string]int{"succeeded": 0, "failed": 0, "cancelled": 0, "unknown": 0, "skipped": 0},
					OldestCreatedAt: r.created,
					NewestCreatedAt: r.created,
				}
				if r.kind == "job" {
					v := r.group
					g.JobUID = &v
				} else {
					v := r.group
					g.WorkflowUID = &v
				}
				table := "cron_jobs"
				if r.kind == "workflow" {
					table = "cron_workflows"
				}
				err := tx.QueryRowContext(ctx, `SELECT name FROM `+table+` WHERE project_id=$1 AND uid=$2`, in.ProjectID, r.group).Scan(&g.Name)
				if err != nil && err != sql.ErrNoRows {
					return err
				}
				index = len(result.Groups)
				groups[key] = index
				result.Groups = append(result.Groups, g)
			}
			g := &result.Groups[index]
			g.Pruned++
			g.Counts[r.status]++
			if r.created.Before(g.OldestCreatedAt) {
				g.OldestCreatedAt = r.created
			}
			if r.created.After(g.NewestCreatedAt) {
				g.NewestCreatedAt = r.created
			}
		}
		for key, index := range groups {
			g := &result.Groups[index]
			g.Retained = groupTotals[key] - g.Pruned
		}
		result.EventsDeleted, err = pruneRunEvents(ctx, tx, project, ids, in.DryRun, a.Postgres)
		if err != nil {
			return err
		}
		if in.DryRun {
			return nil
		}
		values := make([]any, 0, len(selected))
		for _, run := range selected {
			values = append(values, run.uid)
		}
		if err := deleteProjectRows(ctx, tx, "cron_runs", "uid", in.ProjectID, values); err != nil {
			return err
		}
		if a.InsertEvent != nil {
			payload, err := json.Marshal(struct {
				Before        time.Time           `json:"before"`
				Keep          int                 `json:"keep"`
				Limit         int                 `json:"limit"`
				JobUID        string              `json:"job_uid,omitempty"`
				WorkflowUID   string              `json:"workflow_uid,omitempty"`
				Pruned        int                 `json:"pruned"`
				Retained      int                 `json:"retained"`
				EventsDeleted int                 `json:"events_deleted"`
				More          bool                `json:"more"`
				Groups        []CronRunPruneGroup `json:"groups"`
			}{
				Before:        in.Before,
				Keep:          in.Keep,
				Limit:         in.Limit,
				JobUID:        in.JobUID,
				WorkflowUID:   in.WorkflowUID,
				Pruned:        result.Pruned,
				Retained:      result.Retained,
				EventsDeleted: result.EventsDeleted,
				More:          result.More,
				Groups:        result.Groups,
			})
			if err != nil {
				return err
			}
			auditEvent, err := a.InsertEvent(ctx, tx, CronEvent{
				ProjectID:   project.ID,
				ProjectUID:  project.UID,
				ProjectName: project.Name,
				Type:        "project.cron_runs_pruned",
				Actor:       actor,
				Payload:     string(payload),
			})
			if err != nil {
				return err
			}
			result.AuditEvent = &auditEvent
		}
		result.ResetAfterEventID, err = a.ReserveResetCursor(ctx, tx)
		if err != nil {
			return err
		}
		result.ReplicasWillRebuild = result.ResetAfterEventID > 0
		return RecordProjectStreamResets(ctx, tx, []string{project.UID}, result.ResetAfterEventID)
	})
	if err != nil {
		return CronRunPruneResult{}, err
	}
	return result, nil
}

func countScopedCronRuns(ctx context.Context, tx *sql.Tx, in PruneCronRuns) (map[string]int, int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN job_uid IS NOT NULL THEN 'job' ELSE 'workflow' END,
 COALESCE(job_uid,workflow_uid), COUNT(*)
 FROM cron_runs
 WHERE project_id=$1 AND ($2='' OR job_uid=$2) AND ($3='' OR workflow_uid=$3)
 GROUP BY CASE WHEN job_uid IS NOT NULL THEN 'job' ELSE 'workflow' END, COALESCE(job_uid,workflow_uid)`, in.ProjectID, in.JobUID, in.WorkflowUID)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	totals := map[string]int{}
	total := 0
	for rows.Next() {
		var kind, group string
		var count int
		if err := rows.Scan(&kind, &group, &count); err != nil {
			return nil, 0, err
		}
		totals[kind+":"+group] = count
		total += count
	}
	return totals, total, rows.Err()
}

func (a CronSQL) selectPruneRuns(ctx context.Context, tx *sql.Tx, in PruneCronRuns) ([]pruneRun, bool, error) {
	// Protect each job's newest Keep runs and each workflow's newest Keep runs
	// before narrowing by job_uid or workflow_uid. A run that carries both
	// participates in both partitions so switching a job away from a workflow
	// never drops that workflow's newest evidence.
	query := `WITH protected AS (
 SELECT uid FROM (
  SELECT uid,ROW_NUMBER() OVER(PARTITION BY job_uid ORDER BY created_at DESC,uid DESC) AS rn
  FROM cron_runs WHERE project_id=$1 AND job_uid IS NOT NULL
 ) AS jobs WHERE rn<=$2
 UNION
 SELECT uid FROM (
  SELECT uid,ROW_NUMBER() OVER(PARTITION BY workflow_uid ORDER BY created_at DESC,uid DESC) AS rn
  FROM cron_runs WHERE project_id=$1 AND workflow_uid IS NOT NULL
 ) AS workflows WHERE rn<=$2
)
SELECT uid,CASE WHEN job_uid IS NOT NULL THEN 'job' ELSE 'workflow' END AS kind,
 COALESCE(job_uid,workflow_uid) AS group_uid,status,created_at,updated_at
FROM cron_runs
WHERE project_id=$1 AND uid NOT IN (SELECT uid FROM protected)
 AND status IN ('succeeded','failed','cancelled','unknown','skipped') AND created_at<$3
 AND ($4='' OR job_uid=$4) AND ($5='' OR workflow_uid=$5)
ORDER BY created_at ASC,uid ASC`
	rows, err := tx.QueryContext(ctx, query, in.ProjectID, in.Keep, in.Before.Format(CronRunCreatedAtFormat), in.JobUID, in.WorkflowUID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	selected := []pruneRun{}
	for rows.Next() {
		var r pruneRun
		var created, updated string
		if err := rows.Scan(&r.uid, &r.kind, &r.group, &r.status, &created, &updated); err != nil {
			return nil, false, err
		}
		r.created, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return nil, false, err
		}
		at, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return nil, false, err
		}
		// updated_at is stored as variable-precision RFC3339Nano text ('Z' > '.'),
		// so exact instant comparison must happen after parsing in Go.
		if !r.created.Before(in.Before) || !at.Before(in.Before) {
			continue
		}
		if len(selected) == in.Limit {
			return selected, true, nil
		}
		selected = append(selected, r)
	}
	return selected, false, rows.Err()
}

func pruneRunEvents(ctx context.Context, tx *sql.Tx, project Project, selected []string, dry, postgres bool) (int, error) {
	encoded, err := json.Marshal(selected)
	if err != nil {
		return 0, err
	}
	predicate := CronRunHistoryPredicateSQL(postgres)
	query := ` FROM events WHERE project_id=$1 AND ` + predicate
	if dry {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*)`+query, project.ID, string(encoded)).Scan(&count); err != nil {
			return 0, err
		}
		return count, nil
	}
	// Retain pruned observation event hashes in the same transaction so direct
	// writable replicas retrying an unacknowledged push after pruning are
	// acknowledged as duplicates rather than recreating the deleted run.
	//nolint:gosec // G202: predicate is fixed backend SQL; all values remain bound parameters.
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT $3 || uid,content_hash`+query+` ON CONFLICT(key) DO UPDATE SET value=excluded.value`, project.ID, string(encoded), CronPrunedEventMetadataPrefix+project.UID+"."); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `DELETE`+query, project.ID, string(encoded))
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	return int(count), err
}

func deleteProjectRows(ctx context.Context, tx *sql.Tx, table, column string, projectID int64, values []any) error {
	for start := 0; start < len(values); start += 500 {
		args := []any{projectID}
		slots := make([]string, 0, min(500, len(values)-start))
		for _, value := range values[start:min(start+500, len(values))] {
			args = append(args, value)
			slots = append(slots, fmt.Sprintf("$%d", len(args)))
		}
		statement := `DELETE FROM ` + table + ` WHERE project_id=$1 AND ` + column + ` IN (` + strings.Join(slots, ",") + `)` // #nosec G202 -- table/column are internal literals; values stay bound parameters.
		if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
			return err
		}
	}
	return nil
}
