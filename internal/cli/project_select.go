package cli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ProjectAliasRef is another name for a project, such as its Git remote.
type ProjectAliasRef struct {
	ID            int64  `json:"id"`
	ProjectID     int64  `json:"project_id"`
	AliasIdentity string `json:"alias_identity"`
	AliasKind     string `json:"alias_kind"`
}

// ProjectRef is a project as the project list returns it.
type ProjectRef struct {
	ID        int64             `json:"id"`
	UID       string            `json:"uid"`
	Name      string            `json:"name"`
	DeletedAt *time.Time        `json:"deleted_at,omitempty"`
	Aliases   []ProjectAliasRef `json:"aliases,omitempty"`
}

// ResolveProjectSelectorOrID resolves a project by selector, or by ID when no
// selector matches.
func ResolveProjectSelectorOrID(a DaemonAPI, selector string) (ProjectRef, error) {
	project, err := ResolveProjectSelector(a, selector)
	var cliErr *Error
	if errors.As(err, &cliErr) && cliErr.Kind == KindNotFound {
		// Let the daemon return the restore hint for archived projects.
		return ResolveProjectSelectorIncludingArchived(a, selector)
	}
	return project, err
}

// ResolveProjectSelector resolves an active project by name, alias, or a
// suffix of either.
func ResolveProjectSelector(a DaemonAPI, selector string) (ProjectRef, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ProjectRef{}, &Error{Message: "project selector must be non-empty", Kind: KindValidation, ExitCode: ExitValidation}
	}
	_, parseErr := strconv.ParseInt(selector, 10, 64)
	projects, err := LoadProjectRefsWithArchived(a, parseErr == nil)
	if err != nil {
		return ProjectRef{}, err
	}
	return ResolveActiveProjectFromRefs(selector, projects)
}

// ResolveProjectArgFlagOrWorkspace offers kata init when write is set and
// the workspace has no project; cmd may be nil otherwise.
func ResolveProjectArgFlagOrWorkspace(
	cmd *cobra.Command,
	a DaemonAPI,
	args []string,
	write bool,
) (ProjectRef, error) {
	if len(args) > 0 {
		return ResolveProjectSelector(a, args[0])
	}
	if projectName := strings.TrimSpace(Flags.Project); projectName != "" {
		return ResolveProjectSelector(a, projectName)
	}
	start, err := ResolveStartPath(Flags.Workspace)
	if err != nil {
		return ProjectRef{}, err
	}
	return OfferInit(cmd, a, start, write, func() (ProjectRef, error) {
		id, name, err := ResolveProjectIDAndNameWithClient(a, start)
		return ProjectRef{ID: id, Name: name}, err
	})
}

// ResolveProjectSelectorIncludingArchived is ResolveProjectSelector, and also
// finds archived projects.
func ResolveProjectSelectorIncludingArchived(a DaemonAPI, selector string) (ProjectRef, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return ProjectRef{}, &Error{Message: "project selector must be non-empty", Kind: KindValidation, ExitCode: ExitValidation}
	}
	projects, err := LoadProjectRefsIncludingArchived(a)
	if err != nil {
		return ProjectRef{}, err
	}
	return ResolveProjectSelectorFromRefs(selector, projects)
}

func resolveArchivedRefProject(a DaemonAPI, name string) (ProjectRef, error) {
	projects, err := LoadProjectRefsIncludingArchived(a)
	if err != nil {
		return ProjectRef{}, err
	}
	matcher := ProjectMatchesSelector
	if _, err := strconv.ParseInt(name, 10, 64); err == nil {
		matcher = ProjectNameExact
	}
	return matchProjectName(name, projects, true, matcher)
}

// ResolveActiveProjectFromRefs is ResolveProjectSelector over projects that
// the caller already has.
func ResolveActiveProjectFromRefs(selector string, projects []ProjectRef) (ProjectRef, error) {
	return matchProjectSelector(selector, projects, false)
}

// ResolveProjectSelectorFromRefs is ResolveProjectSelectorIncludingArchived
// over projects that the caller already has.
func ResolveProjectSelectorFromRefs(selector string, projects []ProjectRef) (ProjectRef, error) {
	return matchProjectSelector(selector, projects, true)
}

// ResolveProjectByID finds a project by its row ID.
func ResolveProjectByID(a DaemonAPI, id int64, includeArchived bool) (ProjectRef, error) {
	projects, err := LoadProjectRefsWithArchived(a, includeArchived)
	if err != nil {
		return ProjectRef{}, err
	}
	for _, project := range projects {
		if project.ID == id && (includeArchived || project.DeletedAt == nil) {
			return project, nil
		}
	}
	return ProjectRef{}, projectIDNotFound(id)
}

func projectIDNotFound(id int64) error {
	return &Error{Message: fmt.Sprintf("project #%d not found", id), Kind: KindNotFound, ExitCode: ExitNotFound}
}

func matchProjectSelector(selector string, projects []ProjectRef, includeArchived bool) (ProjectRef, error) {
	matcher := ProjectMatchesSelector
	number, explicitID := strings.CutPrefix(selector, "id:")
	if id, err := strconv.ParseInt(number, 10, 64); err == nil {
		match, ok, err := UniqueProjectMatch(selector, projects, func(project ProjectRef, value string) bool {
			// Count archived collisions for bare numbers before checking availability.
			return project.ID == id || (!explicitID && ProjectNameExact(project, value))
		})
		if err != nil {
			return match, err
		}
		if !ok || (!includeArchived && match.DeletedAt != nil) {
			return ProjectRef{}, projectIDNotFound(id)
		}
		return match, nil
	}
	if name, ok := strings.CutPrefix(selector, "name:"); ok {
		matcher = func(project ProjectRef, _ string) bool { return ProjectNameExact(project, name) }
	}
	return matchProjectName(selector, projects, includeArchived, matcher)
}

func matchProjectName(selector string, projects []ProjectRef, includeArchived bool, matcher projectSelectorMatcher) (ProjectRef, error) {
	if match, ok, err := UniqueProjectMatch(selector, projects, func(project ProjectRef, value string) bool {
		return (includeArchived || project.DeletedAt == nil) && matcher(project, value)
	}); err != nil {
		return match, err
	} else if ok {
		return match, nil
	}
	return ProjectRef{}, &Error{
		Message:  fmt.Sprintf("project selector %q did not match any project", selector),
		Kind:     KindNotFound,
		ExitCode: ExitNotFound,
	}
}

// LoadProjectRefsIncludingArchived lists all projects with their aliases.
func LoadProjectRefsIncludingArchived(a DaemonAPI) ([]ProjectRef, error) {
	return LoadProjectRefsWithArchived(a, true)
}

// LoadProjectRefsWithArchived lists projects with their aliases, and archived
// ones when includeArchived is set.
func LoadProjectRefsWithArchived(a DaemonAPI, includeArchived bool) ([]ProjectRef, error) {
	include := "aliases"
	if includeArchived {
		include = "archived,aliases"
	}
	query := &generated.ListProjectsQuery{Include: &include}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return nil, err
	}
	response, callErr := apiClient.ListProjectsWithResponse(a.Ctx, &generated.ListProjectsRequestOptions{Query: query})
	if response == nil {
		return nil, ExternalCLITransportError(response, callErr)
	}
	if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return nil, err
	}
	var list struct {
		Projects []ProjectRef `json:"projects"`
	}
	if err := json.Unmarshal(response.Body, &list); err != nil {
		return nil, err
	}
	// Daemons on API 0.77.0+ honor include=aliases and always return a JSON
	// array (including [] when a project has none), leaving Aliases non-nil.
	// Older daemons ignore unknown include tokens and omit the field; fetch
	// those aliases per project so alias selectors and detach keep working.
	for i := range list.Projects {
		if list.Projects[i].DeletedAt != nil || list.Projects[i].Aliases != nil {
			continue
		}
		showResp, showErr := apiClient.ShowProjectWithResponse(a.Ctx, &generated.ShowProjectRequestOptions{
			PathParams: &generated.ShowProjectPath{ProjectID: list.Projects[i].ID},
		})
		if showResp == nil {
			return nil, ExternalCLITransportError(showResp, showErr)
		}
		if err := ExternalCLIResponseError(showResp.StatusCode, showResp.Body, showErr); err != nil {
			return nil, err
		}
		var show struct {
			Aliases []ProjectAliasRef `json:"aliases"`
		}
		if err := json.Unmarshal(showResp.Body, &show); err != nil {
			return nil, err
		}
		list.Projects[i].Aliases = show.Aliases
	}
	return list.Projects, nil
}

type projectSelectorMatcher func(ProjectRef, string) bool

// UniqueProjectMatch returns the one project that matches selector. Two
// matches are an error.
func UniqueProjectMatch(selector string, projects []ProjectRef, matchesSelector projectSelectorMatcher) (ProjectRef, bool, error) {
	matches := make([]ProjectRef, 0, 1)
	seen := make(map[int64]bool)
	for _, project := range projects {
		if matchesSelector(project, selector) && !seen[project.ID] {
			seen[project.ID] = true
			matches = append(matches, project)
		}
	}
	switch len(matches) {
	case 0:
		return ProjectRef{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return ProjectRef{}, false, &Error{
			Message:  ambiguousProjectSelectorMessage(selector, matches),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
}

// ProjectMatchesSelector reports whether selector names project in any
// accepted way.
func ProjectMatchesSelector(project ProjectRef, selector string) bool {
	return ProjectNameExact(project, selector) ||
		ProjectAliasExact(project, selector) ||
		projectNameSuffix(project, selector) ||
		projectAliasSuffix(project, selector)
}

// ProjectAliasExact reports whether the project holds exactly this alias.
func ProjectAliasExact(project ProjectRef, selector string) bool {
	for _, alias := range project.Aliases {
		if alias.AliasIdentity == selector {
			return true
		}
	}
	return false
}

func projectAliasSuffix(project ProjectRef, selector string) bool {
	for _, alias := range project.Aliases {
		if suffixMatches(alias.AliasIdentity, selector) {
			return true
		}
	}
	return false
}

// ProjectNameExact reports whether selector is the project's full name.
func ProjectNameExact(project ProjectRef, selector string) bool {
	return project.Name == selector
}

func projectNameSuffix(project ProjectRef, selector string) bool {
	return suffixMatches(project.Name, selector)
}

func suffixMatches(value, selector string) bool {
	return value == selector ||
		strings.HasSuffix(value, "/"+selector) ||
		strings.HasSuffix(value, ":"+selector)
}

func ambiguousProjectSelectorMessage(selector string, matches []ProjectRef) string {
	parts := make([]string, 0, len(matches))
	for _, match := range matches {
		parts = append(parts, fmt.Sprintf("#%d %s", match.ID, textsafe.Line(match.Name)))
	}
	return fmt.Sprintf("project selector %q is ambiguous: %s; pass id:<ID> or name:<name>", selector, strings.Join(parts, ", "))
}

// WriteAgentProjectAction writes the agent success line for a project command.
func WriteAgentProjectAction(w io.Writer, action string, fields ...AgentField) error {
	if _, err := fmt.Fprintf(w, "OK project action=%s", AgentValue(action)); err != nil {
		return err
	}
	for _, f := range fields {
		if f.Value == nil {
			continue
		}
		if _, err := fmt.Fprintf(w, " %s=%s", f.Name, AgentValue(*f.Value)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w)
	return err
}
