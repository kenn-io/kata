package cli

import (
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/kata/internal/shortid"
)

// ErrNoWorkspaceProject reports a bare ref in a folder with no active project:
// .kata.toml names none, and neither does the workspace alias.
var ErrNoWorkspaceProject = errors.New("no project bound to this workspace; use a qualified ref (e.g. kata#abc4)")

// ResolvedRef is what a CLI command passes to the API: the project
// identifier (always a name string; the daemon resolves it to a project_id)
// and the issue ref string suitable for use as the {ref} path component.
type ResolvedRef struct {
	ProjectName string
	RefForAPI   string
}

// ResolveRef parses a positional CLI argument as either a qualified short_id
// ("kata#abc4"), a bare short_id ("abc4"), or a 26-char ULID. workspaceProject
// is the project name for the bare and ULID forms. It is empty when .kata.toml
// names none, and the workspace alias then decides the project.
//
// All-digit refs shorter than shortid.MinLength ("12", "kata#42") are
// rejected with a guidance message because no valid short_id is that short
// — they almost certainly originate from legacy `kata show 12` muscle
// memory. All-digit refs ≥ MinLength digits ("1234") parse normally; ~1% of
// auto-generated short_ids are all-digit so rejecting them would break the
// CLI for those issues.
func ResolveRef(arg, workspaceProject string) (ResolvedRef, error) {
	if n, err := strconv.Atoi(arg); err == nil && len(arg) < shortid.MinLength {
		_ = n
		return ResolvedRef{}, fmt.Errorf("%q looks like a legacy issue number; use a short_id (e.g. abc4) or kata#abc4", arg)
	}
	parsed, err := shortid.Parse(arg)
	if err != nil {
		if errors.Is(err, shortid.ErrInvalidRef) {
			return ResolvedRef{}, fmt.Errorf("%q is not a valid issue ref: %w", arg, err)
		}
		return ResolvedRef{}, err
	}
	switch {
	case parsed.Project != "":
		return ResolvedRef{ProjectName: parsed.Project, RefForAPI: parsed.ShortID}, nil
	case parsed.ULID != "":
		return ResolvedRef{ProjectName: workspaceProject, RefForAPI: parsed.ULID}, nil
	default:
		return ResolvedRef{ProjectName: workspaceProject, RefForAPI: parsed.ShortID}, nil
	}
}
