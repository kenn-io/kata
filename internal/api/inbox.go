package api

// ListInboxRequest selects one exact recipient's open requests.
type ListInboxRequest struct {
	For       string `query:"for" required:"true" doc:"Exact recipient actor or actor/teammate"`
	ProjectID int64  `query:"project_id,omitempty" minimum:"1" doc:"Restrict to one project"`
	Limit     int    `query:"limit,omitempty" default:"20" minimum:"1" maximum:"100" doc:"Candidate page size, default 20 and maximum 100"`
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
