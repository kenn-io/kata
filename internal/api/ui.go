package api //nolint:revive // package name "api" is the public wire namespace.

import (
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/db"
)

// UISnapshotContractVersion identifies the browser snapshot wire contract.
const UISnapshotContractVersion = "3"

// UICapabilities describes the browser behavior authorized for this request.
type UICapabilities struct {
	Attachments           bool           `json:"attachments,omitempty,omitzero"`
	AccessAdmin           bool           `json:"access_admin,omitempty,omitzero"`
	DaemonSettings        bool           `json:"daemon_settings,omitempty,omitzero"`
	Writable              bool           `json:"writable"`
	Updates               string         `json:"updates" enum:"sse,poll"`
	ActorPolicy           string         `json:"actor_policy"`
	Account               string         `json:"account,omitempty"`
	AuthKind              string         `json:"auth_kind,omitempty" doc:"How this request authenticated; matches the instance auth kind. Never contains credentials."`
	Scope                 *TokenScopeOut `json:"scope,omitempty"`
	ExpiresAt             *time.Time     `json:"expires_at,omitempty"`
	AllowedActions        []string       `json:"allowed_actions,omitempty"`
	CloseRequiresEvidence bool           `json:"close_requires_evidence,omitempty,omitzero"`
	TokenAuditRead        bool           `json:"token_audit_read,omitempty,omitzero"`
	SearchByMeaning       bool           `json:"search_by_meaning,omitempty,omitzero" doc:"Snapshot text search also lists tasks that match by meaning, from every project on this computer."`
}

// UISnapshotRequest is the normalized route and projection intent accepted by
// GET /api/v1/ui/snapshot.
type UISnapshotRequest struct {
	ListVersion        string      `query:"list_version" doc:"Version of the list held by the browser when selecting an issue."`
	IfNoneMatch        string      `header:"If-None-Match"`
	View               string      `query:"view"`
	ProjectUID         string      `query:"project_uid"`
	Status             []string    `query:"status"`
	Owner              []string    `query:"owner"`
	Label              []string    `query:"label"`
	Relationship       []string    `query:"relationship" enum:"parent,child,blocks,blocked_by,related"`
	Text               string      `query:"text"`
	SelectedIssueUID   string      `query:"selected_issue_uid"`
	IncludeGraph       bool        `query:"include_graph"`
	IncludeHistory     bool        `query:"include_history"`
	IncludeDescendants bool        `query:"include_descendants" doc:"When true, descendants holds every issue below a collection issue through parent links, at any depth and in any project the principal can read, whatever the view and filters. Issues already in collection are left out."`
	LocalDate          string      `query:"local_date"`
	TimeZone           string      `query:"time_zone"`
	Limit              OptionalInt `query:"limit"`
	Preview            bool        `query:"preview" doc:"With limit and without closed_limit, return the newest updates first to the millisecond, breaking ties by ascending UID. Include open parent start dates on collection links."`
	ClosedLimit        OptionalInt `query:"closed_limit" doc:"When set (1-1000), collection holds every matching open issue but only this many of the most recently closed matching issues, and closed_total counts every matching closed issue. Not accepted for the today, upcoming, deadlines, and delegated views."`
}

// Resolve preserves every repeated multivalue filter. Huma's scalar-oriented
// query binding supplies the first value for slices on this adapter, while the
// browser contract uses exploded repeated parameters.
func (in *UISnapshotRequest) Resolve(ctx huma.Context) []error {
	requestURL := ctx.URL()
	query := requestURL.Query()
	in.Status = append([]string(nil), query["status"]...)
	in.Owner = append([]string(nil), query["owner"]...)
	in.Label = append([]string(nil), query["label"]...)
	in.Relationship = append([]string(nil), query["relationship"]...)
	return nil
}

// UIHistoryEvent adds display attribution to a stored event.
type UIHistoryEvent struct {
	db.Event
	AttributedTeammate string `json:"attributed_teammate,omitempty"`
	TranscriptURL      string `json:"transcript_url,omitempty"`
}

// UISelectedAuthority is the selected issue and its authoritative detail.
type UISelectedAuthority struct {
	EffectiveCloseEvent *db.Event        `json:"effective_close_event,omitempty"`
	State               string           `json:"state"`
	Issue               *db.UIIssue      `json:"issue,omitempty"`
	Comments            []CommentOut     `json:"comments"`
	Labels              []db.IssueLabel  `json:"labels"`
	Links               []db.UILink      `json:"links"`
	Recurrences         []db.Recurrence  `json:"recurrences"`
	History             []UIHistoryEvent `json:"history"`
}

// UIGraph is the optional relationship projection for the selected intent.
type UIGraph struct {
	Issues         []db.UIIssue              `json:"issues"`
	Links          []db.UILink               `json:"links"`
	Edges          []db.UIGraphEdge          `json:"edges"`
	UnresolvedRefs []db.UIGraphUnresolvedRef `json:"unresolved_refs"`
}

// UIDescendants is the optional subtree projection below the collection.
type UIDescendants struct {
	Issues []db.UIIssue `json:"issues" doc:"Every readable descendant of a collection issue that is not itself in collection, whatever its status. An issue the principal cannot read hides its own descendants too."`
	Links  []db.UILink  `json:"links" doc:"The parent link of each issue in issues: from_issue_uid is the descendant and to_issue_uid its parent, in collection or in issues."`
}

// UIProject is the browser catalog shape. Scoped callers receive Project with
// only its identity fields and no project-wide statistics.
type UIProject struct {
	Project ProjectOut       `json:"project"`
	Stats   *db.ProjectStats `json:"stats,omitempty"`
}

// UISnapshotResponseBody is the coherent browser read envelope.
type UISnapshotResponseBody struct {
	ListVersion     string               `json:"list_version,omitempty" doc:"Opaque validator for this list across issue selections."`
	ListReused      bool                 `json:"list_reused,omitempty" doc:"When true, catalog, collection, and collection_links are empty arrays. Keep those fields from the matching list."`
	ContractVersion string               `json:"contract_version"`
	Cursor          int64                `json:"cursor"`
	Capabilities    UICapabilities       `json:"capabilities"`
	Origin          string               `json:"origin"`
	OriginStable    bool                 `json:"origin_stable"`
	Catalog         []UIProject          `json:"catalog"`
	Collection      []db.UIIssue         `json:"collection"`
	ClosedTotal     *int                 `json:"closed_total,omitempty" doc:"Number of matching closed issues, present only when closed_limit is set."`
	CollectionLinks []db.UILink          `json:"collection_links" doc:"Every link between two issues the principal can read (non-deleted issues in non-archived projects) that has at least one endpoint in collection, regardless of the collection's view, project_uid, status, owner, label, relationship, text, local_date, time_zone, or limit parameters. Count parent links whose to_issue_uid is a collection issue to get its children: from_status gives each child's status, and the open and total counts equal child_counts from GET /api/v1/issues for the same principal at the same cursor (an absent child_counts means zero)."`
	Selected        *UISelectedAuthority `json:"selected,omitempty"`
	Graph           *UIGraph             `json:"graph,omitempty"`
	Descendants     *UIDescendants       `json:"descendants,omitempty" doc:"Present only when include_descendants is true."`
}

// UISnapshotResponse supports either a coherent 200 body or an empty 304.
type UISnapshotResponse struct {
	Status int
	ETag   string `header:"ETag"`
	Body   UISnapshotResponseBody
}

// UIReferencesRequest bounds browser typeahead and catalog choices.
type UIReferencesRequest struct {
	IfNoneMatch string      `header:"If-None-Match"`
	Query       string      `query:"q"`
	Status      string      `query:"status,omitempty" enum:"open,closed" doc:"Issue status; omit to search open and closed issues"`
	ProjectUID  string      `query:"project_uid"`
	IssueUID    []string    `query:"issue_uid"`
	Limit       OptionalInt `query:"limit"`
}

// Resolve preserves repeated issue identifiers and rejects an empty status.
func (in *UIReferencesRequest) Resolve(ctx huma.Context) []error {
	requestURL := ctx.URL()
	query := requestURL.Query()
	in.IssueUID = append([]string(nil), query["issue_uid"]...)
	return validateIssueStatusQuery(query)
}

// UIReferencesResponseBody contains bounded, coherent reference choices.
type UIReferencesResponseBody struct {
	ContractVersion string                `json:"contract_version"`
	Cursor          int64                 `json:"cursor"`
	Capabilities    UICapabilities        `json:"capabilities"`
	Origin          string                `json:"origin"`
	OriginStable    bool                  `json:"origin_stable"`
	Projects        []ProjectOut          `json:"projects"`
	Issues          []db.UIIssueReference `json:"issues"`
	Owners          []string              `json:"owners"`
	Labels          []string              `json:"labels"`
}

// UIReferencesResponse is the bounded reference response and validator.
type UIReferencesResponse struct {
	Status int
	ETag   string `header:"ETag"`
	Body   UIReferencesResponseBody
}

// UIIssueReferenceRequest resolves one active issue for browser routing
// without exposing the issue-detail projection.
type UIIssueReferenceRequest struct {
	ProjectID int64  `query:"project_id"`
	Project   string `query:"project"`
	Ref       string `query:"ref" required:"true"`
}

// UIIssueReferenceResponse contains only the canonical route identity.
type UIIssueReferenceResponse struct {
	Body struct {
		ScopeProjectUID string `json:"scope_project_uid,omitempty"`
		Issue           struct {
			UID        string `json:"uid"`
			ProjectUID string `json:"project_uid"`
		} `json:"issue"`
	}
}

// UIFoldersRequest selects a local directory for the browser folder picker.
type UIFoldersRequest struct {
	Path string `query:"path"`
}

// UIFolder describes a child directory.
type UIFolder struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// UIFoldersResponse lists a directory and its immediate child directories.
type UIFoldersResponse struct {
	Body struct {
		Path    string     `json:"path"`
		Parent  string     `json:"parent,omitempty"`
		Folders []UIFolder `json:"folders"`
	}
}
