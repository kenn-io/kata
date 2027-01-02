package db

import (
	"context"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kata/internal/pagination"
	"go.kenn.io/kata/internal/tokenactor"
	"go.kenn.io/kata/internal/transcript"
)

// IncludeDeleted controls whether a lookup is allowed to return soft-deleted
// rows. Spec §6: normal read/mutate paths exclude them; the carveout paths
// (restore, idempotent re-delete, purge, idempotency-key collision detection)
// pass IncludeDeletedYes.
type IncludeDeleted int

const (
	// IncludeDeletedNo filters out rows with deleted_at IS NOT NULL.
	IncludeDeletedNo IncludeDeleted = 0
	// IncludeDeletedYes returns soft-deleted rows alongside live ones.
	IncludeDeletedYes IncludeDeleted = 1
)

// Exported param/result structs named in the Storage interface signatures.
// Methods that take/return these live in the impl files.

// InitialLink describes one of the optional links created in the same TX as
// the issue itself. ToNumber is a globally unique issue row ID. When
// ExpectedProjectUID is non-empty, the transaction verifies that the target
// still belongs to that immutable project identity.
//
// Default direction (Incoming=false): the new issue is the link's "from"
// side. Incoming=true reverses for type=blocks so the new issue is the
// "to" side (i.e. it is blocked by ToNumber). Rejected for type=parent
// (no inverse parent direction is exposed); meaningless for type=related
// which is symmetric.
type InitialLink struct {
	Type               string // "parent" | "blocks" | "related"
	ToNumber           int64
	ExpectedProjectUID string
	Incoming           bool
}

// CreateIssueParams carries inputs for CreateIssue.
type CreateIssueParams struct {
	ProjectID int64
	Title     string
	Body      string
	Author    string

	// Optional. When non-empty, CreateIssue uses this ULID instead of
	// generating one. Required to be a valid 26-char ULID; the caller owns
	// uniqueness (the UNIQUE constraint on issues.uid will still surface
	// duplicates as a constraint error). This seam supports deterministic
	// tests and the JSONL replay path; live callers should leave it empty.
	UID string

	// Optional. When non-empty, CreateIssue bypasses assignShortID's
	// auto-extend loop and persists this value verbatim on the new row.
	// The value must satisfy shortid.Valid AND equal the lowercased suffix
	// of UID at its own length — the same invariant the schema CHECK
	// enforces. Used by JSONL import (spec §8.1) to preserve stored
	// short_ids across future cutovers; live callers leave it empty.
	ShortIDOverride string

	// Optional initial state. Plan 2 fields. CreateIssue inserts label/link
	// rows and applies the owner in the same TX, then folds them into the
	// issue.created event payload (no separate labeled/linked/assigned events).
	Labels   []string
	Links    []InitialLink
	Owner    *string
	Priority *int64

	// Optional. When non-empty, both fields are folded into the issue.created
	// event payload so future LookupIdempotency calls can find the row via
	// idx_events_idempotency.
	IdempotencyKey         string
	IdempotencyFingerprint string

	// Optional initial metadata. Keys are validated against
	// metadata.IssueRegistry before the row is inserted (reserved keys go
	// through their type validator; unknown keys pass opaquely). JSON null
	// values are rejected — there is nothing to clear at creation. Absent or
	// empty leaves the schema's '{}' default.
	Metadata map[string]jsontext.Value
}

// CloseIssueParams carries optional retry and concurrency guards for one close.
// A nil IfMatchRev preserves the unconditional close behavior. Idempotency
// fields are written to the close event so a caller can recover its original
// receipt after losing the response.
type CloseIssueParams struct {
	IssueID                int64
	ExpectedProjectID      int64
	Reason                 string
	Actor                  string
	ActorSubject           string
	Message                string
	Evidence               []Evidence
	Transcript             *transcript.Transcript
	IfMatchRev             *int64
	IdempotencyKey         string
	IdempotencyFingerprint string
	// VerificationFenceEventID, when set, rejects closure if project comment or
	// lifecycle events landed after close verification read the comment graph.
	VerificationFenceEventID *int64
	// EvidenceChain holds the issues that the evidence leads to, as the caller read
	// them when it ruled out a loop. The close fails with ErrEvidenceTargetChanged
	// if one of them changed.
	EvidenceChain []IssueRevision
	// DisallowRecurrenceEffects rejects a done-close whose transaction would
	// advance a recurrence or materialize another issue.
	DisallowRecurrenceEffects bool
}

// ListIssuesParams filters single-project list output.
type ListIssuesParams struct {
	PriorityUnset     bool                 // only issues with no priority
	CreatedFirst      bool                 // created_at DESC; OldestFirst selects ASC
	ShortestBodyFirst bool                 // body length ASC, id ASC
	After             *pagination.Position // stable keyset boundary

	ProjectID     int64
	ExactTitle    string       // empty = no filter; otherwise identical full title text
	Status        string       // "open" | "closed" | "" (any)
	Priority      *int64       // nil = no filter; non-nil = exactly this value
	MaxPriority   *int64       // nil = no filter; non-nil = priority <= MaxPriority
	Limit         int          // 0 = no limit
	OldestFirst   bool         // created_at ASC, id ASC; false preserves the route default
	Unowned       bool         // only issues where owner IS NULL
	Owner         string       // only issues where owner = this value (empty = no filter)
	Labels        []string     // issues must have ALL these labels (AND logic)
	ExcludeLabels []string     // issues must NOT have any of these labels
	Meta          []MetaFilter // metadata key-presence / key=value filters (AND logic)
	// AllowedIssueIDs is nil for unrestricted callers. A non-nil slice is an
	// authorization candidate set applied in SQL before ordering and LIMIT.
	AllowedIssueIDs []int64
	IssueScope      *APITokenScope
}

// MetaFilter is one parsed metadata filter for ListIssues. Key is the flat
// metadata key, which MAY contain dots (e.g. "work.branch") — it is always a
// literal top-level key, never a JSON path. When HasValue is false the filter
// matches any issue with Key present in its top-level metadata; when true it
// matches only issues whose Key holds the JSON string Value. Multiple filters
// AND together.
type MetaFilter struct {
	Key      string
	Value    string
	HasValue bool
}

// ListAllIssuesParams filters cross-project list output. ProjectID==0 means
// "every project"; >0 narrows to a single project. Status="" → all statuses.
// All other filters use the same semantics as ListIssuesParams.
type ListAllIssuesParams struct {
	AllowedProjectIDs []int64 // nil unrestricted; empty matches nothing

	PriorityUnset bool                 // only issues with no priority
	CreatedFirst  bool                 // created_at DESC; OldestFirst selects ASC
	After         *pagination.Position // stable keyset boundary

	ProjectID       int64
	Status          string
	Priority        *int64
	MaxPriority     *int64
	Limit           int
	OldestFirst     bool // created_at ASC, id ASC; false preserves the route default
	Unowned         bool
	Owner           string
	Labels          []string
	ExcludeLabels   []string
	Meta            []MetaFilter
	AllowedIssueIDs []int64
	IssueScope      *APITokenScope
}

// CreateCommentParams carries inputs for CreateComment.
type CreateCommentParams struct {
	// ValidateReply enables local request validation. Replay/import writes may
	// retain links whose targets have not arrived yet.
	ValidateReply          bool
	Force                  bool
	ReplyToUID             string
	ReplyKind              string
	IssueID                int64
	Author                 string
	Teammate               string
	Body                   string
	IdempotencyKey         string
	IdempotencyFingerprint string
}

// EditCommentParams carries inputs for editing one existing comment body.
type EditCommentParams struct {
	IssueID    int64
	CommentUID string
	Actor      string
	Body       string
}

// RewriteAuthorIdentityParams carries a scoped project identity rewrite.
// It rewrites exact author/owner values in one project only; it is not a
// historical event redaction primitive.
type RewriteAuthorIdentityParams struct {
	ProjectID int64
	Actor     string
	From      string
	To        string
}

// RewriteAuthorIdentityResult reports the row counts changed by a scoped
// author identity rewrite.
type RewriteAuthorIdentityResult struct {
	Changed        bool   `json:"changed"`
	IssueAuthors   int64  `json:"issue_authors"`
	IssueOwners    int64  `json:"issue_owners"`
	CommentAuthors int64  `json:"comment_authors"`
	LinkAuthors    int64  `json:"link_authors"`
	TotalCount     int64  `json:"total"`
	Event          *Event `json:"event,omitempty"`
}

// Total returns the sum of changed row counts.
func (r RewriteAuthorIdentityResult) Total() int64 {
	if r.TotalCount != 0 {
		return r.TotalCount
	}
	return r.IssueAuthors + r.IssueOwners + r.CommentAuthors + r.LinkAuthors
}

// CloseThrottleReason values for CloseThrottledPayload.Reason. Sibling-burst
// fires when an actor closes too many siblings under one parent in a short
// window; duplicate-message fires when an actor reuses identical close prose
// across sibling issues.
const (
	CloseThrottleReasonSiblingBurst     = "sibling-burst"
	CloseThrottleReasonDuplicateMessage = "duplicate-message"
)

// CloseThrottledPayload is the JSON wire shape persisted on close.throttled
// events. Parent is the user-facing issue number of the shared parent and is
// always populated when a throttle fires (the guards never refuse on an
// unparented issue). Cohort lists the recent sibling closes that triggered
// the burst guard; Prior is the prior matching close for the duplicate-
// message guard. Cohort and Prior are omitted when not relevant to the path
// that fired.
type CloseThrottledPayload struct {
	Reason string   `json:"reason"`
	Parent string   `json:"parent"`
	Cohort []string `json:"cohort,omitempty"`
	Prior  *string  `json:"prior,omitempty"`
}

// EditIssueParams carries the optional fields for an edit. Nil = leave alone.
type EditIssueParams struct {
	IssueID int64
	Title   *string
	Body    *string
	Owner   *string
	Actor   string
}

// ClaimOwnerParams describes one atomic ownership claim. TTL zero preserves
// the existing permanent-claim behavior. Now zero uses the store clock.
type ClaimOwnerParams struct {
	IdempotencyKey, IdempotencyFingerprint string
	IssueID                                int64
	Actor                                  string
	Force                                  bool
	IfUnowned                              bool
	TTL                                    time.Duration
	Now                                    time.Time
	// HandoffActor, when set, lets a claim replace an owner that this actor
	// assigned to someone else, as long as no later event wrote the owner.
	// PostgreSQL ignores it.
	HandoffActor string
}

// ClaimNextReadyParams selects unowned work in priority order at Now.
// The store resolves keyed requests in the same transaction as selection.
type ClaimNextReadyParams struct {
	Actor                  string
	Principal              ClaimPrincipal
	TTL                    time.Duration
	Now                    time.Time
	Filter                 ReadyIssuesFilter
	IdempotencyKey         string
	IdempotencyFingerprint string
}

// ClaimResult contains the result of a ClaimOwner or ClaimNextReady operation. Event is the
// final event for compatibility; Events preserves an expiry+assignment batch.
type ClaimResult struct {
	ReplayFingerprint string
	ReplayActor       string
	ReplayOrigin      string
	Issue             Issue
	Event             *Event
	Events            []Event
	Changed           bool
	PreviousOwner     *string
	CurrentOwner      *string // set when ErrAlreadyAssigned is returned
}

// ExpireAssignmentsParams bounds one project-local expiry pass. Now zero uses
// the store clock; Limit values below one use the backend default.
type ExpireAssignmentsParams struct {
	ProjectID int64
	Now       time.Time
	Limit     int
}

// ReadyIssuesFilter holds optional filters for the ready query.
type ReadyIssuesFilter struct {
	PriorityFirst bool     // priority ascending, unprioritized last, then ready order
	Unowned       bool     // only issues effectively unassigned at At
	Owner         string   // only active assignments to this owner (empty = no filter)
	Labels        []string // issues must have ALL these labels (AND logic)
	ExcludeLabels []string // issues must NOT have any of these labels
	At            time.Time
	// DefaultTimezone applies to civil schedules without issue timezone.
	// Empty means UTC.
	DefaultTimezone string
	AllowedIssueIDs []int64
	IssueScope      *APITokenScope
}

// SearchFTSParams parameterizes full-text search candidate retrieval. The
// status and label filters run inside the backend's SQL, before LIMIT, so a narrow
// filter still fills the requested number of rows.
type SearchFTSParams struct {
	// SearchFTS with ProjectID zero searches active projects. Nil allows all,
	// empty allows none. Omit nil to preserve single-project cursor hashes.
	AllowedProjectIDs []int64 `json:",omitzero"`

	CurrentProjectClosesOnly bool `json:",omitempty"`
	StableOrder              bool // creation ascending, before candidate LIMIT
	After                    *pagination.Position

	Status          string // "open" | "closed" | "" (any)
	ProjectID       int64
	Query           string
	TitleQuery      string // title prefix; opts into SQLite look-alike scoring
	TitleBody       string // original body for look-alike scoring
	TitleOnly       bool   // look-alike scoring compares titles alone; with TitleQuery, SQLite's large-store title lookup filters and ranks by title overlap
	Limit           int
	IncludeDeleted  bool
	Labels          []string // issues must have ALL these labels (AND logic)
	ExcludeLabels   []string // issues must NOT have any of these labels
	AllowedIssueIDs []int64
	IssueScope      *APITokenScope
}

// EditIssueAtomicParams carries the full set of mutations to apply to one
// issue in a single transaction. nil/false fields mean "no change."
type EditIssueAtomicParams struct {
	IssueID int64
	Actor   string

	// Field changes (nil = no change).
	Title *string
	Body  *string
	Owner *string

	// Priority. SetPriority != nil means set; ClearPriority means clear.
	// Both nil/false → no change. Mutually exclusive at this layer; the
	// handler enforces that contract before calling in.
	SetPriority   *int64
	ClearPriority bool

	// Parent slot. At most one of SetParent / RemoveParent may be non-nil
	// (the handler enforces). RemoveParent is strict: the asserted number
	// must equal the current parent's number, or ErrParentMismatch is
	// returned and the entire delta rolls back.
	SetParent    *int64
	RemoveParent *int64

	// Multi-valued link ops, framed from the URL issue's POV.
	//   AddBlocks:        URL issue → N (type=blocks)
	//   AddBlockedBy:     N → URL issue (type=blocks)
	//   AddRelated:       URL issue ↔ N (type=related, canonicalized)
	//   Remove* are idempotent — missing links are no-ops.
	AddBlocks       []int64
	AddBlockedBy    []int64
	AddRelated      []int64
	RemoveBlocks    []int64
	RemoveBlockedBy []int64
	RemoveRelated   []int64

	// ExpectedLinkProjectUIDs pins resolved peer rows to their project
	// identities inside the mutation transaction. Missing entries retain the
	// legacy unrestricted behavior for non-scoped clients.
	ExpectedLinkProjectUIDs map[int64]string

	// IfMatchRev, when non-nil, must equal the issue's current revision inside
	// the mutation transaction or nothing is written and *RevisionConflictError
	// is returned. nil = unconditional.
	IfMatchRev *int64

	// ExpectedContentRevision, when non-nil, must equal the issue's current
	// content_revision inside the mutation transaction or nothing is written
	// and *ContentRevisionConflictError is returned. nil = unconditional.
	ExpectedContentRevision *int64
}

// PeerIdentity is the stable identity of a link peer as captured inside
// the mutating transaction: display ref, canonical pointer, and the
// peer's project at mutation time (links span projects since storage
// v16, so a bare short_id no longer identifies a peer unambiguously).
// Status is the peer issue's own status at mutation time, so edit-delta
// wire responses can populate api.LinkPeer.Status (required, 0.9.0)
// without a post-transaction lookup.
type PeerIdentity struct {
	ShortID string
	UID     string
	Project string
	Status  string
}

// AtomicEditChanges describes which link mutations actually applied.
// Each entry captures the peer's full identity (ShortID, UID, Project)
// so the wire can render foreign peers qualified. The issue.links_changed
// event payload keeps the legacy parallel-slice JSON shape; the shared
// linksChangedWirePayload helper owns that projection.
type AtomicEditChanges struct {
	ParentSet     *PeerIdentity
	ParentRemoved *PeerIdentity

	BlocksAdded      []PeerIdentity
	BlocksRemoved    []PeerIdentity
	BlockedByAdded   []PeerIdentity
	BlockedByRemoved []PeerIdentity
	RelatedAdded     []PeerIdentity
	RelatedRemoved   []PeerIdentity
}

// EditIssueAtomicResult is what the handler renders into a wire response.
type EditIssueAtomicResult struct {
	Issue     Issue
	Events    []Event           // 0..3: issue.updated, issue.priority_*, issue.links_changed
	Changes   AtomicEditChanges // for the response's "changes" block
	AnyChange bool
}

// CreateLinkParams carries inputs for CreateLink. The caller is responsible
// for canonical ordering of `related` links (from < to) before calling.
type CreateLinkParams struct {
	FromIssueID int64
	ToIssueID   int64
	Type        string // "parent" | "blocks" | "related"
	Author      string
}

// LinkEventParams describes the event-emission side of a link mutation.
// Payload identifiers are paired: from_short_id is the URL issue's display
// ref, from_uid is its canonical pointer; to_short_id/to_uid identify the
// OTHER endpoint. UIDs survive a short_id cutover or federation merge
// unchanged, so consumers keying on identity should read the UIDs.
type LinkEventParams struct {
	EventType    string // "issue.linked" | "issue.unlinked"
	EventIssueID int64  // the issue whose URL the user posted to
	FromShortID  string // payload field; matches the URL issue's short_id
	FromUID      string // payload field; canonical pointer to the URL issue
	ToShortID    string // payload field; matches the OTHER endpoint's short_id
	ToUID        string // payload field; canonical pointer to the other endpoint
	Actor        string
	IfMatchRev   *int64 // optional optimistic-concurrency check against EventIssueID's revision
}

// ReplaceParentAndEventsParams atomically swaps one existing parent link for
// a new parent and records both link events in the same transaction.
type ReplaceParentAndEventsParams struct {
	ExpectedParentLinkID  int64
	ExpectedParentIssueID int64
	Link                  CreateLinkParams
	UnlinkEvent           LinkEventParams
	LinkEvent             LinkEventParams
	IfMatchRev            *int64
}

// LabelEventParams describes the event-emission side of a label mutation. The
// DB-layer methods AddLabelAndEvent and RemoveLabelAndEvent split the mutation
// (label insert/delete) from the event metadata so the handler can emit the
// matching issue.labeled / issue.unlabeled event without an extra round trip.
type LabelEventParams struct {
	EventType  string // "issue.labeled" | "issue.unlabeled"
	Label      string // the label being added/removed (used for both DB op and event payload)
	Actor      string
	IfMatchRev *int64 // optional optimistic-concurrency check against issue.revision
}

// ChangeLabelsParams removes and adds labels on one issue in one transaction.
// Callers pass disjoint Add and Remove lists.
type ChangeLabelsParams struct {
	Add        []string
	Remove     []string
	Actor      string
	IfMatchRev *int64 // optional optimistic-concurrency check against issue.revision
}

// ReopenIssueParams carries inputs for ReopenIssueGuarded.
type ReopenIssueParams struct {
	IssueID    int64
	Actor      string
	IfMatchRev *int64
}

// UpdateOwnerParams carries inputs for UpdateOwnerGuarded (assign and unassign).
type UpdateOwnerParams struct {
	IssueID       int64
	Owner         *string
	Actor         string
	ExpectedOwner *string
	IfMatchRev    *int64
}

// UpdatePriorityParams carries inputs for UpdatePriorityGuarded.
type UpdatePriorityParams struct {
	IssueID    int64
	Priority   *int64
	Actor      string
	IfMatchRev *int64
}

// AliasRow is the slim view of a project alias the hook resolver needs.
// Field naming is normalized vs. ProjectAlias (which uses Alias-prefixed
// fields) so resolver call sites read cleanly.
type AliasRow struct {
	Identity string
	Kind     string
}

// EventTypeFilter selects literal prefixes for event readers. An exclusion
// overrides any inclusion, but a reset must always reach the reader.
type EventTypeFilter struct {
	Prefixes, ExcludePrefixes []string
}

// Active reports whether the reader requested a type filter.
func (f EventTypeFilter) Active() bool {
	return len(f.Prefixes) != 0 || len(f.ExcludePrefixes) != 0
}

// Valid requires nonblank text that both databases can represent.
func (f EventTypeFilter) Valid() bool {
	invalid := func(prefix string) bool {
		return strings.TrimSpace(prefix) == "" || !utf8.ValidString(prefix) || strings.ContainsRune(prefix, 0)
	}
	return !slices.ContainsFunc(f.Prefixes, invalid) && !slices.ContainsFunc(f.ExcludePrefixes, invalid)
}

// Matches applies the filter to ordinary events after handling resets.
func (f EventTypeFilter) Matches(eventType string) bool {
	matches := func(prefix string) bool { return strings.HasPrefix(eventType, prefix) }
	return (len(f.Prefixes) == 0 || slices.ContainsFunc(f.Prefixes, matches)) &&
		!slices.ContainsFunc(f.ExcludePrefixes, matches)
}

// Predicate builds the equivalent SQL for an active filter. Each store binds
// an entire prefix list so repeated parameters cannot exhaust SQL expression depth.
func (f EventTypeFilter) Predicate(matchesAny func([]string) string) string {
	var terms []string
	if len(f.Prefixes) > 0 {
		terms = append(terms, matchesAny(f.Prefixes))
	}
	if len(f.ExcludePrefixes) > 0 {
		terms = append(terms, "NOT "+matchesAny(f.ExcludePrefixes))
	}
	return "(e.type = '" + ProjectScopeResetEventType + "' OR (" + strings.Join(terms, " AND ") + "))"
}

// PrefixRange is the half-open UTF-8 lexicographic interval [Lower, Upper)
// covering every valid UTF-8 string that begins with Lower. When HasUpper is
// false, Lower consists solely of U+10FFFF runes and every string >= Lower
// matches Lower.
type PrefixRange struct {
	Lower    string
	Upper    string
	HasUpper bool
}

// NormalizedPrefixRanges returns the minimal, sorted, pairwise-disjoint set of
// positive prefix ranges that can still match f after pruning redundant
// sub-prefixes and prefixes shadowed by ExcludePrefixes. Returns nil when
// f.Prefixes is empty or every positive prefix is excluded.
func (f EventTypeFilter) NormalizedPrefixRanges() []PrefixRange {
	if len(f.Prefixes) == 0 {
		return nil
	}
	sorted := slices.Clone(f.Prefixes)
	slices.Sort(sorted)
	out := make([]PrefixRange, 0, len(sorted))
	var prev string
	for _, p := range sorted {
		if len(out) > 0 && strings.HasPrefix(p, prev) {
			continue
		}
		if slices.ContainsFunc(f.ExcludePrefixes, func(ex string) bool {
			return strings.HasPrefix(p, ex)
		}) {
			continue
		}
		prev = p
		upper, hasUpper := nextUTF8PrefixBound(p)
		out = append(out, PrefixRange{Lower: p, Upper: upper, HasUpper: hasUpper})
	}
	return out
}

func nextUTF8PrefixBound(p string) (string, bool) {
	for i := len(p); i > 0; {
		r, size := utf8.DecodeLastRuneInString(p[:i])
		i -= size
		if r < utf8.MaxRune {
			next := r + 1
			if next == 0xD800 {
				next = 0xE000
			}
			return p[:i] + string(next), true
		}
	}
	return "", false
}

// EventQueryIncludesDepartures reports whether an EventsAfter query can match
// an issue.moved departure event from another project.
func EventQueryIncludesDepartures(p EventsAfterParams) bool {
	if len(p.Types) > 0 && !slices.Contains(p.Types, "issue.moved") {
		return false
	}
	if p.TypeFilter.Active() && !p.TypeFilter.Matches("issue.moved") {
		return false
	}
	return true
}

// EventsAfterParams selects events with id strictly greater than AfterID,
// optionally bounded above by ThroughID and filtered by ProjectID, IssueUID,
// or event type. Limit is applied verbatim; callers are responsible for
// clamping (the polling endpoint clamps to [1, 1000]; the SSE drain passes
// 10001).
type EventsAfterParams struct {
	AfterID    int64
	ProjectID  int64 // 0 = cross-project; nonzero adds AND project_id = ?
	ThroughID  int64 // 0 = no upper bound; nonzero adds AND id <= ?
	IssueUID   string
	Types      []string // Exact names for internal consumers.
	TypeFilter EventTypeFilter
	// StatusHistory keeps only events that can change an issue's status or the
	// close it rests on, so the read skips an issue's other edits.
	StatusHistory bool
	Limit         int
}

// EventsInWindowParams selects events whose created_at lies in the closed
// window [Since, Until]. Zero or empty filters place no restriction on
// their field. Results are ordered by id ASC so the digest aggregator can
// rely on chronological ordering for per-issue "actions" sequencing.
//
// Both bounds are inclusive. The storage contract persists created_at at
// millisecond precision; an exclusive upper bound silently excludes events emitted in the
// same millisecond as Until, which happens often when Until defaults to
// time.Now() right after a mutation. Inclusive matches what humans typing
// "since 24h" expect anyway.
type EventsInWindowParams struct {
	Since     string // string, inclusive lower bound on created_at
	Until     string // string, inclusive upper bound on created_at
	ProjectID int64  // 0 = cross-project
	IssueUID  string
	Types     []string
	Actors    []string
}

// RemoveProjectParams identifies a project to archive (#24). Force overrides
// the open-issue refusal; Actor lands in the project.removed event.
type RemoveProjectParams struct {
	ProjectID int64
	Actor     string
	Force     bool
	// SkipFederationRelay preserves the archive audit event but omits its
	// relay delivery when the caller will immediately detach the replica.
	SkipFederationRelay bool
}

// PurgeProjectParams are the inputs to Storage.PurgeProject.
type PurgeProjectParams struct {
	ProjectID int64
	Actor     string
	Reason    *string
	// RetireHubBinding lets the purge remove an archived project that is a
	// federation hub. The purge deletes the hub binding and every enrollment
	// scoped to the project in the same transaction. A spoke replica is still
	// refused: it must leave its hub first.
	RetireHubBinding bool
}

// DetachAliasParams identifies a single alias to drop. ProjectID scopes the
// lookup to a specific project so a stale handler preflight cannot resolve
// to one project_id and then race a reassignment that points alias_id at a
// different project. Force overrides the last-alias refusal.
type DetachAliasParams struct {
	ProjectID int64
	AliasID   int64
	Actor     string
	Force     bool
}

// MergeProjectsParams identifies a source project to fold into a surviving
// target project. The target keeps its id.
type MergeProjectsParams struct {
	SourceProjectID int64
	TargetProjectID int64
	TargetName      *string
	Actor           string
	// Access is the caller's cron authority. When it enforces, the merge
	// requires the target's grants for the source's executable definitions
	// and run reports. The zero value checks nothing, as for other cron writes.
	Access CronAccessCheck
}

// ShortIDExtension records a single source-side issue whose short_id was
// extended during merge to break a collision with an existing target-side
// short_id. The UID is stable across the shift; PreMergeShortID is the
// value the issue carried on the source project, PostMergeShortID is the
// value stored after the merge.
type ShortIDExtension struct {
	UID              string
	PreMergeShortID  string
	PostMergeShortID string
}

// ProjectMergeResult summarizes the rows moved by MergeProjects.
type ProjectMergeResult struct {
	Source            Project            `json:"source"`
	Target            Project            `json:"target"`
	IssuesMoved       int64              `json:"issues_moved"`
	AliasesMoved      int64              `json:"aliases_moved"`
	EventsMoved       int64              `json:"events_moved"`
	PurgeLogsMoved    int64              `json:"purge_logs_moved"`
	ShortIDExtensions []ShortIDExtension `json:"short_id_extensions,omitempty"`
	Event             Event              `json:"-"`
	// MetadataEvent records the metadata and cron discard cutoffs carried to the
	// target, when any. It commits before Event, so publish it first.
	MetadataEvent *Event `json:"-"`
}

// MoveIssueProjectIn carries inputs for MoveIssueProject.
type MoveIssueProjectIn struct {
	// AuthorizeProjects checks source project UIDs resolved inside the transaction.
	AuthorizeProjects func([]string) error
	// ExpectedIssueIDs fences externally validated subtree membership.
	ExpectedIssueIDs []int64
	// DryRun validates inside the move transaction, then rolls back without moving.
	DryRun bool
	// Single moves only the selected issue; the default includes descendants.
	Single        bool
	IssueID       int64
	FromProjectID int64
	ToProjectID   int64
	IfMatchRev    int64
	Actor         string
}

// MoveIssueProjectOut carries results from a successful MoveIssueProject call.
type MoveIssueProjectOut struct {
	Issues      []Issue
	Events      []Event
	Issue       Issue
	Event       *Event `json:"-"`
	EventID     int64
	NewShortID  string
	NewRevision int64
}

// IfMatch wraps a revision for the optional IfMatchRev fields on the
// metadata patch inputs (nil = unconditional last-write-wins).
//
//go:fix inline
func IfMatch(rev int64) *int64 { return new(rev) }

// PatchIssueMetadataIn carries inputs for PatchIssueMetadata.
// IfMatchRev nil means unconditional: the patch applies regardless of the
// issue's current revision (last-write-wins, the intended default for
// convention keys). Non-nil enforces the optimistic-concurrency gate.
type PatchIssueMetadataIn struct {
	IssueID    int64
	IfMatchRev *int64
	Actor      string
	Patch      map[string]jsontext.Value
	Guard      *MetadataPatchGuard
}

// MetadataPatchGuard conditionally applies a single-key issue metadata patch.
// Exactly one of IfValue or IfAbsent must be set. The storage implementation
// checks the condition against the current metadata inside the mutation
// transaction, after acquiring the same row lock used by the write.
type MetadataPatchGuard struct {
	Key      string
	IfValue  jsontext.Value
	IfAbsent bool
}

// PatchIssueMetadataOut carries results from a successful PatchIssueMetadata call.
type PatchIssueMetadataOut struct {
	Issue       Issue
	Event       Event
	Changed     bool
	NewRevision int64
}

// ReconcileDueNotificationIn identifies one issue for an atomic due-date
// inbox reconciliation. Now is supplied by the daemon so tests and every
// backend make the same due decision. ScheduledReachedFloor is the stored
// floor from EnsureScheduledReachedFloor; nil records no reached schedule.
type ReconcileDueNotificationIn struct {
	IssueID               int64
	Now                   time.Time
	DefaultTimezone       string
	ScheduledReachedFloor *time.Time
}

// ReconcileDueNotificationOut reports the events created by reconciliation.
// Event is the ordinary metadata event, nil when the issue needs no inbox
// change. Reached is the issue.scheduled_reached event, nil unless this pass
// first saw the current scheduled_on value reached. NotificationErr reports an
// inbox request that could not be planned, such as an invalid recipient; the
// reached event is still recorded.
type ReconcileDueNotificationOut struct {
	Event           *Event
	Reached         *Event
	Changed         bool
	NotificationErr error
}

// PatchProjectMetadataIn carries inputs for PatchProjectMetadata.
// IfMatchRev nil means unconditional, as in PatchIssueMetadataIn.
type PatchProjectMetadataIn struct {
	ProjectID  int64
	IfMatchRev *int64
	Actor      string
	Patch      map[string]jsontext.Value
}

// PatchProjectMetadataOut carries results from a successful PatchProjectMetadata call.
type PatchProjectMetadataOut struct {
	Project     Project
	Event       Event
	Changed     bool
	NewRevision int64
}

// DesignateInboxProjectIn identifies the sole project that should carry the
// Inbox role. IfMatchRev gates the target project revision when non-nil.
type DesignateInboxProjectIn struct {
	ProjectID  int64
	IfMatchRev *int64
	Actor      string
}

// DesignateInboxProjectOut contains the target project and every metadata
// event committed by the atomic role reassignment.
type DesignateInboxProjectOut struct {
	Project     Project
	Events      []Event
	Changed     bool
	NewRevision int64
}

// RecurrenceTemplate carries the issue-template fields for a recurrence row.
// Owner and Priority are optional; Labels and Metadata default to empty
// collections when nil.
type RecurrenceTemplate struct {
	Title    string
	Body     string
	Owner    *string
	Priority *int64
	Labels   []string
	Metadata jsontext.Value
}

// CreateRecurrenceIn holds the inputs for CreateRecurrence.
type CreateRecurrenceIn struct {
	ProjectID int64
	Actor     string
	Rule      string
	DTStart   string
	Timezone  string
	Template  RecurrenceTemplate
}

// CreateRecurrenceForIssueIn creates a recurrence and attaches an existing
// issue as its first occurrence in the same transaction.
type CreateRecurrenceForIssueIn struct {
	IssueID int64
	// IfMatchRev, when set, is the issue revision the caller read; the
	// attachment fails with RevisionConflictError if the issue moved on.
	IfMatchRev *int64
	Recurrence CreateRecurrenceIn
}

// CreateRecurrenceForIssueOut carries the recurrence and its committed
// creation/materialization events.
type CreateRecurrenceForIssueOut struct {
	Recurrence Recurrence
	Events     []Event
}

// RecurrenceUpdate holds the optional fields for PatchRecurrence. A nil field
// means "leave unchanged"; nullable scalar fields have explicit clear flags.
type RecurrenceUpdate struct {
	Rule                  *string
	DTStart               *string
	Timezone              *string
	TemplateTitle         *string
	TemplateBody          *string
	TemplateOwner         *string
	TemplatePriority      *int64
	ClearTemplateOwner    bool
	ClearTemplatePriority bool
	TemplateLabels        *[]string
	TemplateMetadata      *jsontext.Value
}

// PatchRecurrenceIn holds the inputs for PatchRecurrence.
type PatchRecurrenceIn struct {
	RecurrenceID int64
	IfMatchRev   int64
	Actor        string
	Update       RecurrenceUpdate
}

// PatchRecurrenceOut carries results from a successful PatchRecurrence call.
type PatchRecurrenceOut struct {
	Recurrence  Recurrence
	Event       Event
	NewRevision int64
	Changed     bool
}

// SoftDeleteRecurrenceIn holds the revision-guarded recurrence deletion input.
type SoftDeleteRecurrenceIn struct {
	RecurrenceID int64
	IfMatchRev   int64
	Actor        string
}

// MaterializeNextOut carries the results of a successful MaterializeNext call.
type MaterializeNextOut struct {
	// NewIssueID is the row id of the newly inserted issue (zero when Skipped).
	NewIssueID int64
	// NewIssueUID is the UID of the inserted or already-existing issue.
	NewIssueUID string
	// OccurrenceKey is the occurrence date that was materialized.
	OccurrenceKey string
	// Skipped is true when the occurrence already existed (race with another writer).
	Skipped bool
}

// FederationSyncStatus mirrors federation_sync_status for operator-facing
// federation health and last-attempt state.
type FederationSyncStatus struct {
	ProjectID         int64
	LastPullStartedAt *time.Time
	LastPullSuccessAt *time.Time
	LastPushStartedAt *time.Time
	LastPushSuccessAt *time.Time
	LastErrorAt       *time.Time
	LastError         *string
	LastResetAt       *time.Time
}

// RecordFederationQuarantineParams records a poisoned federation batch.
type RecordFederationQuarantineParams struct {
	ProjectID    int64
	Direction    FederationQuarantineDirection
	FirstEventID int64
	LastEventID  int64
	EventUIDs    []string
	Error        string
	CreatedAt    time.Time
	// Negotiated relay failures use hop sequences and must still belong to the
	// live upstream binding/epoch when the rejection is recorded.
	RelayBindingUID string
	RelayResetEpoch int64
}

// SkipFederationQuarantineParams resolves an active quarantine by giving up
// exactly the events it lists.
type SkipFederationQuarantineParams struct {
	ID        int64
	ProjectID int64
	Actor     string
	Reason    string
	Now       time.Time
}

// RetryFederationQuarantineParams resolves an active supported quarantine without
// resolving its events, so they are sent again on the next sync.
type RetryFederationQuarantineParams struct {
	ID        int64
	ProjectID int64
	Actor     string
	Reason    string
	Now       time.Time
}

// AdoptProjectIntoFederationParams configures adoption of an existing local
// project into a hub federation.
type AdoptProjectIntoFederationParams struct {
	ProjectID            int64
	HubURL               string
	HubProjectID         int64
	HubProjectUID        string
	ReplayHorizonEventID int64
	Actor                string
	AllowInsecure        bool
	// HubEventFeatures is the destination advertisement for this adoption.
	HubEventFeatures string
	// RelayProtocolVersion records the authenticated negotiated adoption mode.
	RelayProtocolVersion int
	// EmptyOnly attaches an empty project without importing its local history.
	EmptyOnly bool
}

// AdoptProjectIntoFederationResult describes the adopted project, binding, and
// snapshot emission count.
type AdoptProjectIntoFederationResult struct {
	Project               Project
	Binding               FederationBinding
	AdoptionSnapshotCount int64
	CreatedEvent          *Event
	// Committed stream invalidations are transient publisher inputs.
	ResetProjectIDs   []int64 `json:"-"`
	ResetAfterEventID int64   `json:"-"`
}

// LeaveFederationResult reports what LeaveFederationReplica removed. ProjectUID
// lets the daemon route run credential cleanup after the DB transaction.
type LeaveFederationResult struct {
	ProjectID  int64
	ProjectUID string
	Role       FederationRole
}

// FederationIngestEvent carries one spoke event plus the spoke-local event row
// id used only for push cursor acknowledgement.
type FederationIngestEvent struct {
	SourceEventID int64
	Event         RemoteEvent
}

// FederationIngestParams is the all-or-nothing DB ingest boundary used by the
// hub transport handler.
type FederationIngestParams struct {
	// MoveSourceEnrollmentIDs contains supplemental grants authenticated by transport.
	// A matching spoke/actor enrollment alone does not prove token possession.
	MoveSourceEnrollmentIDs map[string]int64
	// AuthorizeReference checks a different actor only for explicit direct link additions.
	AuthorizeReference func(context.Context, Transaction, FederationEnrollment, Project) error
	// AuthorizeMove checks supplemental host authority for move sources and the
	// current owners of fresh events, using a transactionally fenced native grant.
	AuthorizeMove                    func(context.Context, Transaction, FederationEnrollment, Project) error
	EventFeatures                    string
	ProjectID                        int64
	FederationEnrollmentID           int64
	SpokeInstanceUID                 string
	BoundActor                       string
	AllowSnapshotAuthorPreservation  bool
	AllowPartialNotEnrolled          bool
	AdoptionBaseline                 string
	AdoptionBaselineEndSourceEventID int64
	Events                           []FederationIngestEvent
}

// FederationIngestRefusedEvent describes one event withheld from a partial push
// batch because an affected issue currently belongs to a project where the
// spoke lacks push enrollment with the same actor (or because the event
// causally depends on such a withheld event in the same batch).
type FederationIngestRefusedEvent struct {
	SourceEventID int64
	EventUID      string
	Code          string
	IssueUID      string
	Message       string
}

// Federation adoption baseline markers describe whether an ingest batch is a
// non-terminal or terminal chunk of an adoption snapshot baseline.
const (
	// FederationAdoptionBaselineOpen marks a non-terminal adoption baseline chunk.
	FederationAdoptionBaselineOpen = "open"
	// FederationAdoptionBaselineComplete marks the terminal adoption baseline chunk.
	FederationAdoptionBaselineComplete = "complete"
)

// FederationIngestResult summarizes an accepted batch. InsertedEventUIDs lists
// only fresh events, including generated claim audit events in insertion order,
// so callers can avoid rebroadcasting response-lost retries.
type FederationIngestResult struct {
	Resets []FederationProjectReset `json:"-"`
	// Events retains every committed event in transaction insertion order.
	Events                []Event
	RequiredEventFeatures string
	Accepted              int
	Duplicates            int
	PushCursorEventID     int64
	InsertedEventUIDs     []string
	// SupersededEventUIDs lists pushed adoption snapshots the hub did not
	// store because its project already holds the issue. The pushing spoke
	// deletes them and takes the hub's state.
	SupersededEventUIDs []string
	// RefusedEvents lists events withheld from a partial push batch because an
	// affected issue now belongs to an unenrolled project.
	RefusedEvents []FederationIngestRefusedEvent
}

// CreateFederationEnrollmentParams carries the plaintext token at creation
// time only. The database stores only its SHA-256 hash.
type CreateFederationEnrollmentParams struct {
	SpokeName                    string // Optional hub-local display name; empty leaves it unchanged.
	Token                        string
	SpokeInstanceUID             string
	ProjectID                    *int64
	Capabilities                 string
	Actor                        string
	AllowAdoptionSnapshotAuthors bool
}

// ActiveFederationEnrollmentParams identifies an active enrollment without
// using its secret. All fields are matched exactly.
type ActiveFederationEnrollmentParams struct {
	ProjectID                    int64
	SpokeInstanceUID             string
	Capabilities                 string
	Actor                        string
	AllowAdoptionSnapshotAuthors bool
}

// CreatedFederationEnrollment returns the created row plus the plaintext token
// so callers can display generated credentials exactly once.
type CreatedFederationEnrollment struct {
	Enrollment FederationEnrollment
	Token      string
}

// Hidden-project + bootstrap constants used by the token-event seam.
const (
	// SystemProjectName is the hidden project used for daemon-global events.
	SystemProjectName = ".kata-system"
	// SystemProjectUID is the stable UID for the hidden system project.
	SystemProjectUID = "00000000000000000000000000"
	// BootstrapActor is the audit actor for bootstrap/admin token operations.
	BootstrapActor = tokenactor.Bootstrap
	// SystemActor identifies internal project mutations without a user initiator.
	SystemActor = "system"
)

// APIToken mirrors a row in the api_tokens projection table.
type APIToken struct {
	ID         int64
	TokenHash  string
	Actor      string
	Name       *string
	Scope      *APITokenScope
	ExpiresAt  *time.Time
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	Access     APITokenAccess
}

// CreateAPITokenParams carries the inputs for minting an API token.
type CreateAPITokenParams struct {
	// TeamUIDs enroll the canonical actor atomically with token creation.
	TeamUIDs       []string
	PlaintextToken string
	Actor          string
	Name           *string
	AdminActor     string
	Scope          *APITokenScope
	ExpiresAt      *time.Time
	Access         APITokenAccess
}

// ClaimViolationSummary is the display-ready shape for unresolved
// claim.violated audit events.
type ClaimViolationSummary struct {
	EventID                    int64     `json:"event_id"`
	EventUID                   string    `json:"event_uid"`
	IssueUID                   string    `json:"issue_uid"`
	IssueShortID               string    `json:"short_id,omitempty"`
	OffendingEventUID          string    `json:"offending_event_uid,omitempty"`
	OffendingEventType         string    `json:"offending_event_type,omitempty"`
	OffendingOriginInstanceUID string    `json:"offending_origin_instance_uid,omitempty"`
	Actor                      string    `json:"actor,omitempty"`
	Reason                     string    `json:"reason,omitempty"`
	At                         time.Time `json:"at"`
}

// CloseActorSubject omits subjects that cannot be stored as JSON text.
func CloseActorSubject(subject string) string {
	if !utf8.ValidString(subject) || strings.ContainsRune(subject, 0) {
		return ""
	}
	return subject
}
