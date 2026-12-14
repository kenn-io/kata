package api

// LinkIssueStatusRequest attaches one existing block to a native issue.
type LinkIssueStatusRequest struct {
	ProjectID int64  `path:"project_id"`
	Provider  string `path:"provider"`
	Body      LinkIssueStatusBody
}

// LinkIssueStatusBody identifies both sides of the new link.
type LinkIssueStatusBody struct {
	IssueRef   string `json:"issue_ref" minLength:"1"`
	ExternalID string `json:"external_id" minLength:"1"`
	Actor      string `json:"actor,omitempty"`
}

// UnlinkIssueStatusRequest removes a block mapping and any outstanding intent.
type UnlinkIssueStatusRequest struct {
	ProjectID int64  `path:"project_id"`
	Provider  string `path:"provider"`
	Body      UnlinkIssueStatusBody
}

// UnlinkIssueStatusBody names the issue whose current link should be removed.
type UnlinkIssueStatusBody struct {
	IssueRef string `json:"issue_ref" minLength:"1"`
	Actor    string `json:"actor,omitempty"`
}

// IssueStatusLinkResponse reports the affected mapping.
type IssueStatusLinkResponse struct{ Body IssueStatusLinkBody }

// IssueStatusLinkBody identifies the block without exposing any block content.
type IssueStatusLinkBody struct {
	Provider   string `json:"provider"`
	IssueUID   string `json:"issue_uid"`
	IssueRef   string `json:"issue_ref"`
	SourceKey  string `json:"source_key"`
	ExternalID string `json:"external_id"`
	Result     string `json:"result"`
}
