package sqlitestore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/crondb"
)

// CronAccessPolicy reads daemon-local cron authority.
func (s *Store) CronAccessPolicy(ctx context.Context, projectUID string) (db.ProjectCronAccessPolicy, error) {
	return crondb.ReadCronAccessPolicy(ctx, s.readQ, projectUID)
}

// SetCronAccessPolicy serializes CAS, epoch invalidation, and attributed audit.
func (s *Store) SetCronAccessPolicy(ctx context.Context, policy db.ProjectCronAccessPolicy, actor string) (db.ProjectCronAccessPolicy, db.Event, error) {
	if err := validateProjectAccessAdmin(actor); err != nil {
		return db.ProjectCronAccessPolicy{}, db.Event{}, err
	}
	var result db.ProjectCronAccessPolicy
	var event db.Event
	err := s.withProjectAccessTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = crondb.SetCronAccessPolicyTx(ctx, tx, policy)
		if err != nil {
			return err
		}
		if err := bumpProjectAccess(ctx, tx); err != nil {
			return err
		}
		event, err = s.projectAccessAudit(ctx, tx, "project.cron_access_changed", actor, result)
		return err
	})
	if err != nil {
		return db.ProjectCronAccessPolicy{}, db.Event{}, err
	}
	return result, event, nil
}

// CronActorAccess reads the caller's effective grants in one read query without
// taking the project-access write lock. Callers intersect credential write authority separately.
func (s *Store) CronActorAccess(ctx context.Context, projectUID, actor string) (db.CronAccess, error) {
	return crondb.ReadCronActorAccess(ctx, s.readQ, projectUID, actor)
}
