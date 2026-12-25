// Package brief builds the one-hop context shared by the CLI and MCP.
package brief

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/commentref"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// Strings decodes a reading-list value, accepting an absent or null value.
func Strings(key string, raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var values []*string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
	var result []string
	for _, value := range values {
		if value == nil {
			return nil, fmt.Errorf("%s must be an array of strings", key)
		}
		result = append(result, *value)
	}
	return result, nil
}

// Context supplements show. Findings refer to the original comments by UID.
type Context struct {
	Issues   []Issue  `json:"issues,omitempty"`
	Findings []string `json:"findings,omitempty"`
	Paths    []Path   `json:"paths,omitempty"`
	URLs     []string `json:"urls,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Guidance string   `json:"guidance"`
}

// LoadReadingList records malformed entries independently and returns paths for local resolution.
func (c *Context) LoadReadingList(read func(string) ([]string, error)) []string {
	values := func(key string) []string {
		items, err := read(key)
		if err != nil {
			c.Warnings = append(c.Warnings, err.Error())
			return nil
		}
		return items
	}
	paths := values("context.paths")
	c.URLs = values("context.urls")
	return paths
}

// Issue is a one-hop relationship included in a brief.
type Issue struct {
	Kind   string  `json:"kind"`
	Ref    string  `json:"ref"`
	Title  string  `json:"title,omitempty"`
	Status string  `json:"status"`
	Owner  *string `json:"owner,omitempty"`
	Body   string  `json:"body,omitempty"`
}

// Path is a reading-list path and its optional local existence.
type Path struct {
	Path   string `json:"path"`
	Exists *bool  `json:"exists,omitempty"`
}

// New returns a context with CLI handoff guidance.
func New() Context {
	return Context{Guidance: agentguide.HandoffRules + "\n" + agentguide.CloseRules}
}

// IncludesLinkKind reports whether a brief includes the peer of a link kind.
func IncludesLinkKind(kind string) bool {
	return kind == "parent" || kind == "blocked-by" || kind == "related"
}

// AddLink follows immutable UIDs so same-suffix issues in other projects
// cannot be mistaken for one another. A preloaded graph node is reused.
func (c *Context) AddLink(ctx context.Context, client *kataclient.Client, kind, ref, uid string, peer *generated.ReachableGraphNode) error {
	if !IncludesLinkKind(kind) {
		return nil
	}
	item := Issue{Kind: kind, Ref: ref, Status: "unavailable"}
	set := func(title, status string, owner *string, body string) {
		item.Title, item.Status, item.Owner = title, status, owner
		if kind == "parent" {
			item.Body = body
		}
	}
	if peer != nil {
		set(peer.Title, peer.Status, peer.Owner, peer.Body)
	} else {
		response, err := client.ShowIssueByUID(ctx, &generated.ShowIssueByUIDRequestOptions{PathParams: &generated.ShowIssueByUIDPath{UID: uid}})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
		} else {
			issue := response.Issue
			set(issue.Title, issue.Status, issue.Owner, issue.Body)
		}
	}
	c.Issues = append(c.Issues, item)
	return nil
}

// AddComment adds root comments without a typed response to the reading queue.
func (b *Context) AddComment(uid string, reply *commentref.Link, backlinks []commentref.Link) {
	if reply != nil {
		return
	}
	for _, link := range backlinks {
		switch link.Kind {
		case "confirm", "refute", "supersede":
			return
		}
	}
	b.Findings = append(b.Findings, uid)
}
