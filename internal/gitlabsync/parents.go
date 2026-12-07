package gitlabsync

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ParentScan states what a parent read established.
type ParentScan uint8

const (
	// ParentScanAbsent supplies no parent information.
	ParentScanAbsent ParentScan = iota
	// ParentScanUnsupported means the host lacks the work item hierarchy, so
	// existing source-managed parent links are preserved.
	ParentScanUnsupported
	// ParentScanComplete covers every child in Scanned.
	ParentScanComplete
)

// ParentData carries authoritative hierarchy reads for scanned children.
// A child absent from Scanned keeps its existing parent link. A scanned child
// whose parent is outside the bound project (an epic or another project) is
// listed in External and also keeps its existing parent link.
type ParentData struct {
	Scan     ParentScan
	Scanned  map[int]bool
	ParentOf map[int]int64
	External map[int]bool
}

// Authoritative reports whether the read decides iid's parent link.
func (d ParentData) Authoritative(iid int) bool {
	return d.Scan == ParentScanComplete && d.Scanned[iid] && !d.External[iid]
}

// hierarchyQuery is the only GraphQL document the credential guard accepts.
const hierarchyQuery = `query($fullPath: ID!, $iids: [String!]) { project(fullPath: $fullPath) { id workItems(iids: $iids, first: 100) { nodes { id iid widgets { type ... on WorkItemWidgetHierarchy { parent { id namespace { fullPath } } } } } } } }`

type graphQLBody struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// graphQLRequestScoped permits only the hierarchy query for the bound path.
func graphQLRequestScoped(req *http.Request, b Binding) bool {
	if req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		return false
	}
	var payload struct {
		Query     string                    `json:"query"`
		Variables map[string]jsontext.Value `json:"variables"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Query != hierarchyQuery || len(payload.Variables) != 2 {
		return false
	}
	var path string
	var iids []string
	if json.Unmarshal(payload.Variables["fullPath"], &path) != nil || !strings.EqualFold(path, b.ProjectPath) {
		return false
	}
	return json.Unmarshal(payload.Variables["iids"], &iids) == nil && len(iids) > 0 && len(iids) <= pageSize
}

type hierarchyResponse struct {
	Data *struct {
		Project *struct {
			ID        string `json:"id"`
			WorkItems *struct {
				Nodes []struct {
					ID      string `json:"id"`
					IID     string `json:"iid"`
					Widgets []struct {
						Type   string          `json:"type"`
						Parent *jsontext.Value `json:"parent"`
					} `json:"widgets"`
				} `json:"nodes"`
			} `json:"workItems"`
		} `json:"project"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func gidNumber(gid, kind string) (int64, bool) {
	prefix := "gid://gitlab/" + kind + "/"
	if !strings.HasPrefix(gid, prefix) {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(gid, prefix), 10, 64)
	return n, err == nil && n > 0
}

// Parents reads hierarchy parents in GraphQL batches of at most 100 iids.
// projectPath must be the path just verified by the numeric project read.
func (s *httpSession) Parents(ctx context.Context, projectPath string, iids []int) (ParentData, error) {
	data := ParentData{Scan: ParentScanComplete, Scanned: map[int]bool{}, ParentOf: map[int]int64{}, External: map[int]bool{}}
	if s.binding.ProjectID <= 0 || !strings.EqualFold(projectPath, s.binding.ProjectPath) {
		return ParentData{}, fmt.Errorf("GitLab parent read requires the verified project path")
	}
	for start := 0; start < len(iids); start += pageSize {
		batch := iids[start:min(start+pageSize, len(iids))]
		names := make([]string, len(batch))
		for i, iid := range batch {
			names[i] = strconv.Itoa(iid)
		}
		var resp hierarchyResponse
		u := url.URL{Scheme: "https", Host: s.binding.Host, Path: "/api/graphql"}
		body := graphQLBody{Query: hierarchyQuery, Variables: map[string]any{"fullPath": s.binding.ProjectPath, "iids": names}}
		if _, err := s.postGraphQL(ctx, u.String(), body, &resp); err != nil {
			return ParentData{}, err
		}
		if len(resp.Errors) > 0 {
			if hierarchyUnsupported(resp) {
				return ParentData{Scan: ParentScanUnsupported}, nil
			}
			return ParentData{}, fmt.Errorf("GitLab hierarchy query failed: %s", redactTokenMaterial(resp.Errors[0].Message))
		}
		if resp.Data == nil || resp.Data.Project == nil || resp.Data.Project.WorkItems == nil {
			return ParentData{}, fmt.Errorf("GitLab hierarchy query returned no project")
		}
		if id, ok := gidNumber(resp.Data.Project.ID, "Project"); !ok || id != s.binding.ProjectID {
			return ParentData{}, fmt.Errorf("GitLab hierarchy query returned another project")
		}
		requested := map[int]bool{}
		for _, iid := range batch {
			requested[iid] = true
		}
		for _, node := range resp.Data.Project.WorkItems.Nodes {
			iid, err := strconv.Atoi(node.IID)
			if err != nil || !requested[iid] {
				return ParentData{}, fmt.Errorf("GitLab hierarchy query returned an unrequested work item")
			}
			hasWidget := false
			for _, widget := range node.Widgets {
				if widget.Type != "HIERARCHY" {
					continue
				}
				hasWidget = true
				data.Scanned[iid] = true
				if widget.Parent == nil || string(bytes.TrimSpace(*widget.Parent)) == "null" {
					continue
				}
				var parent struct {
					ID        string `json:"id"`
					Namespace *struct {
						FullPath string `json:"fullPath"`
					} `json:"namespace"`
				}
				if json.Unmarshal(*widget.Parent, &parent) != nil {
					return ParentData{}, fmt.Errorf("GitLab hierarchy parent is malformed")
				}
				id, ok := gidNumber(parent.ID, "WorkItem")
				if !ok || parent.Namespace == nil || !strings.EqualFold(parent.Namespace.FullPath, s.binding.ProjectPath) {
					data.External[iid] = true
					continue
				}
				data.ParentOf[iid] = id
			}
			if !hasWidget {
				// Types without a hierarchy widget cannot have a parent.
				data.Scanned[iid] = true
			}
		}
	}
	return data, nil
}

func hierarchyUnsupported(resp hierarchyResponse) bool {
	for _, e := range resp.Errors {
		m := e.Message
		names := strings.Contains(m, "workItems") || strings.Contains(m, "WorkItemWidgetHierarchy") || strings.Contains(m, "widgets")
		missing := strings.Contains(m, "doesn't exist") || strings.Contains(m, "does not exist") || strings.Contains(m, "Unknown type")
		if !names || !missing {
			return false
		}
	}
	return true
}

func (s *httpSession) postGraphQL(ctx context.Context, target string, body graphQLBody, out any) (http.Header, error) {
	return s.read(ctx, request{method: http.MethodPost, url: target, body: body, out: out, resource: "GitLab hierarchy"})
}
