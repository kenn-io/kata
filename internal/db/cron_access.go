package db

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/uid"
)

// ErrCronPermissionDenied reports a missing definition or observation grant.
var ErrCronPermissionDenied = errors.New("cron permission denied")

// CronAccessCheck binds grant evaluation to authenticated request authority.
// Enforce is false only for daemon-owner or internal operations.
type CronAccessCheck struct {
	Actor   string
	Enforce bool
}

// ErrCronAccessRevisionConflict reports a stale cron policy revision.
var ErrCronAccessRevisionConflict = errors.New("cron access revision conflict")

// ErrCronAccessTeamNotFound reports a grant that names a team that does not
// exist. It also satisfies ErrNotFound for callers that only need that class.
var ErrCronAccessTeamNotFound = fmt.Errorf("cron access team: %w", ErrNotFound)

// CronGrant names the local teams allowed one cron operation.
type CronGrant struct {
	Mode     string   `json:"mode"`
	TeamUIDs []string `json:"team_uids"`
}

// ProjectCronAccessPolicy retains independent daemon-local cron grants.
type ProjectCronAccessPolicy struct {
	ProjectUID string    `json:"project_uid"`
	Define     CronGrant `json:"define"`
	Observe    CronGrant `json:"observe"`
	Revision   int64     `json:"revision"`
}

// ImportKind identifies the owner-only portable policy record.
func (*ProjectCronAccessPolicy) ImportKind() string { return "project_cron_access_policy" }

// CronAccess contains the actor's grants within project visibility.
type CronAccess struct {
	Define  bool `json:"define"`
	Observe bool `json:"observe"`
}

// NormalizeCronAccessPolicy validates and canonicalizes an API or backup
// policy. Revision zero is valid only for the initial compare-and-swap request.
func NormalizeCronAccessPolicy(policy ProjectCronAccessPolicy) (ProjectCronAccessPolicy, error) {
	if !uid.Valid(policy.ProjectUID) || policy.ProjectUID != strings.ToUpper(policy.ProjectUID) || policy.ProjectUID == SystemProjectUID || policy.Revision < 0 {
		return ProjectCronAccessPolicy{}, errors.New("invalid cron policy identity or revision")
	}
	for _, grant := range []*CronGrant{&policy.Define, &policy.Observe} {
		if grant.Mode != "any" && grant.Mode != "teams" {
			return ProjectCronAccessPolicy{}, errors.New("invalid cron grant mode")
		}
		if len(grant.TeamUIDs) > 64 || (grant.Mode == "any" && len(grant.TeamUIDs) > 0) {
			return ProjectCronAccessPolicy{}, errors.New("invalid cron grant teams")
		}
		grant.TeamUIDs = slices.Clone(grant.TeamUIDs)
		if grant.TeamUIDs == nil {
			grant.TeamUIDs = []string{}
		}
		slices.Sort(grant.TeamUIDs)
		for i, team := range grant.TeamUIDs {
			if !uid.Valid(team) || team != strings.ToUpper(team) || (i > 0 && grant.TeamUIDs[i-1] == team) {
				return ProjectCronAccessPolicy{}, errors.New("invalid or duplicate cron team UID")
			}
		}
	}
	return policy, nil
}

type backupCronGrant struct {
	Mode     string    `json:"mode"`
	TeamUIDs *[]string `json:"team_uids"`
}

type cronAccessBackupRecord struct {
	ProjectUID string          `json:"project_uid"`
	Define     backupCronGrant `json:"define"`
	Observe    backupCronGrant `json:"observe"`
	Revision   int64           `json:"revision"`
}

// DecodeCronAccessBackupRecord reads a typed owner-backup policy record. It
// refuses unknown members or omitted grant lists so a newer restriction cannot
// be silently broadened during restore.
func DecodeCronAccessBackupRecord(raw []byte) (ProjectCronAccessPolicy, error) {
	var record cronAccessBackupRecord
	if err := json.Unmarshal(raw, &record, json.RejectUnknownMembers(true)); err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	if record.Define.TeamUIDs == nil || record.Observe.TeamUIDs == nil {
		return ProjectCronAccessPolicy{}, errors.New("cron policy grant must state team_uids")
	}
	return NormalizeCronAccessPolicy(ProjectCronAccessPolicy{
		ProjectUID: record.ProjectUID, Revision: record.Revision,
		Define:  CronGrant{Mode: record.Define.Mode, TeamUIDs: *record.Define.TeamUIDs},
		Observe: CronGrant{Mode: record.Observe.Mode, TeamUIDs: *record.Observe.TeamUIDs},
	})
}

type cronAccessRowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type cronAccessQuerier interface {
	cronAccessRowQuerier
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type cronAccessTx interface {
	Transaction
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// ReadCronAccessPolicy reads one project's local cron grants from the policy tables.
func ReadCronAccessPolicy(ctx context.Context, q cronAccessQuerier, projectUID string) (ProjectCronAccessPolicy, error) {
	var defineMode, observeMode sql.NullString
	var revision sql.NullInt64
	err := q.QueryRowContext(ctx, `
		SELECT c.define_mode, c.observe_mode, c.revision
		  FROM projects p
		  LEFT JOIN cron_access_policies c ON c.project_uid = p.uid
		 WHERE p.uid = $1 AND p.uid <> $2`, projectUID, SystemProjectUID).Scan(&defineMode, &observeMode, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectCronAccessPolicy{}, ErrNotFound
	}
	if err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	if !defineMode.Valid {
		return ProjectCronAccessPolicy{
			ProjectUID: projectUID,
			Define:     CronGrant{Mode: "any", TeamUIDs: []string{}},
			Observe:    CronGrant{Mode: "any", TeamUIDs: []string{}},
		}, nil
	}
	if !observeMode.Valid || !revision.Valid || revision.Int64 <= 0 {
		return ProjectCronAccessPolicy{}, errors.New("corrupt cron access policy row")
	}
	policy := ProjectCronAccessPolicy{
		ProjectUID: projectUID,
		Define:     CronGrant{Mode: defineMode.String, TeamUIDs: []string{}},
		Observe:    CronGrant{Mode: observeMode.String, TeamUIDs: []string{}},
		Revision:   revision.Int64,
	}
	rows, err := q.QueryContext(ctx, `SELECT grant_kind, team_uid FROM cron_access_teams WHERE project_uid = $1 ORDER BY grant_kind, team_uid`, projectUID)
	if err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, teamUID string
		if err := rows.Scan(&kind, &teamUID); err != nil {
			return ProjectCronAccessPolicy{}, err
		}
		switch kind {
		case "define":
			policy.Define.TeamUIDs = append(policy.Define.TeamUIDs, teamUID)
		case "observe":
			policy.Observe.TeamUIDs = append(policy.Observe.TeamUIDs, teamUID)
		default:
			return ProjectCronAccessPolicy{}, fmt.Errorf("invalid cron grant kind %q", kind)
		}
	}
	if err := rows.Err(); err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	return NormalizeCronAccessPolicy(policy)
}

// requireCronAccessTeamsTx checks every named team inside the caller's
// transaction so a deletion cannot interleave with the write.
func requireCronAccessTeamsTx(ctx context.Context, tx Transaction, policy ProjectCronAccessPolicy) error {
	for _, grant := range []CronGrant{policy.Define, policy.Observe} {
		for _, team := range grant.TeamUIDs {
			var found string
			if err := tx.QueryRowContext(ctx, `SELECT uid FROM teams WHERE uid = $1`, team).Scan(&found); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrCronAccessTeamNotFound
				}
				return err
			}
		}
	}
	return nil
}

func writeCronAccessPolicyTx(ctx context.Context, tx Transaction, policy ProjectCronAccessPolicy) error {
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
func SetCronAccessPolicyTx(ctx context.Context, tx cronAccessTx, policy ProjectCronAccessPolicy) (ProjectCronAccessPolicy, error) {
	policy, err := NormalizeCronAccessPolicy(policy)
	if err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	current, err := ReadCronAccessPolicy(ctx, tx, policy.ProjectUID)
	if err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	if policy.Revision != current.Revision {
		return ProjectCronAccessPolicy{}, ErrCronAccessRevisionConflict
	}
	if err := requireCronAccessTeamsTx(ctx, tx, policy); err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	policy.Revision++
	if err := writeCronAccessPolicyTx(ctx, tx, policy); err != nil {
		return ProjectCronAccessPolicy{}, err
	}
	return policy, nil
}

// ReadCronActorAccess evaluates grants and current project visibility in one query.
func ReadCronActorAccess(ctx context.Context, q cronAccessRowQuerier, projectUID, actor string) (CronAccess, error) {
	if actor != "" {
		if err := ValidateTokenActor(actor); err != nil {
			return CronAccess{}, err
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
		 WHERE p.uid = $1 AND p.uid <> $3`, projectUID, actor, SystemProjectUID).Scan(&defineMode, &observeMode, &visible, &hasDefineTeam, &hasObserveTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return CronAccess{}, ErrNotFound
	}
	if err != nil {
		return CronAccess{}, err
	}
	if (defineMode != "any" && defineMode != "teams") || (observeMode != "any" && observeMode != "teams") {
		return CronAccess{}, errors.New("corrupt cron access policy mode")
	}
	if !visible {
		return CronAccess{}, nil
	}
	return CronAccess{
		Define:  defineMode == "any" || hasDefineTeam,
		Observe: observeMode == "any" || hasObserveTeam,
	}, nil
}

// ExportCronAccessPolicies emits validated typed authority only for owner backups.
func ExportCronAccessPolicies(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) iter.Seq2[ImportRecord, error] {
	return func(yield func(ImportRecord, error) bool) {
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
		var current *ProjectCronAccessPolicy
		flush := func() bool {
			if current == nil {
				return true
			}
			policy, err := NormalizeCronAccessPolicy(*current)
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
				current = &ProjectCronAccessPolicy{
					ProjectUID: projectUID,
					Define:     CronGrant{Mode: defineMode, TeamUIDs: []string{}},
					Observe:    CronGrant{Mode: observeMode, TeamUIDs: []string{}},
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
func ImportCronAccessPolicyTx(ctx context.Context, tx cronAccessTx, policy ProjectCronAccessPolicy) error {
	policy, err := NormalizeCronAccessPolicy(policy)
	if err != nil {
		return err
	}
	if policy.Revision < 1 {
		return errors.New("invalid backup cron policy revision")
	}
	var found string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM projects WHERE uid = $1 AND uid <> $2`, policy.ProjectUID, SystemProjectUID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if err := requireCronAccessTeamsTx(ctx, tx, policy); err != nil {
		return err
	}
	return writeCronAccessPolicyTx(ctx, tx, policy)
}

// DeleteAllCronAccessPoliciesTx removes target-only policies during owner restore.
func DeleteAllCronAccessPoliciesTx(ctx context.Context, tx Transaction) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM cron_access_policies`)
	return err
}

// TakeCronAccessPolicyForUIDRewriteTx removes and returns a project's local cron
// policy before rewriting projects.uid during federation adoption.
func TakeCronAccessPolicyForUIDRewriteTx(ctx context.Context, tx cronAccessTx, projectUID string) (*ProjectCronAccessPolicy, error) {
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
func RestoreCronAccessPolicyAfterUIDRewriteTx(ctx context.Context, tx Transaction, policy *ProjectCronAccessPolicy, projectUID string) error {
	if policy == nil {
		return nil
	}
	restored := *policy
	restored.ProjectUID = projectUID
	return writeCronAccessPolicyTx(ctx, tx, restored)
}
