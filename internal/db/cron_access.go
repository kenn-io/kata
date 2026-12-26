package db

import (
	"encoding/json/v2"
	"errors"
	"fmt"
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
