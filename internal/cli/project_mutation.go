package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/teammate/selection"
	kataclient "go.kenn.io/kata/pkg/client"
)

// ProjectMutation carries the locally known project selector to the daemon.
// Only operations which need canonical identity before submitting their body
// (relationship validation and path-only workspaces) resolve it separately.
// cmd and start let send offer kata init when the daemon finds no project.
type ProjectMutation struct {
	API      DaemonAPI
	Cmd      *cobra.Command
	Start    string
	Selector string
	Name     string
	ID       int64
	headers  map[string]string
	Repair   func(string) error
}

// PrepareProjectMutation prepares a write in the project of start. With
// resolveNow, it looks up the project before the write.
func PrepareProjectMutation(cmd *cobra.Command, a DaemonAPI, start string, resolveNow bool) (*ProjectMutation, error) {
	p := &ProjectMutation{API: a, Cmd: cmd, Start: start}
	if !resolveNow {
		body, repair, err := BuildResolveRequest(a.Ctx, start)
		if err != nil {
			return nil, err
		}
		if _, pathOnly := body["start_path"]; !pathOnly {
			p.Name, _ = body["name"].(string)
			p.Selector = "name:" + p.Name
			p.Repair = repair
			if alias, ok := body["alias"].(map[string]any); ok {
				identity, _ := alias["identity"].(string)
				kind, _ := alias["kind"].(string)
				p.headers = map[string]string{
					"X-Kata-Project-Alias":      identity,
					"X-Kata-Project-Alias-Kind": kind,
				}
			}
			return p, nil
		}
	}
	resolved, err := OfferInit(cmd, a, start, true, func() (ProjectRef, error) {
		id, name, err := ResolveProjectIDAndNameWithClient(a, start)
		return ProjectRef{ID: id, Name: name}, err
	})
	if err != nil {
		return nil, err
	}
	p.ID, p.Name, p.Selector = resolved.ID, resolved.Name, strconv.FormatInt(resolved.ID, 10)
	return p, nil
}

// PrepareIssueMutation prepares a write to the issue that ref names.
func PrepareIssueMutation(cmd *cobra.Command, ref string, resolveNow bool) (*ProjectMutation, ResolvedIssueRef, error) {
	start, err := ResolveStartPath(Flags.Workspace)
	if err != nil {
		return nil, ResolvedIssueRef{}, err
	}
	a, err := DialDaemon(cmd.Context())
	if err != nil {
		return nil, ResolvedIssueRef{}, err
	}
	p, issue, err := prepareIssueMutationWith(cmd, a, start, ref, resolveNow)
	if !errors.Is(err, ErrNoWorkspaceProject) {
		return p, issue, err
	}
	if err := CheckUnlinkedFolder(cmd, a, start, err); err != nil {
		return nil, ResolvedIssueRef{}, err
	}
	return prepareIssueMutationWith(cmd, a, start, ref, resolveNow)
}

func prepareIssueMutationWith(cmd *cobra.Command, a DaemonAPI, start, ref string, resolveNow bool) (*ProjectMutation, ResolvedIssueRef, error) {
	parsed, workspaceBound, err := ParseCommandRef(start, ref)
	if err != nil {
		return nil, ResolvedIssueRef{}, RefError(err)
	}
	if workspaceBound && parsed.ProjectName != "" {
		p, err := PrepareProjectMutation(cmd, a, start, resolveNow)
		if err != nil {
			return nil, ResolvedIssueRef{}, err
		}
		//nolint:fatcontext // This request context must carry the resolved workspace project.
		p.API.Ctx = selection.WithTranscriptProject(p.API.Ctx, p.Name)
		return p, ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.Name}, nil
	}
	if workspaceBound {
		// Look the alias up before the write, so a folder without a project
		// gets the same refusal as a read.
		p := &ProjectMutation{API: a, Start: start}
		p.ID, p.Name, err = ResolveCommandRefProject(a, start, parsed, true, false)
		if err != nil {
			return nil, ResolvedIssueRef{}, err
		}
		p.Selector = strconv.FormatInt(p.ID, 10)
		p.API.Ctx = selection.WithTranscriptProject(p.API.Ctx, p.Name)
		return p, ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.Name}, nil
	}
	// A qualified ref or --project names its project, which init can't create.
	p := &ProjectMutation{API: a, Start: start, Name: parsed.ProjectName, Selector: "name:" + parsed.ProjectName}
	selected, numeric, err := resolveNumericRefProject(cmd, a, ref, false)
	if err != nil {
		return nil, ResolvedIssueRef{}, err
	}
	if numeric {
		p.ID, p.Name, p.Selector = selected.ID, selected.Name, strconv.FormatInt(selected.ID, 10)
		p.API.Ctx = selection.WithTranscriptProject(p.API.Ctx, p.Name)
		return p, ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.Name}, nil
	}
	if resolveNow {
		p.ID, p.Name, err = ResolveProjectIDAndNameForRef(a, start, parsed.ProjectName, false)
		if err != nil {
			return nil, ResolvedIssueRef{}, err
		}
		p.Selector = strconv.FormatInt(p.ID, 10)
	}
	p.API.Ctx = selection.WithTranscriptProject(p.API.Ctx, p.Name)
	return p, ResolvedIssueRef{RefForAPI: parsed.RefForAPI, ProjectName: p.Name}, nil
}

// GeneratedClient returns an API client that sends this write's headers.
func (p *ProjectMutation) GeneratedClient() (*kataclient.Client, error) {
	return kataclient.NewWithHTTPClient(p.API.BaseURL, p.API.Client,
		kataclient.WithRequestEditor(func(_ context.Context, req *http.Request) error {
			for key, value := range p.headers {
				req.Header.Set(key, value)
			}
			return nil
		}))
}

// FinishMutation returns the response body, or the error in it.
func (p *ProjectMutation) FinishMutation(resp *http.Response, data []byte, callErr error) ([]byte, error) {
	if resp == nil {
		return nil, ExternalCLITransportError(resp, callErr)
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		if canonical := resp.Header.Get("X-Kata-Project-Name"); canonical != "" {
			p.Name = canonical
		}
		if p.Repair != nil {
			if err := p.Repair(p.Name); err != nil {
				return nil, &Error{
					Message: fmt.Sprintf("issue mutation succeeded but workspace binding repair failed: %v; do not repeat the mutation", err),
					Kind:    KindInternal, Code: "workspace_repair_failed", ExitCode: ExitInternal,
				}
			}
		}
	}
	if err := ExternalCLIResponseError(resp.StatusCode, data, callErr); err != nil {
		return nil, err
	}
	return data, nil
}

// Comment adds a comment after the write.
// Follow-up comments use the current project ID and stable issue UID returned
// by the successful mutation, including after a move changes the short ID.
func (p *ProjectMutation) Comment(data []byte, actor, body, teammate string) error {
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
	return PostFollowupComment(p.API.Ctx, p.API.Client, p.API.BaseURL, response.Issue.ProjectID, response.Issue.UID, actor, body, teammate)
}
