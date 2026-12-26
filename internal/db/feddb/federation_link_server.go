package feddb

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
)

// CheckLinkSameServer requires linked spokes to share a canonical hub base URL.
// It permits local and hub projects.
func CheckLinkSameServer(ctx context.Context, q db.MoveQuery, fromProject, toProject int64) error {
	type project struct {
		name, hub string
		spoke     bool
	}
	read := func(id int64) (project, error) {
		var p project
		var role, hub sql.NullString
		err := q.QueryRowContext(ctx, `SELECT p.name,b.role,b.hub_url FROM projects p LEFT JOIN federation_bindings b ON b.project_id=p.id WHERE p.id=$1`, id).Scan(&p.name, &role, &hub)
		p.spoke = role.String == string(db.FederationRoleSpoke)
		p.hub = hub.String
		return p, err
	}
	from, err := read(fromProject)
	if err != nil {
		return err
	}
	to, err := read(toProject)
	if err != nil {
		return err
	}
	if !from.spoke && !to.spoke {
		return nil
	}
	if from.spoke && to.spoke {
		a, ae := httpurl.CanonicalHTTPBaseURL(from.hub)
		b, be := httpurl.CanonicalHTTPBaseURL(to.hub)
		if ae == nil && be == nil && a == b {
			return nil
		}
	}
	if !from.spoke && to.spoke {
		from, to = to, from
	}
	return &db.LinkServerMismatchError{From: from.name, To: to.name}
}
