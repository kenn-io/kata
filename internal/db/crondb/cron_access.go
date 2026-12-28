package crondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"strings"

	"go.kenn.io/kata/internal/db"
)

type cronAccessRowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type cronAccessQuerier interface {
	cronAccessRowQuerier
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type cronAccessTx interface {
	db.Transaction
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ReadCronAccessPolicy reads one project's local cron grants from the policy tables.
func ReadCronAccessPolicy(ctx context.Context, q cronAccessQuerier, projectUID string) (db.ProjectCronAccessPolicy, error) {
	var defineMode, observeMode sql.NullString
	var revision sql.NullInt64
	err := q.QueryRowContext(ctx, `
		SELECT c.define_mode, c.observe_mode, c.revision
		  FROM projects p
		  LEFT JOIN cron_access_policies c ON c.project_uid = p.uid
		 WHERE p.uid = $1 AND p.uid <> $2`, projectUID, db.SystemProjectUID).Scan(&defineMode, &observeMode, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ProjectCronAccessPolicy{}, db.ErrNotFound
	}
	if err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	if !defineMode.Valid {
		return db.ProjectCronAccessPolicy{
			ProjectUID: projectUID,
			Define:     db.CronGrant{Mode: "any", TeamUIDs: []string{}},
			Observe:    db.CronGrant{Mode: "any", TeamUIDs: []string{}},
		}, nil
	}
	if !observeMode.Valid || !revision.Valid || revision.Int64 <= 0 {
		return db.ProjectCronAccessPolicy{}, errors.New("corrupt cron access policy row")
	}
	policy := db.ProjectCronAccessPolicy{
		ProjectUID: projectUID,
		Define:     db.CronGrant{Mode: defineMode.String, TeamUIDs: []string{}},
		Observe:    db.CronGrant{Mode: observeMode.String, TeamUIDs: []string{}},
		Revision:   revision.Int64,
	}
	rows, err := q.QueryContext(ctx, `SELECT grant_kind, team_uid FROM cron_access_teams WHERE project_uid = $1 ORDER BY grant_kind, team_uid`, projectUID)
	if err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, teamUID string
		if err := rows.Scan(&kind, &teamUID); err != nil {
			return db.ProjectCronAccessPolicy{}, err
		}
		switch kind {
		case "define":
			policy.Define.TeamUIDs = append(policy.Define.TeamUIDs, teamUID)
		case "observe":
			policy.Observe.TeamUIDs = append(policy.Observe.TeamUIDs, teamUID)
		default:
			return db.ProjectCronAccessPolicy{}, fmt.Errorf("invalid cron grant kind %q", kind)
		}
	}
	if err := rows.Err(); err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	return db.NormalizeCronAccessPolicy(policy)
}

// requireCronAccessTeamsTx checks every named team inside the caller's
// transaction so a deletion cannot interleave with the write.
func requireCronAccessTeamsTx(ctx context.Context, tx db.Transaction, policy db.ProjectCronAccessPolicy) error {
	for _, grant := range []db.CronGrant{policy.Define, policy.Observe} {
		for _, team := range grant.TeamUIDs {
			var found string
			if err := tx.QueryRowContext(ctx, `SELECT uid FROM teams WHERE uid = $1`, team).Scan(&found); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return db.ErrCronAccessTeamNotFound
				}
				return err
			}
		}
	}
	return nil
}

func writeCronAccessPolicyTx(ctx context.Context, tx db.Transaction, policy db.ProjectCronAccessPolicy) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO cron_access_policies(project_uid, define_mode, observe_mode, revision)
		VALUES($1, $2, $3, $4)
		ON CONFLICT(project_uid) DO UPDATE
		   SET define_mode = excluded.define_mode,
		       observe_mode = excluded.observe_mode,
		       revision = excluded.revision`,
		policy.ProjectUID, policy.Define.Mode, policy.Observe.Mode, policy.Revision); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cron_access_teams WHERE project_uid = $1`, policy.ProjectUID); err != nil {
		return err
	}
	for _, grant := range []struct {
		kind  string
		teams []string
	}{{"define", policy.Define.TeamUIDs}, {"observe", policy.Observe.TeamUIDs}} {
		for _, teamUID := range grant.teams {
			if _, err := tx.ExecContext(ctx, `INSERT INTO cron_access_teams(project_uid, grant_kind, team_uid) VALUES($1, $2, $3)`, policy.ProjectUID, grant.kind, teamUID); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetCronAccessPolicyTx checks mandatory CAS and team references then stores the
// policy. The caller holds the exclusive access epoch lock and appends audit.
func SetCronAccessPolicyTx(ctx context.Context, tx cronAccessTx, policy db.ProjectCronAccessPolicy) (db.ProjectCronAccessPolicy, error) {
	policy, err := db.NormalizeCronAccessPolicy(policy)
	if err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	current, err := ReadCronAccessPolicy(ctx, tx, policy.ProjectUID)
	if err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	if policy.Revision != current.Revision {
		return db.ProjectCronAccessPolicy{}, db.ErrCronAccessRevisionConflict
	}
	if err := requireCronAccessTeamsTx(ctx, tx, policy); err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	policy.Revision++
	if err := writeCronAccessPolicyTx(ctx, tx, policy); err != nil {
		return db.ProjectCronAccessPolicy{}, err
	}
	return policy, nil
}

// ReadCronActorAccess evaluates grants and current project visibility in one query.
func ReadCronActorAccess(ctx context.Context, q cronAccessRowQuerier, projectUID, actor string) (db.CronAccess, error) {
	if actor != "" {
		if err := db.ValidateTokenActor(actor); err != nil {
			return db.CronAccess{}, err
		}
	}
	actor = strings.TrimSpace(actor)
	var defineMode, observeMode string
	var visible, hasDefineTeam, hasObserveTeam bool
	err := q.QueryRowContext(ctx, `
		SELECT
			COALESCE(c.define_mode, 'any'),
			COALESCE(c.observe_mode, 'any'),
			(COALESCE(a.visibility, 'all') = 'all' OR EXISTS(
				SELECT 1 FROM project_access_teams pat
				JOIN team_memberships tm ON tm.team_uid = pat.team_uid
				WHERE pat.project_uid = p.uid AND tm.actor = $2
			)),
			EXISTS(
				SELECT 1 FROM cron_access_teams ct
				JOIN team_memberships tm ON tm.team_uid = ct.team_uid
				WHERE ct.project_uid = p.uid AND ct.grant_kind = 'define' AND tm.actor = $2
			),
			EXISTS(
				SELECT 1 FROM cron_access_teams ct
				JOIN team_memberships tm ON tm.team_uid = ct.team_uid
				WHERE ct.project_uid = p.uid AND ct.grant_kind = 'observe' AND tm.actor = $2
			)
		  FROM projects p
		  LEFT JOIN project_access_policies a ON a.project_uid = p.uid
		  LEFT JOIN cron_access_policies c ON c.project_uid = p.uid
		 WHERE p.uid = $1 AND p.uid <> $3`, projectUID, actor, db.SystemProjectUID).Scan(&defineMode, &observeMode, &visible, &hasDefineTeam, &hasObserveTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return db.CronAccess{}, db.ErrNotFound
	}
	if err != nil {
		return db.CronAccess{}, err
	}
	if (defineMode != "any" && defineMode != "teams") || (observeMode != "any" && observeMode != "teams") {
		return db.CronAccess{}, errors.New("corrupt cron access policy mode")
	}
	if !visible {
		return db.CronAccess{}, nil
	}
	return db.CronAccess{
		Define:  defineMode == "any" || hasDefineTeam,
		Observe: observeMode == "any" || hasObserveTeam,
	}, nil
}

// ExportCronAccessPolicies emits validated typed authority only for owner backups.
func ExportCronAccessPolicies(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) iter.Seq2[db.ImportRecord, error] {
	return func(yield func(db.ImportRecord, error) bool) {
		rows, err := q.QueryContext(ctx, `
			SELECT p.project_uid, p.define_mode, p.observe_mode, p.revision, t.grant_kind, t.team_uid
			  FROM cron_access_policies p
			  LEFT JOIN cron_access_teams t ON t.project_uid = p.project_uid
			 ORDER BY p.project_uid, t.grant_kind, t.team_uid`)
		if err != nil {
			yield(nil, err)
			return
		}
		defer func() { _ = rows.Close() }()
		var current *db.ProjectCronAccessPolicy
		flush := func() bool {
			if current == nil {
				return true
			}
			policy, err := db.NormalizeCronAccessPolicy(*current)
			if err != nil {
				yield(nil, err)
				return false
			}
			return yield(&policy, nil)
		}
		for rows.Next() {
			var projectUID, defineMode, observeMode string
			var revision int64
			var grantKind, teamUID sql.NullString
			if err := rows.Scan(&projectUID, &defineMode, &observeMode, &revision, &grantKind, &teamUID); err != nil {
				yield(nil, err)
				return
			}
			if current == nil || current.ProjectUID != projectUID {
				if !flush() {
					return
				}
				current = &db.ProjectCronAccessPolicy{
					ProjectUID: projectUID,
					Define:     db.CronGrant{Mode: defineMode, TeamUIDs: []string{}},
					Observe:    db.CronGrant{Mode: observeMode, TeamUIDs: []string{}},
					Revision:   revision,
				}
			}
			if grantKind.Valid && teamUID.Valid {
				switch grantKind.String {
				case "define":
					current.Define.TeamUIDs = append(current.Define.TeamUIDs, teamUID.String)
				case "observe":
					current.Observe.TeamUIDs = append(current.Observe.TeamUIDs, teamUID.String)
				default:
					yield(nil, fmt.Errorf("invalid cron grant kind %q", grantKind.String))
					return
				}
			}
		}
		if err := rows.Err(); err != nil {
			yield(nil, err)
			return
		}
		flush()
	}
}

// ImportCronAccessPolicyTx restores an exact revision after project/team replay.
func ImportCronAccessPolicyTx(ctx context.Context, tx cronAccessTx, policy db.ProjectCronAccessPolicy) error {
	policy, err := db.NormalizeCronAccessPolicy(policy)
	if err != nil {
		return err
	}
	if policy.Revision < 1 {
		return errors.New("invalid backup cron policy revision")
	}
	var found string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE uid = $1 AND uid <> $2`, policy.ProjectUID, db.SystemProjectUID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return db.ErrNotFound
		}
		return err
	}
	if err := requireCronAccessTeamsTx(ctx, tx, policy); err != nil {
		return err
	}
	return writeCronAccessPolicyTx(ctx, tx, policy)
}

// DeleteAllCronAccessPoliciesTx removes target-only policies during owner restore.
func DeleteAllCronAccessPoliciesTx(ctx context.Context, tx db.Transaction) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM cron_access_policies`)
	return err
}

// TakeCronAccessPolicyForUIDRewriteTx removes and returns a project's local cron
// policy before rewriting projects.uid during federation adoption.
func TakeCronAccessPolicyForUIDRewriteTx(ctx context.Context, tx cronAccessTx, projectUID string) (*db.ProjectCronAccessPolicy, error) {
	policy, err := ReadCronAccessPolicy(ctx, tx, projectUID)
	if err != nil || policy.Revision == 0 {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cron_access_policies WHERE project_uid = $1`, projectUID); err != nil {
		return nil, err
	}
	return &policy, nil
}

// RestoreCronAccessPolicyAfterUIDRewriteTx reinserts a taken local cron policy
// under the adopted project UID.
func RestoreCronAccessPolicyAfterUIDRewriteTx(ctx context.Context, tx db.Transaction, policy *db.ProjectCronAccessPolicy, projectUID string) error {
	if policy == nil {
		return nil
	}
	restored := *policy
	restored.ProjectUID = projectUID
	return writeCronAccessPolicyTx(ctx, tx, restored)
}
