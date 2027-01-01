package crondb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
)

// SetProjectPause serializes policy with native dispatch and retains the first
// pause object on repeats, including malformed legacy state until resume.
func (a CronSQL) SetProjectPause(ctx context.Context, in db.SetCronProjectPauseIn) (db.PatchProjectMetadataOut, error) {
	var out db.PatchProjectMetadataOut
	if strings.TrimSpace(in.Actor) == "" || len(in.Actor) > 256 || len(in.Reason) > 256 {
		return out, fmt.Errorf("%w: actor required and reason limited to 256 bytes", cron.ErrInvalid)
	}
	err := a.transactProject(ctx, in.ProjectID, func(tx *sql.Tx) error {
		project, err := a.openCronRootProject(ctx, tx, in.ProjectID)
		if err != nil {
			return err
		}
		actor, err := a.effectiveMutationActor(ctx, tx, in.ProjectID, in.Actor)
		if err != nil {
			return err
		}
		if in.DiscardMissed && (in.Paused || in.ExpectedRevision == nil) {
			return fmt.Errorf("%w: discard requires resume and retained project revision", cron.ErrInvalid)
		}
		if in.ExpectedRevision != nil && *in.ExpectedRevision != project.Revision {
			return &db.RevisionConflictError{CurrentRevision: project.Revision}
		}
		pause := db.CronProjectPauseFromMetadata(project.Metadata)
		patch := map[string]jsontext.Value{}
		switch {
		case in.DiscardMissed:
			// An unpaused project is a selected-revision no-op, except that a
			// malformed present cutoff can be repaired without a retained pause.
			values, err := cronMetadataValues(project.Metadata)
			if err != nil {
				return err
			}
			if pause == nil && !cronPassoverMalformed(values, db.CronPassoverMetadataKey) {
				break
			}
			var pausedAt *time.Time
			if pause != nil && !pause.Invalid {
				pausedAt = new(pause.PausedAt.UTC())
				// A legacy pause instant outside the cutoff domain cannot be retained.
				if !db.ValidCronPassoverTime(*pausedAt) {
					return fmt.Errorf("%w: invalid cron passover value", cron.ErrInvalid)
				}
			}
			if patch, err = cronPassoverPatch(values, db.CronPassoverMetadataKey, actor, time.Now().UTC(), pausedAt); err != nil {
				return err
			}
			if pause != nil {
				patch[db.CronProjectPauseMetadataKey] = jsontext.Value("null")
			}
		case in.Paused && pause == nil:
			patch[db.CronProjectPauseMetadataKey], err = json.Marshal(db.CronPauseValue{PausedBy: actor, PausedAt: time.Now().UTC(), Reason: in.Reason})
			if err != nil {
				return err
			}
		case !in.Paused && pause != nil:
			patch[db.CronProjectPauseMetadataKey] = jsontext.Value("null")
		}
		out, err = a.writeCronProjectMetadataTx(ctx, tx, project, actor, patch)
		if err != nil {
			return err
		}
		inboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, a.Postgres)
		if err != nil {
			return err
		}
		db.OverlayLocalInboxMetadata(&out.Project, inboxUID)
		return nil
	})
	if err != nil {
		return db.PatchProjectMetadataOut{}, err
	}
	return out, nil
}

// openCronRootProject locks a live project whose cron policy this instance owns.
func (a CronSQL) openCronRootProject(ctx context.Context, tx *sql.Tx, projectID int64) (db.Project, error) {
	if err := LockCronProject(ctx, tx, projectID); err != nil {
		return db.Project{}, err
	}
	if err := requireCronRootTx(ctx, tx, projectID); err != nil {
		return db.Project{}, err
	}
	return a.openCronProject(ctx, tx, projectID)
}

// cronMetadataValues decodes project metadata. A null value is absent.
func cronMetadataValues(raw db.JSONBlob) (map[string]jsontext.Value, error) {
	values := map[string]jsontext.Value{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			return nil, err
		}
	}
	maps.DeleteFunc(values, func(_ string, value jsontext.Value) bool { return value.Kind() == jsontext.KindNull })
	return values, nil
}

// cronPassoverMalformed reports a present cutoff that discard must repair.
func cronPassoverMalformed(values map[string]jsontext.Value, key string) bool {
	raw, present := values[key]
	_, err := db.DecodeCronPassover(raw)
	return present && err != nil
}

func requireCronRootTx(ctx context.Context, tx *sql.Tx, projectID int64) error {
	var role db.FederationRole
	err := tx.QueryRowContext(ctx, `SELECT role FROM federation_bindings WHERE project_id=$1`, projectID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Disabling federation does not transfer policy authority to a replica.
	if role != db.FederationRoleHub {
		return errors.Join(db.ErrFederatedReadOnly, db.ErrFederatedSpokeUnsupported)
	}
	return nil
}

func (a CronSQL) writeCronProjectMetadataTx(ctx context.Context, tx *sql.Tx, project db.Project, actor string, patch map[string]jsontext.Value) (db.PatchProjectMetadataOut, error) {
	var out db.PatchProjectMetadataOut
	next, err := db.ApplyMetadataPatch(jsontext.Value(project.Metadata), patch)
	if err != nil {
		return out, err
	}
	diff, err := metadata.Diff(jsontext.Value(project.Metadata), next)
	if err != nil {
		return out, err
	}
	out.Project = project
	out.NewRevision = project.Revision
	if len(diff) == 0 {
		return out, nil
	}
	project.Revision++
	project.Metadata = db.JSONBlob(next)
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET metadata=$1,revision=$2 WHERE id=$3`, string(next), project.Revision, project.ID); err != nil {
		return out, err
	}
	type keyDiff struct {
		From jsontext.Value `json:"from"`
		To   jsontext.Value `json:"to"`
	}
	changes := make(map[string]keyDiff, len(diff))
	for key, value := range diff {
		changes[key] = keyDiff{From: value.From, To: value.To}
	}
	payload, err := json.Marshal(struct {
		Diff        map[string]keyDiff `json:"diff"`
		RevisionNew int64              `json:"revision_new"`
	}{changes, project.Revision})
	if err != nil {
		return out, err
	}
	event, err := a.InsertEvent(ctx, tx, db.CronEvent{ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name, Type: "project.metadata_updated", Actor: actor, Payload: string(payload)})
	if err != nil {
		return out, err
	}
	return db.PatchProjectMetadataOut{Project: project, NewRevision: project.Revision, Changed: true, Event: event}, nil
}
