package httpd

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// ActiveProjectByUID resolves a target project by its UID and refuses
// archived rows. Returns the api.NewError envelope so the caller can
// `return nil, err`.
func ActiveProjectByUID(ctx context.Context, store db.Storage, uid string) (db.Project, error) {
	p, err := store.ProjectByUID(ctx, uid)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Project{}, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		return db.Project{}, InternalAPIError(err)
	}
	if p.DeletedAt != nil {
		return db.Project{}, api.NewError(404, "project_not_found", "project not found", "", nil)
	}
	return p, nil
}

// ProjectAccessAPIError maps a team or project access failure to an API error.
func ProjectAccessAPIError(err error) error {
	if errors.Is(err, db.ErrTeamNameExists) {
		return api.NewError(http.StatusConflict, "team_exists", "team name already exists", "", nil)
	}
	if errors.Is(err, db.ErrProjectAccessRevisionConflict) {
		return api.NewError(http.StatusConflict, "revision_conflict", "project access policy changed", "reload the current policy before editing", nil)
	}
	if errors.Is(err, db.ErrNotFound) {
		return ProjectAccessDenied()
	}
	return InternalAPIError(err)
}

// PathProjectResolve is the path that finds a project by name, alias, or folder.
const PathProjectResolve = "/api/v1/projects/resolve"

// ActiveProjectByID resolves a project by rowid for surface API handlers
// that should treat archived projects as not-found. Returns the api.NewError
// envelope directly so call sites can `return nil, err`.
//
// Internal helpers (merge, restore, alias resolve) that need to operate on
// archived rows must use store.ProjectByID directly.
func ActiveProjectByID(ctx context.Context, store db.Storage, id int64) (db.Project, error) {
	p, err := store.ProjectByID(ctx, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Project{}, api.NewError(404, "project_not_found", "project not found", "", nil)
		}
		return db.Project{}, InternalAPIError(err)
	}
	if p.DeletedAt != nil {
		return db.Project{}, archivedProjectError(ctx, p)
	}
	if err := AuthorizeIssueScopedProject(ctx, p); err != nil {
		return db.Project{}, err
	}
	return p, nil
}

// archivedProjectError is the 404 for an archived project. A caller who could
// read the project while it was active (project access policy, host access
// controller) also gets a hint naming the restore command; every other caller
// keeps the plain project_not_found, so the hint never confirms that a project
// the caller cannot read exists.
func archivedProjectError(ctx context.Context, p db.Project) error {
	plain := api.NewError(404, "project_not_found", "project not found", "", nil)
	if !CanSeeProject(ctx, p) {
		return plain
	}
	return api.NewError(404, "project_not_found", "project not found",
		fmt.Sprintf("project %s is archived; run 'kata projects restore id:%d' to bring it back", p.Name, p.ID), nil)
}

// ReleasedProjectName reports where name went when a rename or merge released
// it: the project that took over, and a message saying so. The message is empty
// when nothing released the name or the caller may not see that project. Call it
// only for a name that no project holds.
func ReleasedProjectName(ctx context.Context, store db.Storage, name string) (db.Project, string, error) {
	current, merged, err := store.ProjectByFormerName(ctx, name)
	if errors.Is(err, db.ErrNotFound) {
		return db.Project{}, "", nil
	}
	if err != nil {
		return db.Project{}, "", InternalAPIError(err)
	}
	if !CanSeeProject(ctx, current) {
		return db.Project{}, "", nil
	}
	change := "was renamed to"
	if merged {
		change = "was merged into"
	}
	return current, "project " + name + " " + change + " " + current.Name, nil
}

// CanSeeProject reports whether the caller may read p, or could while it was
// active.
func CanSeeProject(ctx context.Context, p db.Project) bool {
	if AuthorizeProjectTarget(ctx, p.UID) != nil {
		return false
	}
	// An issue-scoped credential reads only its subtree, and issue routes
	// resolve the project before they check containment, so the hint would
	// confirm that an out-of-subtree issue exists.
	if IssueScopeFromContext(ctx) != nil {
		return false
	}
	if HostAccessGoverns(ctx) {
		if _, err := AuthorizeHostProjectScope(ctx, []int64{p.ID}, nil, false); err != nil {
			return false
		}
	}
	return true
}

// DbProjectToOut maps a db.Project (internal row) to the API-shape
// ProjectOut. Metadata carries the JSON blob verbatim so consumers can
// read keys like `area` without a follow-up fetch. Stats stays nil —
// that field is populated only by the list-projects handler when
// ?include=stats is set (Task 3).
func DbProjectToOut(p db.Project) api.ProjectOut {
	metadata := p.Metadata
	if len(metadata) == 0 {
		metadata = db.JSONBlob(`{}`)
	}
	return api.ProjectOut{
		ID:        p.ID,
		UID:       p.UID,
		Name:      p.Name,
		Metadata:  metadata,
		Revision:  p.Revision,
		Active:    p.DeletedAt == nil,
		CreatedAt: p.CreatedAt,
		DeletedAt: p.DeletedAt,
	}
}

// ScopedProjectOut returns the project fields that an issue-scoped caller may
// see.
func ScopedProjectOut(p db.Project) api.ProjectOut {
	return api.ProjectOut{
		ID: p.ID, UID: p.UID, Name: p.Name, Revision: p.Revision, Active: p.DeletedAt == nil,
		Metadata: db.JSONBlob(`{}`),
	}
}

// DeliverProjectMutation publishes a project's change event.
func DeliverProjectMutation(cfg Config, event *db.Event) {
	cfg.Publish().Event(event.ProjectID, *event)
}
