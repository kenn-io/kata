package tuiclient

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
)

// Issue is a strict subset of the daemon's wire shape. Labels rides on
// list-row decode (the daemon embeds them per row) and on a manual
// copy from showIssue's body.labels for detail open; the omitempty tag
// keeps absence on a show response from blanking a previously-populated
// slice. The deleted bool is derived from DeletedAt being non-nil.
//
// UID is the canonical reference; ShortID is the per-project display
// snapshot (4+ chars of the ULID suffix, per spec §4); QualifiedID is
// the human-facing "<project>#<short_id>" form populated on list rows
// (api.IssueOut.QualifiedID).
type Issue struct {
	db.AttributionView
	ID                  int64         `json:"id"`
	UID                 string        `json:"uid,omitempty"`
	ProjectID           int64         `json:"project_id"`
	ProjectUID          string        `json:"project_uid,omitempty"`
	ShortID             string        `json:"short_id"`
	QualifiedID         string        `json:"qualified_id,omitempty"`
	Title               string        `json:"title"`
	Body                string        `json:"body"`
	BodyOmitted         bool          `json:"-"`
	Status              string        `json:"status"`
	ClosedReason        *string       `json:"closed_reason,omitempty"`
	Owner               *string       `json:"owner,omitempty"`
	AssignmentExpiresOn *time.Time    `json:"assignment_expires_on,omitempty"`
	Author              string        `json:"author"`
	CreatedAt           time.Time     `json:"created_at"`
	UpdatedAt           time.Time     `json:"updated_at"`
	ClosedAt            *time.Time    `json:"closed_at,omitempty"`
	DeletedAt           *time.Time    `json:"deleted_at,omitempty"`
	Labels              []string      `json:"labels,omitempty"`
	Parent              *LinkPeer     `json:"parent,omitempty"`
	ChildCounts         *ChildCounts  `json:"child_counts,omitempty"`
	Blocks              []LinkPeer    `json:"blocks,omitempty"`
	BlockedBy           []LinkPeer    `json:"blocked_by,omitempty"`
	Related             []LinkPeer    `json:"related,omitempty"`
	Priority            *int64        `json:"priority,omitempty"`
	Revision            int64         `json:"revision"`
	ContentRevision     int64         `json:"content_revision"`
	RecurrenceID        *int64        `json:"recurrence_id,omitempty"`
	Metadata            IssueMetadata `json:"metadata,omitzero"`
	// Resolved YYYY-MM-DD planning dates from the daemon.
	ScheduledOnDate string `json:"scheduled_on_date,omitempty"`
	DeadlineOnDate  string `json:"deadline_on_date,omitempty"`
}

// IssueMetadata keeps the two planning-date keys, the timezone, the work
// attention pair and the attachment references of an issue's metadata as the
// daemon stores them. Other keys are not read by the TUI.
type IssueMetadata struct {
	ScheduledOn      jsontext.Value `json:"scheduled_on,omitzero"`
	DeadlineOn       jsontext.Value `json:"deadline_on,omitzero"`
	Timezone         jsontext.Value `json:"timezone,omitzero"`
	WorkAttention    jsontext.Value `json:"work.attention,omitzero"`
	WorkAttentionMsg jsontext.Value `json:"work.attention_msg,omitzero"`
	// Attachments holds the raw "attachment.<id>" members, keyed by the
	// full key, and nothing else from the unknown members.
	Attachments map[string]jsontext.Value `json:"-"`
}

// UnmarshalJSON keeps the known keys and only the attachment references
// among the rest, so list rows do not carry every metadata key.
func (m *IssueMetadata) UnmarshalJSON(data []byte) error {
	var members map[string]jsontext.Value
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	*m = IssueMetadata{
		ScheduledOn: members["scheduled_on"], DeadlineOn: members["deadline_on"], Timezone: members["timezone"],
		WorkAttention: members["work.attention"], WorkAttentionMsg: members["work.attention_msg"],
	}
	for key, value := range members {
		if strings.HasPrefix(key, metadata.AttachmentPrefix) {
			if m.Attachments == nil {
				m.Attachments = map[string]jsontext.Value{}
			}
			m.Attachments[key] = value
		}
	}
	return nil
}

// CloseAttachment is one valid attachment reference. id is the reference's
// metadata key suffix, which the close action accepts as attachment_id.
type CloseAttachment struct {
	ID  string
	Ref metadata.Attachment
}

// label names the file as the CLI does, "report.pdf · 2048 bytes".
func (a CloseAttachment) Label() string {
	return fmt.Sprintf("%s · %d bytes", a.Ref.Name, a.Ref.Size)
}

// AttachmentRefs maps the issue's valid attachment references by ID. Invalid
// references are skipped, as the CLI does when it resolves attachment IDs.
// The map is never nil, so an issue without references reads as "none".
func (i Issue) AttachmentRefs() map[string]metadata.Attachment {
	out := map[string]metadata.Attachment{}
	for key, raw := range i.Metadata.Attachments {
		if id, ref, ok := validAttachmentRef(key, raw); ok {
			out[id] = ref
		}
	}
	return out
}

// validAttachmentRef is the one rule for a usable attachment reference: a
// decodable value under a key that carries an ID.
func validAttachmentRef(key string, raw jsontext.Value) (string, metadata.Attachment, bool) {
	id := strings.TrimPrefix(key, metadata.AttachmentPrefix)
	ref, ok := metadata.Valid(raw)
	return id, ref, ok && id != ""
}

// HasAttachments reports whether any reference is usable, stopping at the first
// instead of building the whole map.
func (i Issue) HasAttachments() bool {
	for key, raw := range i.Metadata.Attachments {
		if _, _, ok := validAttachmentRef(key, raw); ok {
			return true
		}
	}
	return false
}

// attachments lists the valid references by ID.
func (i Issue) Attachments() []CloseAttachment {
	var out []CloseAttachment
	for id, ref := range i.AttachmentRefs() {
		out = append(out, CloseAttachment{ID: id, Ref: ref})
	}
	slices.SortFunc(out, func(a, b CloseAttachment) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// ScheduledOn is the raw stored value, "" when absent.
func (i Issue) ScheduledOn() string { return rawString(i.Metadata.ScheduledOn) }

// DeadlineOn is the raw stored value, "" when absent.
func (i Issue) DeadlineOn() string { return rawString(i.Metadata.DeadlineOn) }

// Timezone is the raw stored value, "" when absent.
func (i Issue) Timezone() string { return rawString(i.Metadata.Timezone) }

// The work.attention levels the TUI shows, in the issue list, the issue
// detail and the Attention view. internal/cli/setupcmd keeps its own copy.
const (
	workAttentionOK         = "ok"
	WorkAttentionStuck      = "stuck"
	WorkAttentionNeedsHuman = "needs-human"
)

// knownWorkAttention returns level when it is one of the documented
// work.attention levels and "" otherwise, so third-party values show nothing.
func knownWorkAttention(level string) string {
	switch level {
	case workAttentionOK, WorkAttentionStuck, WorkAttentionNeedsHuman:
		return level
	default:
		return ""
	}
}

// WorkAttention returns the agent-set work.attention level and its message.
// Closed and deleted issues, and values outside ok, stuck and needs-human,
// report no level: work.* is meaningful only while an issue is open.
func (i Issue) WorkAttention() (level, msg string) {
	if i.Status == "closed" || i.DeletedAt != nil {
		return "", ""
	}
	if level = knownWorkAttention(rawString(i.Metadata.WorkAttention)); level == "" {
		return "", ""
	}
	return level, rawString(i.Metadata.WorkAttentionMsg)
}

// MarksRowForAttention decides the list-row marker: only stuck and needs-human
// get one; ok shows in the detail line alone.
func (i Issue) MarksRowForAttention() bool {
	level, _ := i.WorkAttention()
	return level == WorkAttentionStuck || level == WorkAttentionNeedsHuman
}

func rawString(v jsontext.Value) string {
	var s string
	if len(v) == 0 || json.Unmarshal(v, &s) != nil {
		return ""
	}
	return s
}

// LinkPeer mirrors api.LinkPeer: UID, short_id, project, and qualified_id
// for one end of a link. Project and QualifiedID are always populated
// (0.2.0) — links may span projects.
type LinkPeer struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	Project     string `json:"project"`
	QualifiedID string `json:"qualified_id"`
}

// ChildCounts is the direct-child aggregate attached to queue/detail rows.
type ChildCounts struct {
	Open  int `json:"open"`
	Total int `json:"total"`
}

// IssueRef is the compact parent issue projection on detail responses.
// Mirrors api.IssueRef: UID is canonical, ShortID and QualifiedID are
// display projections rendered at the API boundary.
type IssueRef struct {
	UID         string `json:"uid"`
	ShortID     string `json:"short_id"`
	QualifiedID string `json:"qualified_id"`
	Title       string `json:"title"`
	Status      string `json:"status"`
}

// ListFilter is the union of filters used by list views. Limit is sent
// on the wire for capped working-set fetches. Status/Owner/Author/
// Labels/Search are applied client-side after the daemon returns results.
//
// IncludeDeleted is deliberately absent: the daemon's list endpoint
// hard-codes deleted_at IS NULL (internal/db/queries.go::ListIssues) and
// has no include_deleted query param, so a client-side flag would
// promise something the wire cannot deliver. Re-introducing it requires
// daemon work and is deferred to a future task.
type ListFilter struct {
	Status, Owner, Author, Search string
	// Date is "" (off), dateToday, or dateScheduled; see matchesDate.
	Date string
	// Day is the calendar day the Date filter evaluates against. It is
	// stamped when the filter is committed and on each fetch, so rows do
	// not change membership between fetches when midnight passes.
	Day    string
	Labels []string
	Limit  int
}

// SearchQuery is one ranked search of a project: the text to rank for and the
// most hits to return.
type SearchQuery struct {
	Query string
	Limit int
}

// SearchAnswer is the daemon's ranked answer: Issues in its order and the Mode
// it actually ran ("lexical", "hybrid", ...).
type SearchAnswer struct {
	Issues []Issue
	Mode   string
}

// CreateInitialLinkBody requests a link created atomically with a new
// issue. ToRef is a short_id, qualified short_id ("kata#abc4"), or a
// 26-char ULID; the daemon resolves it to the target issue at request
// time.
//
// Incoming reverses direction for type=blocks: when true, the new issue
// is the link's "to" side (i.e. the new issue is BLOCKED BY the named
// target — the `kata create --blocked-by N` shape). Default (false)
// leaves the new issue as the link's "from" side (`--blocks N`).
// Rejected by the daemon for type=parent (no inverse parent direction
// is exposed) and meaningless for type=related (which is symmetric).
type CreateInitialLinkBody struct {
	Type     string `json:"type"`
	ToRef    string `json:"to_ref"`
	Incoming bool   `json:"incoming,omitempty"`
}

// CreateIssueBody is the input to CreateIssue. IdempotencyKey rides the
// Idempotency-Key header per spec §4.4 instead of the JSON body.
//
// Owner and Labels are populated by the new-issue form (Plan 8 commit 4)
// when the user fills in the optional fields; they are omitted from the
// payload when zero so an inline-row commit does not promise the daemon
// fields it has no value for.
type CreateIssueBody struct {
	Title          string                  `json:"title"`
	Body           string                  `json:"body,omitempty"`
	Actor          string                  `json:"actor"`
	Owner          *string                 `json:"owner,omitempty"`
	Labels         []string                `json:"labels,omitempty"`
	Links          []CreateInitialLinkBody `json:"links,omitempty"`
	ForceNew       bool                    `json:"force_new,omitempty"`
	IdempotencyKey string                  `json:"-"`
}

// LinkBody describes a link to add. ToRef accepts any shape the daemon's
// resolver understands (short_id, qualified, or 26-char ULID).
type LinkBody struct {
	Type  string `json:"type"`
	ToRef string `json:"to_ref"`
	// Replace swaps an existing parent (type=parent only).
	Replace bool `json:"replace,omitempty"`
	// Incoming points the link from ToRef to the issue, so ToRef blocks it
	// (type=blocks only).
	Incoming bool `json:"-"`
	// IfMatchRevision refuses the write if the issue has since changed.
	IfMatchRevision int64 `json:"-"`
}

// MutationResp mirrors the §4.5 mutation envelope.
type MutationResp struct {
	Issue   *Issue         `json:"issue"`
	Link    *LinkEntry     `json:"link,omitempty"`
	Event   *EventEnvelope `json:"event,omitempty"`
	Changed bool           `json:"changed"`
	Reused  bool           `json:"reused,omitempty"`
	// Issues lists every issue a move (or its dry run) covers, the moved
	// issue first. NewShortID is the moved issue's id in its new project.
	Issues     []Issue  `json:"issues,omitempty"`
	NewShortID string   `json:"new_short_id,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	// Revision is the issue revision the daemon reported in its ETag.
	Revision int64 `json:"-"`
	// Undo is for the caller that wraps the client. The client never sets it.
	Undo any `json:"-"`
}

// MoveInput is one move request. A DryRun validates and previews without
// writing. IfMatchRevision guards the move on the revision the preview read;
// zero sends no If-Match header.
type MoveInput struct {
	Actor           string
	ToProjectUID    string
	DryRun          bool
	IfMatchRevision int64
}

// EventEnvelope is the minimal event projection embedded in mutation
// responses. The richer poll/SSE shape uses EventLogEntry.
type EventEnvelope struct {
	ID              int64     `json:"id"`
	Type            string    `json:"type"`
	ProjectUID      string    `json:"project_uid,omitempty"`
	IssueUID        string    `json:"issue_uid,omitempty"`
	IssueShortID    *string   `json:"issue_short_id,omitempty"`
	RelatedIssueUID string    `json:"related_issue_uid,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// ResolveResp is the body of POST /projects/resolve.
type ResolveResp struct {
	Project struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		// UID seeds projectUIDByID at boot so the enroll flow's rejoin
		// detection works before the async project-list fetch lands.
		UID string `json:"uid"`
	} `json:"project"`
	WorkspaceRoot string `json:"workspace_root"`
}

// ProjectSummary is one row of GET /projects.
type ProjectSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// UID is the project's durable identity. Federated replicas share it with
	// their hub project, which is how the enroll flow recognizes a rejoin.
	UID      string `json:"uid,omitempty"`
	Metadata struct {
		Role jsontext.Value `json:"role"`
		Area jsontext.Value `json:"area"`
	} `json:"metadata"`
}

// InstanceInfo is the daemon instance identity returned by /api/v1/instance.
type InstanceInfo struct {
	InstanceUID   string   `json:"instance_uid"`
	Version       string   `json:"version"`
	SchemaVersion int64    `json:"schema_version"`
	Auth          AuthInfo `json:"auth"`
	// WebUICapabilities is what this daemon instance offers, the same for
	// every caller. The TUI reads Attachments to decide whether to show the
	// Attachments section.
	WebUICapabilities api.UICapabilities `json:"web_ui_capabilities"`
}

// AuthInfo is redacted request-auth metadata returned by the daemon.
type AuthInfo = api.AuthInfoOut

// TokenInfo is the daemon's redacted credential-audit projection.
type TokenInfo = api.TokenOut

// TokenScopeInfo is the immutable redacted scope attached to a credential.
type TokenScopeInfo = api.TokenScopeOut

// CloseInput is the evidence-bearing done-close payload collected by the TUI.
type CloseInput struct {
	Actor    string
	Reason   string
	Message  string
	Evidence []api.Evidence
}

// FederationStatusBody is the daemon federation status response.
type FederationStatusBody = api.FederationStatusBody

// FederationProjectStatus is one project row from the federation status API.
type FederationProjectStatus = api.FederationProjectStatus

// FederationEnrollment is the hub-created temporary enrollment token response.
type FederationEnrollment = api.FederationEnrollmentOut

// ProjectFederationMetadata is hub metadata needed to join a spoke replica.
type ProjectFederationMetadata = api.ProjectFederationBody

// FederationReplicaResult is the spoke join/adoption result response.
type FederationReplicaResult = api.CreateFederationReplicaResponseBody

// LeaveFederationReplicaResult is the spoke leave (detach/archive) response.
type LeaveFederationReplicaResult = api.LeaveFederationReplicaResultBody

// LeaveFederationReplicaInput is the spoke leave request body.
type LeaveFederationReplicaInput struct {
	Disposition string `json:"disposition,omitempty"` // "detach" | "archive"
	Force       bool   `json:"force,omitempty"`
	Actor       string `json:"actor,omitempty"`
	// Preflight validates (archive eligibility, spoke role) without mutating,
	// so the archive's open-issue refusal can surface BEFORE the hub revoke.
	Preflight bool `json:"preflight,omitempty"`
}

// CreateFederationReplicaInput is the spoke join/adoption request body.
type CreateFederationReplicaInput struct {
	HubURL                 string `json:"hub_url"`
	Certificate            string `json:"certificate,omitempty"`
	HubProjectID           int64  `json:"hub_project_id"`
	HubProjectUID          string `json:"hub_project_uid"`
	ProjectName            string `json:"project_name"`
	ReplayHorizonEventID   int64  `json:"replay_horizon_event_id"`
	BaselineThroughEventID int64  `json:"baseline_through_event_id,omitempty"`
	Token                  string `json:"token,omitempty"`
	Capabilities           string `json:"capabilities,omitempty"`
	Actor                  string `json:"actor,omitempty"`
	AllowInsecure          bool   `json:"allow_insecure,omitempty"`
	PushEnabled            bool   `json:"push_enabled,omitempty"`
	AdoptExisting          bool   `json:"adopt_existing,omitempty"`
}

// CreateFederationEnrollmentInput is the hub enrollment creation request body.
type CreateFederationEnrollmentInput struct {
	SpokeInstanceUID             string `json:"spoke_instance_uid"`
	SpokeName                    string `json:"spoke_name,omitempty"`
	ProjectID                    *int64 `json:"project_id"`
	Capabilities                 string `json:"capabilities"`
	Token                        string `json:"token,omitempty"`
	Actor                        string `json:"actor,omitempty"`
	AllowAdoptionSnapshotAuthors bool   `json:"allow_adoption_snapshot_authors,omitempty"`
}

// ProjectStatsSummary is the per-project aggregate carried by
// /api/v1/projects?include=stats. LastEventAt is nil for a project with
// zero events. Spec §7.2.
type ProjectStatsSummary struct {
	Open        int        `json:"open"`
	Closed      int        `json:"closed"`
	LastEventAt *time.Time `json:"last_event_at"`
}

// ProjectSummaryWithStats extends ProjectSummary with the stats triple.
// The boot project-name cache uses ProjectSummary; viewProjects uses
// this shape.
type ProjectSummaryWithStats struct {
	ProjectSummary
	Stats *ProjectStatsSummary `json:"stats,omitempty"`
}

// CommentEntry is the per-comment projection rendered in the comments tab.
type CommentEntry struct {
	Depth              int           `json:"-"`
	Leaves             []CommentLeaf `json:"-"`
	AttributedTeammate *string       `json:"attributed_teammate,omitempty"`
	db.AttributionView
	UID                string            `json:"uid"`
	Handle             string            `json:"handle"`
	EditedAt           *time.Time        `json:"edited_at,omitempty"`
	Reply              *commentref.Link  `json:"reply,omitempty"`
	Backlinks          []commentref.Link `json:"backlinks,omitempty"`
	BacklinksTruncated bool              `json:"backlinks_truncated,omitempty"`
	ID                 int64             `json:"id"`
	Author             string            `json:"author"`
	Teammate           string            `json:"teammate,omitempty"`
	Body               string            `json:"body"`
	CreatedAt          time.Time         `json:"created_at"`
}

// EventLogEntry is the per-event projection used by the events tab.
// IssueShortID is the project-scoped display ref for the subject issue;
// IssueUID is the canonical reference and survives short_id cutovers.
type EventLogEntry struct {
	AttributedTeammate  string         `json:"attributed_teammate,omitempty"`
	ID                  int64          `json:"event_id"`
	UID                 string         `json:"event_uid,omitempty"`
	Type                string         `json:"type"`
	Actor               string         `json:"actor"`
	ProjectUID          string         `json:"project_uid,omitempty"`
	IssueUID            string         `json:"issue_uid,omitempty"`
	IssueShortID        *string        `json:"issue_short_id,omitempty"`
	RelatedIssueUID     string         `json:"related_issue_uid,omitempty"`
	RelatedIssueShortID *string        `json:"related_issue_short_id,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	Payload             map[string]any `json:"payload,omitempty"`
}

// LinkEntry mirrors api.LinkOut: each endpoint is a LinkPeer (UID +
// short_id) so the TUI can correlate either by canonical ID or by
// display snapshot.
type LinkEntry struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	From      LinkPeer  `json:"from"`
	To        LinkPeer  `json:"to"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// APIError is the structured form of the §4.6 error envelope.
type APIError struct {
	Method, Path string
	Status       int
	Code         string
	Message      string
	Hint         string
	Data         jsontext.Value
}

// Error returns "code: message[: hint: ...]" when the daemon supplied a
// structured envelope. When Code and Message are both empty (a 404 with
// no body, a 502 from a proxy, etc.) it falls back to a method+path+status
// summary so toasts stay actionable.
func (e *APIError) Error() string {
	if e.Code == "" && e.Message == "" {
		return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.Status)
	}
	parts := []string{e.Code, e.Message}
	if e.Hint != "" {
		parts = append(parts, "hint: "+e.Hint)
	}
	return strings.Join(parts, ": ")
}

// ShowIssueBody mirrors the daemon's GET /issues/{ref} envelope.
// The daemon ships labels as a sibling slice (one IssueLabel per row);
// showIssueLabel keeps decode tight to the fields the TUI needs.
type ShowIssueBody struct {
	Issue    Issue              `json:"issue"`
	Comments []CommentEntry     `json:"comments"`
	Links    []LinkEntry        `json:"links"`
	Labels   []showIssueLabel   `json:"labels"`
	Parent   *IssueRef          `json:"parent,omitempty"`
	Children []Issue            `json:"children,omitempty"`
	Lease    *api.IssueClaimOut `json:"lease,omitempty"`
	Claim    *api.IssueClaimOut `json:"claim,omitempty"`
}

// IssueDetail is the hydrated detail payload used by the TUI detail view.
type IssueDetail struct {
	Issue    *Issue
	Comments []CommentEntry
	Parent   *IssueRef
	Children []Issue
	Lease    *api.IssueClaimOut
	// Recurrence is nil when absent or unreadable; RecurrenceErr distinguishes them.
	Recurrence    *recurrenceclient.View
	RecurrenceErr error
}

// showIssueLabel is the per-label projection from showIssue's labels
// slice. The wire shape is db.IssueLabel (issue_id, label, author,
// created_at) — only label is used for rendering.
type showIssueLabel struct {
	Label string `json:"label"`
}

// DatesInput is one dates save: the keys to write and the revision the form
// read. A nil value clears its key.
type DatesInput struct {
	Actor           string
	IfMatchRevision int64
	Set             map[string]*string
}

// LabelCount mirrors the daemon's LabelsListResponse.Body.Labels wire
// shape (db.LabelCount). Local definition keeps the TUI free of an
// internal/db import — the package boundary stays at the wire layer.
type LabelCount struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// CommentLeaf is a reply that is not among this issue's own comments.
type CommentLeaf struct {
	Link  commentref.Link
	Depth int
}
