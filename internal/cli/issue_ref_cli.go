package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/teammate/selection"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ResolveIssueRefForCommand parses one positional issue-ref argument, resolves
// the project it binds to into a numeric project ID, and returns the parsed
// pieces every ref-consuming command needs: the cobra context, the daemon
// base URL, the resolved project ID, and a ResolvedIssueRef whose RefForAPI
// is the literal {ref} the URL path expects.
//
// A qualified ref ("kata#abc4") overrides the workspace's project binding so
// `kata show kata#abc4` works from any workspace. A bare short_id / ULID
// inherits the workspace's bound project. When neither source supplies a
// project name, the daemon is asked for the workspace's alias, or for
// start_path outside a Git repository.
//
// Destructive verbs that operate on soft-deleted issues get that tolerance
// from their subsequent HydrateRefWithQualified call with includeDeleted=true;
// resolving the positional ref itself needs no destructive-command option.
func ResolveIssueRefForCommand(cmd *cobra.Command, ref string) (context.Context, string, int64, ResolvedIssueRef, error) {
	return ResolveIssueRefForCommandWithOptions(cmd, ref, false, false)
}

// ResolveIssueRefForWrite is ResolveIssueRefForCommand for a write. Unless
// preview is set, a person at a terminal whose folder isn't linked is asked
// to run kata init.
func ResolveIssueRefForWrite(cmd *cobra.Command, ref string, preview bool) (context.Context, string, int64, ResolvedIssueRef, error) {
	return ResolveIssueRefForCommandWithOptions(cmd, ref, false, !preview)
}

// ResolveIssueRefForCommandWithOptions resolves an issue reference. It can
// include archived projects and offer to link the folder.
func ResolveIssueRefForCommandWithOptions(
	cmd *cobra.Command,
	ref string,
	includeArchivedProject, offer bool,
) (context.Context, string, int64, ResolvedIssueRef, error) {
	ctx := cmd.Context()
	start, err := ResolveStartPath(Flags.Workspace)
	if err != nil {
		return nil, "", 0, ResolvedIssueRef{}, err
	}
	a, err := DialDaemon(ctx)
	if err != nil {
		return nil, "", 0, ResolvedIssueRef{}, err
	}
	lookup := func() (int64, ResolvedIssueRef, error) {
		return lookupIssueRef(cmd, a, start, ref, includeArchivedProject)
	}
	pid, issue, err := lookup()
	if offer && UnlinkedRef(err, ref) {
		if err = CheckUnlinkedFolder(cmd, a, start, err); err == nil {
			pid, issue, err = lookup()
		}
	}
	if err != nil {
		return nil, "", 0, ResolvedIssueRef{}, err
	}
	return selection.WithTranscriptProject(a.Ctx, issue.ProjectName), a.BaseURL, pid, issue, nil
}

// RefError returns err as a validation error.
func RefError(err error) *Error {
	return &Error{Message: err.Error(), Kind: KindValidation, ExitCode: ExitValidation, Cause: err}
}

// ParseCommandRef parses ref against --project or the workspace binding, and
// reports whether the project came from the workspace binding.
func ParseCommandRef(start, ref string) (ResolvedRef, bool, error) {
	project := strings.TrimSpace(Flags.Project)
	// ResolveRef fills ProjectName for both explicit and inherited names.
	// Preserve the source so workspace-bound refs retain alias resolution
	// and binding repair after a project rename or merge.
	workspaceBound := project == "" && !strings.Contains(ref, "#")
	if project == "" {
		project = WorkspaceProjectName(start)
	}
	parsed, err := ResolveRef(ref, project)
	return parsed, workspaceBound, err
}

func lookupIssueRef(
	cmd *cobra.Command, a DaemonAPI, start, ref string, includeArchivedProject bool,
) (int64, ResolvedIssueRef, error) {
	parsed, workspaceBound, err := ParseCommandRef(start, ref)
	if err != nil {
		return 0, ResolvedIssueRef{}, RefError(err)
	}
	project, numeric, err := resolveNumericRefProject(cmd, a, ref, includeArchivedProject)
	if err != nil {
		return 0, ResolvedIssueRef{}, err
	}
	if numeric {
		return project.ID, ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: project.Name}, nil
	}
	pid, projectName, err := ResolveCommandRefProject(a, start, parsed, workspaceBound, includeArchivedProject)
	if err != nil {
		return 0, ResolvedIssueRef{}, err
	}
	return pid, ResolvedIssueRef{
		RefForAPI:   parsed.RefForAPI,
		ProjectName: projectName,
	}, nil
}

// ResolveCommandRefProject resolves the project of a ref that ParseCommandRef
// parsed. A workspace-bound ref resolves through the workspace alias, also when
// no .kata.toml names a project.
func ResolveCommandRefProject(
	a DaemonAPI, start string, parsed ResolvedRef, workspaceBound, includeArchived bool,
) (int64, string, error) {
	if parsed.ProjectName == "" {
		return ResolveUnnamedRefProject(a, start, nil)
	}
	name := parsed.ProjectName
	if workspaceBound {
		name = ""
	}
	return ResolveProjectIDAndNameForRef(a, start, name, includeArchived)
}

// ResolveUnnamedRefProject resolves the project of a bare ref by alias alone,
// for a workspace whose .kata.toml names no project. It returns
// ErrNoWorkspaceProject when there is no usable alias or the daemon finds no
// project for it. Connection and access failures stay as they are.
func ResolveUnnamedRefProject(a DaemonAPI, start string, headers map[string]string) (int64, string, error) {
	body, _, err := BuildResolveRequest(a.Ctx, start)
	if err != nil || body["alias"] == nil {
		return 0, "", RefError(ErrNoWorkspaceProject)
	}
	pid, name, err := PostProjectResolve(a, body, headers)
	if ce, ok := errors.AsType[*Error](err); ok {
		switch ce.Code {
		case "project_not_initialized", "project_not_found", "validation",
			"scoped_operation_forbidden": // an older daemon's answer to an issue-scoped token
			return 0, "", RefError(ErrNoWorkspaceProject)
		}
	}
	return pid, name, err
}

// resolveNumericRefProject supports numeric project IDs for bare UIDs in show, brief and comment.
func resolveNumericRefProject(cmd *cobra.Command, a DaemonAPI, ref string, includeArchived bool) (ProjectRef, bool, error) {
	if cmd.Name() != "show" && cmd.Name() != "brief" && cmd.Name() != "comment" && (cmd.Parent() == nil || cmd.Parent().Name() != "comment") {
		return ProjectRef{}, false, nil
	}
	parsed, err := shortid.Parse(ref)
	if err != nil || parsed.ULID == "" {
		return ProjectRef{}, false, nil
	}
	selector := strings.TrimSpace(Flags.Project)
	if selector == "" {
		return ProjectRef{}, false, nil
	}
	id, err := strconv.ParseInt(selector, 10, 64)
	if err != nil {
		return ProjectRef{}, false, nil
	}
	project, err := ResolveProjectByID(a, id, includeArchived)
	return project, true, err
}

// ResolveProjectIDAndNameForRef resolves the project ID + canonical project
// name needed by ref-consuming commands. A qualified ref (e.g. "kata#abc4")
// pins the project name; a bare ref / ULID inherits the workspace binding.
// The canonical name is used by destructive verbs to format the
// X-Kata-Confirm header value ("DELETE <project>#<short_id>").
func ResolveProjectIDAndNameForRef(
	a DaemonAPI,
	startPath, refProjectName string,
	includeArchived bool,
) (int64, string, error) {
	saved := Flags.Project
	Flags.Project = refProjectName
	defer func() { Flags.Project = saved }()
	projectID, projectName, err := ResolveProjectIDAndNameWithClient(a, startPath)
	if err == nil || !includeArchived {
		return projectID, projectName, err
	}
	var cliErr *Error
	if !errors.As(err, &cliErr) || cliErr.Kind != KindNotFound {
		return 0, "", err
	}
	if refProjectName == "" {
		refProjectName = WorkspaceProjectName(startPath)
	}
	project, err := resolveArchivedRefProject(a, refProjectName)
	return project.ID, project.Name, err
}

// HydrateRefWithQualified does a daemon GET to resolve the issue's short_id
// and project name, then populates QualifiedID and ShortID on ref. Used by
// destructive verbs whose X-Kata-Confirm header requires "<project>#<short_id>".
//
// includeDeleted matches the destructive flows that operate on soft-deleted
// issues (purge of a previously-deleted issue, restore).
func HydrateRefWithQualified(ctx context.Context, baseURL string, pid int64, ref ResolvedIssueRef, includeDeleted bool) (ResolvedIssueRef, error) {
	client, err := HTTPClientFor(ctx, baseURL)
	if err != nil {
		return ref, err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return ref, err
	}
	response, callErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: pid, Ref: ref.RefForAPI}, Query: &generated.ShowIssueQuery{IncludeDeleted: &includeDeleted}})
	if response == nil {
		return ref, ExternalCLITransportError(response, callErr)
	}
	if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return ref, err
	}
	bs := response.Body
	var out struct {
		Issue struct {
			ShortID   string `json:"short_id"`
			ProjectID int64  `json:"project_id"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(bs, &out); err != nil {
		return ref, err
	}
	ref.CurrentProjectID = out.Issue.ProjectID
	// Former short IDs and ULIDs can resolve to an issue that moved out of
	// the route's project. Confirmation must name its current project.
	if out.Issue.ProjectID != 0 && out.Issue.ProjectID != pid {
		response, callErr := apiClient.ShowProjectWithResponse(ctx, &generated.ShowProjectRequestOptions{
			PathParams: &generated.ShowProjectPath{ProjectID: out.Issue.ProjectID},
		})
		if response == nil {
			return ref, ExternalCLITransportError(response, callErr)
		}
		if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return ref, err
		}
		var project struct {
			Project struct {
				Name string `json:"name"`
			} `json:"project"`
		}
		if err := json.Unmarshal(response.Body, &project); err != nil {
			return ref, err
		}
		ref.ProjectName = project.Project.Name
	}
	ref.ShortID = out.Issue.ShortID
	if ref.ProjectName != "" && ref.ShortID != "" {
		ref.QualifiedID = ref.ProjectName + "#" + ref.ShortID
	}
	return ref, nil
}

// WorkspaceProjectName reads .kata.toml at startPath and returns its project
// name. Returns "" when no readable .kata.toml is found or when it has no
// name binding.
func WorkspaceProjectName(startPath string) string {
	cfg, _, err := config.FindProjectConfig(startPath)
	if err != nil || cfg == nil {
		return ""
	}
	return cfg.Project.Name
}

// RefToWire purely parses one link-flag ref into the wire value the daemon
// expects. The daemon owns existence, soft-delete, and idempotent-remove checks.
//
// When currentProject is known, a qualified ref for another project stays
// qualified; otherwise refs use the bare wire shape.
func RefToWire(ref, flagName, currentProject string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", &Error{
			Message:  fmt.Sprintf("%s must not be empty", flagName),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	parsed, err := ResolveRef(ref, currentProject)
	if err != nil {
		return "", &Error{
			Message:  fmt.Sprintf("%s: %s", flagName, err.Error()),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	if currentProject != "" && parsed.ProjectName != "" && parsed.ProjectName != currentProject {
		return parsed.ProjectName + "#" + parsed.RefForAPI, nil
	}
	return parsed.RefForAPI, nil
}

// RefsToWire preserves the input order and rejects the whole slice when any
// entry is invalid.
func RefsToWire(refs []string, flagName, currentProject string) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		s, err := RefToWire(r, flagName, currentProject)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// SingletonRefToWire normalizes an at-most-one flag's StringSliceVar storage.
// Equivalent repeated forms are accepted; distinct refs are rejected.
func SingletonRefToWire(values []string, flagName, currentProject string) (string, error) {
	if len(values) == 0 {
		return "", nil
	}
	first := strings.TrimSpace(values[0])
	firstResolved, err := RefToWire(first, flagName, currentProject)
	if err != nil {
		return "", err
	}
	for _, v := range values[1:] {
		trimmed := strings.TrimSpace(v)
		if trimmed == first {
			continue
		}
		resolved, err := RefToWire(trimmed, flagName, currentProject)
		if err != nil {
			return "", err
		}
		if resolved != firstResolved {
			return "", &Error{
				Message: fmt.Sprintf("%s only accepts one ref; got %q and %q which resolve to different issues",
					flagName, first, trimmed),
				Kind:     KindValidation,
				ExitCode: ExitValidation,
			}
		}
	}
	return firstResolved, nil
}
