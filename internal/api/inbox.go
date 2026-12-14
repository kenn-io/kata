package api

import (
	"strconv"

	"github.com/danielgtaylor/huma/v2"
)

// ListInboxRequest selects one exact recipient's open requests.
type ListInboxRequest struct {
	For       string `query:"for" required:"true" doc:"Exact recipient actor or actor/teammate"`
	ProjectID int64  `query:"project_id,omitempty" doc:"Restrict to one project"`
	Limit     int    `query:"limit,omitempty" doc:"Candidate page size, default 20 and maximum 100"`
	Cursor    string `query:"cursor,omitempty" doc:"Follow next_cursor even on empty pages"`
}

// InboxRequest is an open issue requesting attention.
type InboxRequest struct {
	IssueUID     string `json:"issue_uid"`
	ProjectUID   string `json:"project_uid"`
	Ref          string `json:"ref"`
	QualifiedRef string `json:"qualified_ref"`
	WebURL       string `json:"web_url,omitempty"`
	Title        string `json:"title"`
	From         string `json:"from"`
	FromAddress  string `json:"from_address"`
	Teammate     string `json:"teammate,omitempty"`
	Message      string `json:"message"`
	Re           string `json:"re,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Broadcast    bool   `json:"broadcast,omitempty,omitzero"`
}

// ListInboxResponse contains one page of requests.
type ListInboxResponse struct {
	Body struct {
		PageMetadata
		Recipient string         `json:"recipient"`
		Requests  []InboxRequest `json:"requests"`
		Oversized []string       `json:"oversized,omitempty"`
	}
}

// Resolve rejects an explicit project ID that would otherwise select all projects.
func (in *ListInboxRequest) Resolve(ctx huma.Context) []error {
	q, err := cronQueryValues(ctx)
	if err != nil {
		return []error{err}
	}
	for _, raw := range q["project_id"] {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return []error{NewError(400, "validation", "project_id must be a positive integer", "", nil)}
		}
	}
	return nil
}
