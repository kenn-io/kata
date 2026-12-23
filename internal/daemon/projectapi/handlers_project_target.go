package projectapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/httpd"
)

type projectTargetRequest interface {
	Target() *api.ProjectTarget
}

type projectNameResponse interface {
	SetProjectName(string)
}

// WithResolvedProject keeps project selection inside the mutation request.
// HostAccess authorizes name selectors as all-project operations before this
// handler runs, matching the standalone resolve endpoint's authority.
func WithResolvedProject[I any, O any, PI interface {
	*I
	projectTargetRequest
}, PO interface {
	*O
	projectNameResponse
}](cfg httpd.Config, handler func(context.Context, *I) (*O, error)) func(context.Context, *I) (*O, error) {
	return func(ctx context.Context, in *I) (*O, error) {
		target := PI(in).Target()
		name, named := strings.CutPrefix(target.ProjectSelector, "name:")
		var canonicalName string
		if named {
			var alias *api.AliasInput
			if target.ProjectAlias != "" || target.ProjectAliasKind != "" {
				// Alias resolution mutates: a first-seen alias attaches to the
				// matched project. Issue-scoped credentials must be refused
				// before that resolution runs, or a rejected request could
				// leave an alias attached to an out-of-scope project.
				if httpd.IssueScopeFromContext(ctx) != nil {
					return nil, api.NewError(http.StatusForbidden, "scoped_operation_forbidden",
						"operation is not available to an issue-scoped credential", "", nil)
				}
				if err := httpd.EnsureAttributedWriteAllowed(ctx); err != nil {
					return nil, err
				}
				if principal, ok := httpd.PrincipalFromContext(ctx); ok && principal.Kind == httpd.PrincipalWebLocal {
					return nil, api.NewError(http.StatusForbidden, "web_local_operation_forbidden",
						"local web sessions cannot resolve projects through daemon aliases", "", nil)
				}
				alias = &api.AliasInput{Identity: target.ProjectAlias, Kind: target.ProjectAliasKind}
			}
			resolved, err := resolveProject(ctx, cfg.DB, alias, name, "", true)
			if err != nil {
				return nil, err
			}
			target.ProjectID = resolved.Project.ID
			canonicalName = resolved.Project.Name
		} else {
			if target.ProjectAlias != "" || target.ProjectAliasKind != "" {
				return nil, api.NewError(http.StatusBadRequest, "validation",
					"project alias headers require a name: project selector", "", nil)
			}
			id, err := strconv.ParseInt(target.ProjectSelector, 10, 64)
			if err != nil {
				return nil, api.NewError(http.StatusBadRequest, "validation",
					"project selector must be a numeric ID or name:<project name>", "", nil)
			}
			project, err := httpd.ActiveProjectByID(ctx, cfg.DB, id)
			if err != nil {
				return nil, err
			}
			target.ProjectID = project.ID
			canonicalName = project.Name
		}
		out, err := handler(ctx, in)
		if err != nil {
			return nil, err
		}
		PO(out).SetProjectName(canonicalName)
		return out, nil
	}
}
