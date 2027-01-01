package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// PrepareCronControlAdoption prevents retained root policy from becoming a
// spoke-origin baseline. A project pause and live runtime requests still
// refuse adoption. A discard cutoff that no live job uses is removed, because
// a spoke cannot carry root policy; one that a live job uses refuses adoption
// so the hub never admits occurrences discarded here.
// Null controls are absent under metadata semantics.
func PrepareCronControlAdoption(ctx context.Context, tx *sql.Tx, project db.Project) (db.Project, error) {
	var values map[string]jsontext.Value
	if len(project.Metadata) == 0 || json.Unmarshal([]byte(project.Metadata), &values) != nil {
		return project, nil // Existing adoption validation reports corrupt metadata.
	}
	var passovers []string
	for key, value := range values {
		if !db.CronControlKey(key) || value.Kind() == jsontext.KindNull {
			continue
		}
		switch {
		case key == db.CronProjectPauseMetadataKey:
			return project, fmt.Errorf("%w: resume the project cron pause before federation adoption", db.ErrFederatedSpokeUnsupported)
		case strings.HasPrefix(key, db.CronRequestMetadataPrefix):
			return project, fmt.Errorf("%w: wait until retained requests expire and the root collects them before federation adoption", db.ErrFederatedSpokeUnsupported)
		default:
			passovers = append(passovers, key)
		}
	}
	if len(passovers) == 0 {
		return project, nil
	}
	if err := checkCronPassoversApplied(ctx, tx, project); err != nil {
		return project, err
	}
	for _, key := range passovers {
		delete(values, key)
	}
	raw, err := json.Marshal(values, json.Deterministic(true))
	if err != nil {
		return project, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, string(raw), project.ID); err != nil {
		return project, err
	}
	project.Metadata = db.JSONBlob(raw)
	return project, nil
}

// checkCronPassoversApplied refuses adoption while a live job still has an
// applicable discard cutoff. Adoption already refuses native delivery state,
// so these are adapter jobs, which apply a cutoff only at admission.
func checkCronPassoversApplied(ctx context.Context, tx *sql.Tx, project db.Project) error {
	rows, err := tx.QueryContext(ctx, `SELECT uid FROM cron_jobs WHERE project_id=$1 AND deleted_at IS NULL ORDER BY uid`, project.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return err
		}
		if db.CronPassoverFromMetadata(project.Metadata, uid) != nil {
			return fmt.Errorf("%w: job %s still has a discard cutoff; delete the job, or enable federation on this project as the hub, before federation adoption", db.ErrFederatedSpokeUnsupported, uid)
		}
	}
	return rows.Err()
}

// CheckCronProjectMetadataWrite reserves typed cron control state. Other
// cron-prefixed project metadata remains ordinary user metadata.
func CheckCronProjectMetadataWrite(values map[string]jsontext.Value) error {
	for key := range values {
		if db.CronControlKey(key) {
			return fmt.Errorf("%w: %s requires the typed cron control API", metadata.ErrInvalidValue, key)
		}
	}
	return nil
}
