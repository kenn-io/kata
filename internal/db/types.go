package db

import (
	"encoding/json/jsontext"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kata/internal/metadata"
)

// JSONBlob is the storage type for TEXT columns that hold a JSON object,
// such as metadata fields. Underlying string lets the
// database/sql driver scan TEXT into it directly with no `(*[]byte)(&…)`
// cast and lets handlers pass it back into INSERT/UPDATE as a regular
// string parameter. Custom MarshalJSON / UnmarshalJSON make it round-trip
// on the wire as the raw JSON value rather than as a JSON-encoded string:
// {"area":"Personal"} instead of "{\"area\":\"Personal\"}".
//
// The empty value marshals as JSON null so a struct missing a default
// doesn't produce invalid JSON. CHECK constraints in the schema
// (json_valid + json_type) enforce that any persisted value is the
// expected shape — this type intentionally trusts those constraints and
// does no shape validation on marshal.
type JSONBlob string

// MarshalJSON emits the stored JSON object bytes verbatim, per schema.
// Empty JSONBlob marshals as JSON null.
func (j JSONBlob) MarshalJSON() ([]byte, error) {
	if j == "" {
		return []byte("null"), nil
	}
	return []byte(j), nil
}

// UnmarshalJSON copies the raw input bytes verbatim. JSON null is stored
// as the empty string so a round-trip through unmarshal/marshal produces
// the same value.
func (j *JSONBlob) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*j = ""
		return nil
	}
	*j = JSONBlob(b)
	return nil
}

// Schema implements huma.SchemaProvider so the published OpenAPI document
// describes this field with its true wire shape. Reflection would otherwise
// publish `type: string` — JSONBlob's underlying type — which lies about
// every metadata field on the wire. additionalProperties stays explicitly
// true rather than unset: the code-generator document flavor clears it where
// it must (see openAPIClientDocument in internal/daemon/openapi.go).
func (JSONBlob) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{
		Type:                 huma.TypeObject,
		AdditionalProperties: true,
	}
}

// JSONStringArray is the storage type for TEXT columns that hold a JSON array
// of strings — today only recurrences.template_labels. It is byte-for-byte the
// same storage and wire behavior as JSONBlob; the two types exist separately so
// each can publish its own OpenAPI shape instead of the shape being guessed
// from a JSON property name in another package. As with JSONBlob, the schema's
// json_type CHECK constraint is the authority on the persisted shape and this
// type does no shape validation on marshal.
type JSONStringArray string

// MarshalJSON emits the stored bytes verbatim (a JSON array of strings, per
// schema). The empty JSONStringArray marshals as JSON null.
func (j JSONStringArray) MarshalJSON() ([]byte, error) {
	if j == "" {
		return []byte("null"), nil
	}
	return []byte(j), nil
}

// UnmarshalJSON copies the raw input bytes verbatim. JSON null is stored as
// the empty string so a round-trip through unmarshal/marshal is idempotent.
func (j *JSONStringArray) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*j = ""
		return nil
	}
	*j = JSONStringArray(b)
	return nil
}

// Schema implements huma.SchemaProvider. See JSONBlob.Schema: reflection would
// publish `type: string` for this string-backed storage type.
func (JSONStringArray) Schema(huma.Registry) *huma.Schema {
	return &huma.Schema{
		Type:  huma.TypeArray,
		Items: &huma.Schema{Type: huma.TypeString},
	}
}

// Project mirrors a row in projects. DeletedAt is set when the project has
// been archived via kata projects remove (#24); the row stays in the table so
// events/issues keep referring to a valid FK target, but read paths filter it
// out. Name is the user-facing unique project key.
type Project struct {
	ID        int64      `json:"id"`
	UID       string     `json:"uid"`
	Name      string     `json:"name"`
	Metadata  JSONBlob   `json:"metadata"`
	Revision  int64      `json:"revision"`
	CreatedAt time.Time  `json:"created_at"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// ProjectStats is the per-project aggregate returned by BatchProjectStats.
// Used by GET /api/v1/projects?include=stats. LastEventAt is the created_at
// of the project's newest recorded event (highest id), or nil for zero events.
type ProjectStats struct {
	Open        int
	Closed      int
	LastEventAt *time.Time
}

// FederationRole describes this daemon's relationship to a federated project.
type FederationRole string

const (
	// FederationRoleHub marks a local project as the federation source.
	FederationRoleHub FederationRole = "hub"
	// FederationRoleSpoke marks a local project as a read-only hub replica.
	FederationRoleSpoke FederationRole = "spoke"
)

// FederationBinding mirrors federation_bindings. HubURL and HubProjectID are
// meaningful for spoke bindings; hub bindings keep the local project identity
// and replay horizon.
type FederationBinding struct {
	RelayConfig          *RelayBindingConfig
	ProjectID            int64
	Role                 FederationRole
	HubURL               string
	HubProjectID         int64
	HubProjectUID        string
	ReplayHorizonEventID int64
	ReplayGeneration     int64 `json:"-"`
	PullCursorEventID    int64
	PushEnabled          bool
	PushCursorEventID    int64
	Actor                string
	// AllowInsecure records the join-time plaintext-HTTP transport opt-in on
	// the binding itself so leave can rebuild the hub client even when the
	// credential file (the only other holder of the flag) is gone.
	AllowInsecure bool
	Enabled       bool
	CreatedAt     time.Time
	UpdatedAt     time.Time
	LastSyncAt    *time.Time
}

// IsDirectSpoke reports whether the binding is a spoke without a relay.
func (b FederationBinding) IsDirectSpoke() bool {
	return b.Role == FederationRoleSpoke && b.RelayConfig == nil
}

// RebindFederationBindingParams conditionally moves one spoke binding to a
// replacement endpoint without changing its hub identity or sync state.
type RebindFederationBindingParams struct {
	ProjectID             int64
	ExpectedHubURL        string
	ExpectedAllowInsecure bool
	HubProjectID          int64
	HubProjectUID         string
	TargetHubURL          string
}

// FederationQuarantineDirection identifies which federation stream is blocked.
type FederationQuarantineDirection string

const (
	// FederationQuarantineDirectionPush blocks outgoing spoke-to-hub batches.
	FederationQuarantineDirectionPush FederationQuarantineDirection = "push"
	// FederationQuarantineDirectionPull blocks incoming hub-to-spoke batches.
	FederationQuarantineDirectionPull FederationQuarantineDirection = "pull"
)

// FederationQuarantine records a poisoned federation batch that requires an
// explicit operator decision before the stream can continue.
type FederationQuarantine struct {
	ID           int64
	ProjectID    int64
	Direction    FederationQuarantineDirection
	FirstEventID int64
	LastEventID  int64
	EventUIDs    []string
	Error        string
	CreatedAt    time.Time
	SkippedAt    *time.Time
	SkippedBy    *string
	SkipReason   *string
}

// FederationEnrollment mirrors federation_enrollments. TokenHash stores only
// the hash of an enrollment token; plaintext tokens are never persisted.
type FederationEnrollment struct {
	RelayBindingUID                   string
	RelayProtocolVersion              int
	ParentTokenID                     *int64
	RelayResetEpoch                   int64
	RelayServeDownstream              bool
	ID                                int64
	TokenHash                         string
	SpokeInstanceUID                  string
	ProjectID                         *int64
	Capabilities                      string
	Actor                             string
	AllowAdoptionSnapshotAuthors      bool
	AdoptionBaselineOpen              bool
	AdoptionBaselineNextSourceEventID int64
	AdoptionBaselineEndSourceEventID  int64
	CreatedAt                         time.Time
	UpdatedAt                         time.Time
	RevokedAt                         *time.Time
}

// IssueClaim mirrors issue_claims. Active claims have ReleasedAt == nil.
type IssueClaim struct {
	ID                int64
	ClaimUID          string
	ProjectID         int64
	IssueID           int64
	IssueUID          string
	Holder            string
	HolderInstanceUID string
	ClientKind        string
	Purpose           string
	ClaimKind         string
	AcquiredAt        time.Time
	ExpiresAt         *time.Time
	ReleasedAt        *time.Time
	ReleaseReason     *string
	Revision          int64
	UpdatedAt         time.Time
}

// PendingClaimAcceptedPrefix marks a claim accepted by the hub.
const PendingClaimAcceptedPrefix = "claim request remains pending upstream"

// PendingClaimRequest mirrors pending_claim_requests for offline claim
// requests awaiting hub resolution.
type PendingClaimRequest struct {
	ID                int64
	RequestUID        string
	ProjectID         int64
	IssueID           int64
	IssueUID          string
	Holder            string
	HolderInstanceUID string
	ClientKind        string
	ClaimKind         string
	TTLSeconds        *int64
	Purpose           string
	RequestedAt       time.Time
	LastAttemptAt     *time.Time
	LastError         *string
	AcceptedUpstream  bool
	RejectedAt        *time.Time
	ResolvedAt        *time.Time
}

// ClaimStatusRefreshError records the most recent failed spoke show-status
// refresh for one issue.
type ClaimStatusRefreshError struct {
	ProjectID     int64
	IssueUID      string
	StatusCode    int
	LastAttemptAt time.Time
	LastError     string
}

// PendingClaimParams records an offline spoke claim request awaiting hub
// resolution.
type PendingClaimParams struct {
	ProjectID int64
	IssueRef  string
	Principal ClaimPrincipal
	ClaimKind string
	TTL       time.Duration
	Purpose   string
	Now       time.Time
	QueuedAge time.Duration
}

// ClaimPrincipal identifies the federation client tuple that owns a live
// issue claim.
type ClaimPrincipal struct {
	HolderInstanceUID string
	Holder            string
	ClientKind        string
	// AuthenticatedHost is request provenance set only by mounted host
	// authentication. It is deliberately not persisted or accepted from wire
	// input; daemon binding and storage gates use it only during this request.
	AuthenticatedHost bool
}

// AcquireClaimParams requests a hard or timed claim on a project-scoped issue
// reference.
type AcquireClaimParams struct {
	ProjectID int64
	IssueRef  string
	Principal ClaimPrincipal
	ClaimKind string
	TTL       time.Duration
	Purpose   string
	Now       time.Time
}

// RenewClaimParams extends a live timed claim held by the same principal.
type RenewClaimParams struct {
	ProjectID int64
	IssueRef  string
	Principal ClaimPrincipal
	TTL       time.Duration
	Now       time.Time
}

// ReleaseClaimParams releases a live claim held by the same principal.
type ReleaseClaimParams struct {
	ProjectID int64
	IssueRef  string
	Principal ClaimPrincipal
	Reason    string
	Now       time.Time
}

// ForceReleaseClaimParams releases a live claim regardless of holder. The DB
// layer records the actor/reason but does not enforce daemon auth policy.
type ForceReleaseClaimParams struct {
	ProjectID int64
	IssueRef  string
	Actor     string
	Reason    string
	Now       time.Time
}

// LeaseResult is returned by acquire, renew, and release arbitration helpers
// for federation write leases. Event is nil for idempotent/no-event outcomes;
// Events carries auxiliary events, such as opportunistic claim expirations,
// that committed in the same transaction and should be delivered before Event.
// (`ClaimResult` is reserved for the simple owner-claim flow in queries.go.)
type LeaseResult struct {
	Granted bool
	Holder  ClaimPrincipal
	Claim   *IssueClaim
	Event   *Event
	Events  []Event
}

// ClaimStatus describes the currently live claim for an issue, if any.
type ClaimStatus struct {
	Held   bool
	Holder ClaimPrincipal
	Claim  *IssueClaim
	HubNow time.Time
	Events []Event
}

// ClaimGateParams checks whether a local mutation can proceed using the
// cached authoritative claim state available to this database.
type ClaimGateParams struct {
	// ApplyTransactionFence admits external effects even without a local mutation.
	ApplyTransactionFence bool
	ProjectID             int64
	IssueRef              string
	Principal             ClaimPrincipal
	Now                   time.Time
}

// ProjectAlias mirrors a row in project_aliases.
type ProjectAlias struct {
	ID            int64     `json:"id"`
	ProjectID     int64     `json:"project_id"`
	AliasIdentity string    `json:"alias_identity"`
	AliasKind     string    `json:"alias_kind"`
	CreatedAt     time.Time `json:"created_at"`
}

// IssueQualifier is the minimal identity needed to render an issue
// reference: the owning project (id + name) and the issue's current
// short_id. It lets a caller render a ref bare for a same-project issue
// and qualified ("project#short_id") for a foreign one.
type IssueQualifier struct {
	ProjectID   int64
	ProjectName string
	ShortID     string
}

// Issue mirrors a row in issues. Priority is 0..4 with 0 = highest priority
// and 4 = lowest; nil means no priority is set.
type Issue struct {
	AttributionView
	ID                  int64      `json:"id"`
	UID                 string     `json:"uid"`
	ProjectID           int64      `json:"project_id"`
	ProjectUID          string     `json:"project_uid,omitempty"`
	ShortID             string     `json:"short_id"`
	Title               string     `json:"title"`
	Body                string     `json:"body"`
	Status              string     `json:"status"`
	ClosedReason        *string    `json:"closed_reason,omitempty"`
	Owner               *string    `json:"owner,omitempty"`
	AssignmentExpiresOn *time.Time `json:"assignment_expires_on,omitempty"`
	Priority            *int64     `json:"priority,omitempty"`
	Author              string     `json:"author"`
	Metadata            JSONBlob   `json:"metadata"`
	Revision            int64      `json:"revision"`
	ContentRevision     int64      `json:"content_revision"`
	RecurrenceID        *int64     `json:"recurrence_id,omitempty"`
	OccurrenceKey       *string    `json:"occurrence_key,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	ClosedAt            *time.Time `json:"closed_at,omitempty"`
	DeletedAt           *time.Time `json:"deleted_at,omitempty"`
}

// ReadyGlobalIssue is an Issue paired with its project's canonical name. Used
// only by ReadyIssuesGlobal so the cross-project ready view can render
// qualified refs (`<project>#<short_id>`) without a follow-up project lookup.
type ReadyGlobalIssue struct {
	Issue
	ProjectName string `json:"project_name"`
}

// IssueContent is one embeddable issue's text and identity for the vector
// mirror. ID is the pagination cursor; UID is the mirror/doc key.
type IssueContent struct {
	ID              int64
	UID             string
	ProjectUID      string
	Title           string
	Body            string
	ContentRevision int64
}

// CommentContent identifies a live comment and its current embedding scope.
type CommentContent struct {
	ID                              int64
	UID, IssueUID, ProjectUID, Body string
}

// Comment mirrors a row in comments.
type Comment struct {
	// AttributedTeammate is the display-only creation contributor.
	AttributedTeammate *string `json:"attributed_teammate,omitzero"`
	AttributionView
	ReplyToUID string     `json:"reply_to_uid,omitempty"`
	ReplyKind  string     `json:"reply_kind,omitempty"`
	EditedAt   *time.Time `json:"edited_at,omitempty"`
	ID         int64      `json:"id"`
	UID        string     `json:"uid"`
	IssueID    int64      `json:"issue_id"`
	Author     string     `json:"author"`
	Teammate   string     `json:"teammate,omitempty"`
	Body       string     `json:"body"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Event mirrors a row in events. IssueShortID and RelatedIssueShortID are
// not columns on events; they are joined from issues.short_id at read time
// so old events render correctly across short_id-shifting events (project
// merge, federation merge) — UIDs remain canonical, short_ids are display
// snapshots resolved on every read.
type Event struct {
	ReadyParentID       int64     `json:"-"` // Close-time advisory, never persisted or replicated.
	OriginSpokeName     string    `json:"-"` // Hub-local response label; never persisted or replicated.
	ID                  int64     `json:"id"`
	UID                 string    `json:"uid"`
	OriginInstanceUID   string    `json:"origin_instance_uid"`
	ProjectID           int64     `json:"project_id"`
	ProjectUID          string    `json:"project_uid"`
	ProjectName         string    `json:"project_name"`
	IssueID             *int64    `json:"issue_id,omitempty"`
	IssueUID            *string   `json:"issue_uid,omitempty"`
	IssueShortID        *string   `json:"issue_short_id,omitempty"`
	RelatedIssueID      *int64    `json:"related_issue_id,omitempty"`
	RelatedIssueUID     *string   `json:"related_issue_uid,omitempty"`
	RelatedIssueShortID *string   `json:"related_issue_short_id,omitempty"`
	Type                string    `json:"type"`
	Actor               string    `json:"actor"`
	Payload             string    `json:"payload"`
	HLCPhysicalMS       int64     `json:"hlc_physical_ms"`
	HLCCounter          int64     `json:"hlc_counter"`
	ContentHash         string    `json:"content_hash"`
	CreatedAt           time.Time `json:"created_at"`
}

// RemoteEvent is the portable event shape accepted from a federation hub.
// Backend-local row IDs and display-only short IDs are intentionally excluded.
type RemoteEvent struct {
	EventUID          string         `json:"event_uid"`
	OriginInstanceUID string         `json:"origin_instance_uid"`
	ProjectUID        string         `json:"project_uid"`
	ProjectName       string         `json:"project_name"`
	IssueUID          *string        `json:"issue_uid,omitempty"`
	RelatedIssueUID   *string        `json:"related_issue_uid,omitempty"`
	Type              string         `json:"type"`
	Actor             string         `json:"actor"`
	HLCPhysicalMS     int64          `json:"hlc_physical_ms"`
	HLCCounter        int64          `json:"hlc_counter"`
	ContentHash       string         `json:"content_hash"`
	Payload           jsontext.Value `json:"payload,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
}

// Link mirrors a row in links.
type Link struct {
	ID           int64     `json:"id"`
	FromIssueID  int64     `json:"from_issue_id"`
	FromIssueUID string    `json:"from_issue_uid"`
	ToIssueID    int64     `json:"to_issue_id"`
	ToIssueUID   string    `json:"to_issue_uid"`
	Type         string    `json:"type"`
	Author       string    `json:"author"`
	CreatedAt    time.Time `json:"created_at"`
}

// ReplaceParentAndEventsResult contains the committed replacement link and
// the unlink/link events emitted by the same transaction.
type ReplaceParentAndEventsResult struct {
	Link          Link  `json:"link"`
	UnlinkedEvent Event `json:"unlinked_event"`
	LinkedEvent   Event `json:"linked_event"`
}

// IssueLabel mirrors a row in issue_labels.
type IssueLabel struct {
	IssueID   int64     `json:"issue_id"`
	Label     string    `json:"label"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
}

// Recurrence mirrors a row in recurrences. Each row carries the RRULE plus
// the issue template fields (title, body, owner, priority, labels, metadata)
// used when materializing each occurrence into a concrete issues row. The
// link is closed by issues.recurrence_id + issues.occurrence_key, whose
// partial unique index guarantees one materialized issue per occurrence.
type Recurrence struct {
	ID                  int64           `json:"id"`
	UID                 string          `json:"uid"`
	ProjectID           int64           `json:"project_id"`
	RRule               string          `json:"rrule"`
	DTStart             string          `json:"dtstart"`
	Timezone            string          `json:"timezone"`
	TemplateTitle       string          `json:"template_title"`
	TemplateBody        string          `json:"template_body"`
	TemplateOwner       *string         `json:"template_owner,omitempty"`
	TemplatePriority    *int64          `json:"template_priority,omitempty"`
	TemplateLabels      JSONStringArray `json:"template_labels"`
	TemplateMetadata    JSONBlob        `json:"template_metadata"`
	NextOccurrenceKey   *string         `json:"next_occurrence_key,omitempty"`
	LastMaterializedUID *string         `json:"last_materialized_uid,omitempty"`
	Author              string          `json:"author"`
	Revision            int64           `json:"revision"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
	DeletedAt           *time.Time      `json:"deleted_at,omitempty"`
}

// LabelCount is the per-label aggregate returned by LabelCounts.
type LabelCount struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

// ChildCounts is the direct-child aggregate for one parent issue.
type ChildCounts struct {
	Open  int `json:"open"`
	Total int `json:"total"`
}

// LinkedIssue is the part of an issue that a link to it shows.
type LinkedIssue struct {
	ID        int64
	UID       string
	ProjectID int64
	ShortID   string
	Status    string
}

// IssueRelationships is every link-derived fact one issue row needs. The six
// per-kind queries behind it keep their distinct predicates: BlockedBy is
// full relationship hydration (it includes blockers in archived projects)
// while ActivelyBlocked is display policy mirroring the ready predicate, and
// ParentIssueID has no soft-delete filter on the peer.
type IssueRelationships struct {
	ParentIssueID   *int64
	Blocks          []int64
	BlockedBy       []int64
	Related         []int64
	Children        ChildCounts
	ActivelyBlocked bool
}

// SearchCandidate is one row from SearchFTS: an issue, a backend-native
// lexical relevance score normalized so higher is better, and the columns
// where the query matched. MatchedIn is the basis for the wire response's
// matched_in.
type SearchCandidate struct {
	Issue          Issue               `json:"issue"`
	Score          float64             `json:"score"` // Backend-native lexical relevance; higher is better.
	MatchedIn      []string            `json:"matched_in"`
	MatchedComment *SearchCommentMatch `json:"-"`
	// Remote marks a row whose Issue came from a shared server rather than the
	// local database; its status can differ from local history.
	Remote bool `json:"-"`
}

// SearchCommentMatch carries a comment-only hit and its visible handle collisions.
type SearchCommentMatch struct {
	Body           string
	ID             int64
	UID            string
	Excerpt        string
	SuffixPeerUIDs []string
}

// IdempotencyMatch is a previously committed issue mutation matched through
// its event payload. The Event row lets handlers return the original mutation
// receipt without a second query.
type IdempotencyMatch struct {
	IssueID      int64
	IssueUID     string
	IssueShortID string
	Fingerprint  string
	Event        Event
}

// CommentIdempotencyMatch is a previously committed comment creation matched
// through its issue.commented event payload.
type CommentIdempotencyMatch struct {
	Comment     Comment
	IssueUID    string
	Fingerprint string
	Event       Event
}

// Evidence is the typed-union element persisted on issue.closed event
// payloads (anti-agent-justification spec §3.3). It mirrors api.Evidence
// for request fields; Attachment is a server-filled historical snapshot. The
// daemon handler converts request evidence at the
// boundary so the db package stays free of the api dependency that
// would create an import cycle (internal/api already imports
// internal/db). Per-reason validation lives in the daemon, not here —
// the db layer validates attachment liveness and freezes its descriptor in
// the close transaction before persisting the event JSON.
type Evidence struct {
	Type         string               `json:"type"`
	File         *FileEvidenceRef     `json:"file,omitempty"`
	AttachmentID string               `json:"attachment_id,omitempty"`
	Attachment   *metadata.Attachment `json:"attachment,omitempty"`

	Comment   string   `json:"comment,omitempty"`   // confirmed, refuted
	SHA       string   `json:"sha,omitempty"`       // commit
	URL       string   `json:"url,omitempty"`       // pr
	Command   string   `json:"command,omitempty"`   // test
	Paths     []string `json:"paths,omitempty"`     // reviewed-paths
	Account   string   `json:"account,omitempty"`   // external
	Rationale string   `json:"rationale,omitempty"` // no-change-audit
	IssueRef  string   `json:"issue_ref,omitempty"` // duplicate-of, superseded-by
}

// PurgeLog mirrors a row in purge_log. It snapshots the issue identity at purge
// time so audits survive any future project rename. Deleted event ranges remain
// NULL when no events were attached. PurgeResetAfterEventID is populated for
// every successful issue purge so snapshot readers invalidate cached state;
// replayed historical purge rows may omit it.
type PurgeLog struct {
	// ResetProjectIDs carries committed invalidations to the publisher only.
	// It is neither persisted nor exposed in the purge audit wire format.
	ResetProjectIDs        []int64   `json:"-"`
	ID                     int64     `json:"id"`
	UID                    string    `json:"uid"`
	OriginInstanceUID      string    `json:"origin_instance_uid"`
	ProjectID              int64     `json:"project_id"`
	PurgedIssueID          int64     `json:"purged_issue_id"`
	IssueUID               *string   `json:"issue_uid,omitempty"`
	ProjectUID             *string   `json:"project_uid,omitempty"`
	ProjectName            string    `json:"project_name"`
	ShortID                *string   `json:"short_id,omitempty"`
	IssueTitle             string    `json:"issue_title"`
	IssueAuthor            string    `json:"issue_author"`
	CommentCount           int64     `json:"comment_count"`
	LinkCount              int64     `json:"link_count"`
	LabelCount             int64     `json:"label_count"`
	EventCount             int64     `json:"event_count"`
	EventsDeletedMinID     *int64    `json:"events_deleted_min_id,omitempty"`
	EventsDeletedMaxID     *int64    `json:"events_deleted_max_id,omitempty"`
	PurgeResetAfterEventID *int64    `json:"purge_reset_after_event_id,omitempty"`
	Actor                  string    `json:"actor"`
	Reason                 *string   `json:"reason,omitempty"`
	PurgedAt               time.Time `json:"purged_at"`
}

// ProjectPurgeLog is the durable audit tombstone written when a project is
// permanently purged. No FK to projects: the row outlives the deleted project.
type ProjectPurgeLog struct {
	// ResetProjectIDs carries committed invalidations to the publisher only.
	// It is neither persisted nor exposed in the purge audit wire format.
	ResetProjectIDs          []int64   `json:"-"`
	ID                       int64     `json:"id"`
	UID                      string    `json:"uid"`
	OriginInstanceUID        string    `json:"origin_instance_uid"`
	ProjectID                int64     `json:"project_id"`
	ProjectUID               *string   `json:"project_uid,omitempty"`
	ProjectName              string    `json:"project_name"`
	IssueCount               int64     `json:"issue_count"`
	EventCount               int64     `json:"event_count"`
	AliasCount               int64     `json:"alias_count"`
	CommentCount             int64     `json:"comment_count"`
	LinkCount                int64     `json:"link_count"`
	LabelCount               int64     `json:"label_count"`
	ClaimCount               int64     `json:"claim_count"`
	PendingClaimRequestCount int64     `json:"pending_claim_request_count"`
	EventsDeletedMinID       *int64    `json:"events_deleted_min_id,omitempty"`
	EventsDeletedMaxID       *int64    `json:"events_deleted_max_id,omitempty"`
	PurgeResetAfterEventID   *int64    `json:"purge_reset_after_event_id,omitempty"`
	Actor                    string    `json:"actor"`
	Reason                   *string   `json:"reason,omitempty"`
	PurgedAt                 time.Time `json:"purged_at"`
}
