package httpd

import (
	"context"
	"errors"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// CronAccessContextKey holds the db.CronAccessCheck that an enrollment handler
// authenticated.
type CronAccessContextKey struct{}

// CronRequestAccess carries the admitted identity rather than user attribution.
// Enrollment handlers attach their independently authenticated hop identity.
func CronRequestAccess(ctx context.Context) db.CronAccessCheck {
	if check, ok := ctx.Value(CronAccessContextKey{}).(db.CronAccessCheck); ok {
		return check
	}
	if ProjectOwnerAuthority(ctx) {
		return db.CronAccessCheck{}
	}
	principal, _ := PrincipalFromContext(ctx)
	return db.CronAccessCheck{Actor: principal.Actor, Enforce: true}
}

// CronPermissionAPIError reports a denied cron permission and the grant it
// needs.
func CronPermissionAPIError(err error, status int) error {
	grant := "required"
	if denied, ok := errors.AsType[*db.CronPermissionError](err); ok {
		grant = denied.Grant
	}
	return api.NewError(status, "cron_permission_denied", "cron permission denied", "ask the daemon owner to add you to a team with the "+grant+" grant (kata cron access show <project>)", nil)
}

// EffectiveCronAccess returns what the caller may do with cron in project.
func EffectiveCronAccess(ctx context.Context, cfg Config, project db.Project) (db.CronAccess, error) {
	if !EffectiveUIPolicy(ctx, cfg, false).Capabilities.Writable || EnsureAttributedWriteAllowed(ctx) != nil {
		return db.CronAccess{}, nil
	}
	// Hosted callers see the cron grants as the daemon evaluates them. This GET
	// makes no host write decision (no host mutation authorization) and keeps
	// the normal read-decision fence; the host controller still authorizes each
	// write independently of these values.
	binding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.CronAccess{}, err
	}
	if err == nil && binding.Enabled && binding.Role == db.FederationRoleSpoke && !binding.PushEnabled {
		return db.CronAccess{}, nil
	}
	check := CronRequestAccess(ctx)
	if !check.Enforce {
		return db.CronAccess{Define: true, Observe: true}, nil
	}
	return cfg.DB.CronActorAccess(ctx, project.UID, check.Actor)
}
