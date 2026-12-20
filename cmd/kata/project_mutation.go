package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	kataclient "go.kenn.io/kata/pkg/client"
)

// projectMutation carries the locally known project selector to the daemon.
// Only operations which need canonical identity before submitting their body
// (relationship validation and path-only workspaces) resolve it separately.
// cmd and start let send offer kata init when the daemon finds no project.
type projectMutation struct {
	api      daemonAPI
	cmd      *cobra.Command
	start    string
	selector string
	name     string
	id       int64
	headers  map[string]string
	repair   func(string) error
}

func projectAliasForHeaders(body map[string]any) (string, string, error) {
	alias, _ := body["alias"].(map[string]any)
	identity, _ := alias["identity"].(string)
	kind, _ := alias["kind"].(string)
	if strings.Trim(identity, " \t") != identity || strings.Trim(kind, " \t") != kind {
		return "", "", externalCLIValidation("project alias cannot be sent with leading or trailing spaces or tabs")
	}
	return identity, kind, nil
}

func projectMutationHeaders(body map[string]any) (map[string]string, error) {
	identity, kind, err := projectAliasForHeaders(body)
	if err != nil || (identity == "" && kind == "") {
		return nil, err
	}
	return map[string]string{
		"X-Kata-Project-Alias":      identity,
		"X-Kata-Project-Alias-Kind": kind,
	}, nil
}

func prepareProjectMutation(cmd *cobra.Command, a daemonAPI, start string, resolveNow bool) (*projectMutation, error) {
	p := &projectMutation{api: a, cmd: cmd, start: start}
	if !resolveNow {
		body, repair, err := buildResolveRequest(a.ctx, start, false)
		if err != nil {
			return nil, err
		}
		if _, pathOnly := body["start_path"]; !pathOnly {
			p.name, _ = body["name"].(string)
			p.selector = "name:" + p.name
			p.repair = repair
			p.headers, err = projectMutationHeaders(body)
			return p, err
		}
	}
	resolved, err := offerInit(cmd, a, start, true, func() (projectRef, error) {
		id, name, err := resolveProjectIDAndNameWithClient(a, start)
		return projectRef{ID: id, Name: name}, err
	})
	if err != nil {
		return nil, err
	}
	p.id, p.name, p.selector = resolved.ID, resolved.Name, strconv.FormatInt(resolved.ID, 10)
	return p, nil
}

func prepareIssueMutation(cmd *cobra.Command, ref string, resolveNow bool) (*projectMutation, resolvedIssueRef, error) {
	start, err := resolveStartPath(flags.Workspace)
	if err != nil {
		return nil, resolvedIssueRef{}, err
	}
	a, err := dialDaemon(cmd.Context())
	if err != nil {
		return nil, resolvedIssueRef{}, err
	}
	p, issue, err := prepareIssueMutationWith(cmd, a, start, ref, resolveNow)
	if !errors.Is(err, errNoWorkspaceProject) {
		return p, issue, err
	}
	if err := checkUnlinkedFolder(cmd, a, start, err); err != nil {
		return nil, resolvedIssueRef{}, err
	}
	return prepareIssueMutationWith(cmd, a, start, ref, resolveNow)
}

func prepareIssueMutationWith(cmd *cobra.Command, a daemonAPI, start, ref string, resolveNow bool) (*projectMutation, resolvedIssueRef, error) {
	project := strings.TrimSpace(flags.Project)
	// ResolveRef fills ProjectName for both explicit and inherited names.
	// Preserve the source so workspace-bound refs retain alias resolution
	// and binding repair after a project rename or merge.
	workspaceBound := project == "" && !strings.Contains(ref, "#")
	if project == "" {
		project = workspaceProjectName(start)
	}
	parsed, err := ResolveRef(ref, project)
	if err != nil {
		return nil, resolvedIssueRef{}, refError(err)
	}
	if workspaceBound {
		p, err := prepareProjectMutation(cmd, a, start, resolveNow)
		if err != nil {
			return nil, resolvedIssueRef{}, err
		}
		return p, resolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.name}, nil
	}
	// A qualified ref or --project names its project, which init can't create.
	p := &projectMutation{api: a, name: parsed.ProjectName, selector: "name:" + parsed.ProjectName}
	selected, numeric, err := resolveNumericRefProject(cmd, a, ref, false)
	if err != nil {
		return nil, resolvedIssueRef{}, err
	}
	if numeric {
		p.id, p.name, p.selector = selected.ID, selected.Name, strconv.FormatInt(selected.ID, 10)
		return p, resolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.name}, nil
	}
	if resolveNow {
		p.id, p.name, err = resolveProjectIDAndNameForRef(a, start, parsed.ProjectName, false)
		if err != nil {
			return nil, resolvedIssueRef{}, err
		}
		p.selector = strconv.FormatInt(p.id, 10)
	}
	return p, resolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.name}, nil
}

func (p *projectMutation) generatedClient() (*kataclient.Client, error) {
	return kataclient.NewWithHTTPClient(p.api.baseURL, p.api.client,
		kataclient.WithRequestEditor(func(_ context.Context, req *http.Request) error {
			for key, value := range p.headers {
				req.Header.Set(key, value)
			}
			return nil
		}))
}

func (p *projectMutation) finishMutation(resp *http.Response, data []byte, callErr error) ([]byte, error) {
	if resp == nil {
		return nil, externalCLITransportError(resp, callErr)
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		if canonical := resp.Header.Get("X-Kata-Project-Name"); canonical != "" {
			p.name = canonical
		}
		if p.repair != nil {
			if err := p.repair(p.name); err != nil {
				return nil, &cliError{
					Message: fmt.Sprintf("issue mutation succeeded but workspace binding repair failed: %v; do not repeat the mutation", err),
					Kind:    kindInternal, Code: "workspace_repair_failed", ExitCode: ExitInternal,
				}
			}
		}
	}
	if err := externalCLIResponseError(resp.StatusCode, data, callErr); err != nil {
		return nil, err
	}
	return data, nil
}

// Follow-up comments use the current project ID and stable issue UID returned
// by the successful mutation, including after a move changes the short ID.
func (p *projectMutation) comment(data []byte, actor, body, teammate string) error {
	if body == "" {
		return nil
	}
	var response struct {
		Issue struct {
			ProjectID int64  `json:"project_id"`
			UID       string `json:"uid"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return fmt.Errorf("issue mutation succeeded but reading its identity for --comment failed: %w", err)
	}
	return postFollowupComment(p.api.ctx, p.api.client, p.api.baseURL, response.Issue.ProjectID, response.Issue.UID, actor, body, teammate)
}
