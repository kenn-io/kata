package cli

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// IssueIdentityForOutput holds the ways to name an issue in output.
type IssueIdentityForOutput struct {
	ProjectID int64  `json:"project_id"`
	UID       string `json:"uid"`
	ShortID   string `json:"short_id"`
}

func issueOutputFallback(issue IssueIdentityForOutput, err error) (string, error) {
	if issue.UID != "" {
		return textsafe.Line(issue.UID), nil
	}
	return "", err
}

// A qualified input can select a different project than a bare follow-up.
func currentIssueOutputRef(project, shortID string) string {
	defaultProject := strings.TrimSpace(flags.Project)
	if defaultProject == "" {
		if start, err := resolveStartPath(flags.Workspace); err == nil {
			defaultProject = workspaceProjectName(start)
		}
	}
	if project != defaultProject {
		return textsafe.Line(qualifiedIssueRef(shortID, project))
	}
	return textsafe.Line(shortID)
}

// Display lookup failures after a committed write fall back to stable identity.
func IssueRefForOutput(a DaemonAPI, requestedID int64, requestedName string, issue IssueIdentityForOutput) (string, error) {
	ref, _, err := IssueRefAndProjectForOutput(a, requestedID, requestedName, issue)
	return ref, err
}

// IssueRefAndProjectForOutput also returns the current display project for
// clients which compose their own identity fields. A stable UID fallback
// leaves the project unknown rather than reporting the former project.
func IssueRefAndProjectForOutput(a DaemonAPI, requestedID int64, requestedName string, issue IssueIdentityForOutput) (string, string, error) {
	if issue.ProjectID == 0 || issue.ProjectID == requestedID {
		return currentIssueOutputRef(requestedName, issue.ShortID), requestedName, nil
	}
	fallback := func(err error) (string, string, error) {
		ref, err := issueOutputFallback(issue, err)
		return ref, "", err
	}
	c, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return fallback(err)
	}
	response, callErr := c.ShowProjectWithResponse(a.Ctx, &generated.ShowProjectRequestOptions{PathParams: &generated.ShowProjectPath{ProjectID: issue.ProjectID}})
	if response == nil {
		return fallback(ExternalCLITransportError(response, callErr))
	}
	if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return fallback(err)
	}
	var body struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
	}
	if err := json.Unmarshal(response.Body, &body); err != nil {
		return fallback(err)
	}
	if body.Project.Name == "" {
		return fallback(fmt.Errorf("project display lookup returned no name"))
	}
	if body.Project.Name == requestedName {
		return currentIssueOutputRef(body.Project.Name, issue.ShortID), body.Project.Name, nil
	}
	return textsafe.Line(body.Project.Name + "#" + issue.ShortID), body.Project.Name, nil
}

// MutationIssueRefForOutput returns the shortest reference to a changed issue
// that works in the caller's folder.
func MutationIssueRefForOutput(cmd *cobra.Command, data []byte, requestedProject string) (string, error) {
	var body struct {
		Issue IssueIdentityForOutput `json:"issue"`
		Event *struct {
			ProjectID   int64  `json:"project_id"`
			ProjectName string `json:"project_name"`
		} `json:"event"`
		Changed bool `json:"changed"`
		Reused  bool `json:"reused"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return "", err
	}
	if requestedProject == "" || body.Issue.ProjectID == 0 {
		return currentIssueOutputRef(requestedProject, body.Issue.ShortID), nil
	}
	// Fresh issue events already carry the current canonical project name.
	// Replayed receipts can retain an earlier project name or ownership.
	if body.Changed && !body.Reused && body.Event != nil && body.Event.ProjectID == body.Issue.ProjectID && body.Event.ProjectName != "" {
		if body.Event.ProjectName == requestedProject {
			return currentIssueOutputRef(requestedProject, body.Issue.ShortID), nil
		}
		return textsafe.Line(body.Event.ProjectName + "#" + body.Issue.ShortID), nil
	}
	a, err := DialDaemon(cmd.Context())
	if err != nil {
		return issueOutputFallback(body.Issue, err)
	}
	start, err := ResolveStartPath(Flags.Workspace)
	if err != nil {
		return issueOutputFallback(body.Issue, err)
	}
	pid, name, err := ResolveProjectIDAndNameForRef(a, start, requestedProject, false)
	if err != nil {
		return issueOutputFallback(body.Issue, err)
	}
	return IssueRefForOutput(a, pid, name, body.Issue)
}
