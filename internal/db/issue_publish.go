package db

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"time"
)

// Publication phases. A dispatching attempt may or may not have created its
// remote object; a created attempt holds a confirmed remote identity.
const (
	IssuePublicationDispatching = "dispatching"
	IssuePublicationCreated     = "created"
)

// IssuePublication is the daemon-local record of one unfinished create. It is
// recovery state, never portable issue metadata, and holds no issue content.
type IssuePublication struct {
	AttemptUID string `json:"attempt_uid"`
	ProjectUID string `json:"project_uid"`
	IssueUID   string `json:"issue_uid"`
	BindingID  int64  `json:"binding_id"`
	Provider   string `json:"provider"`
	SourceKey  string `json:"source_key"`
	// ContentRevision is the native title and body revision that was sent.
	ContentRevision int64 `json:"content_revision"`
	// PendingEventUID is the latest two-way status change made while pending.
	PendingEventUID string                  `json:"pending_event_uid,omitempty"`
	Phase           string                  `json:"phase"`
	Remote          *IssuePublicationRemote `json:"remote,omitempty"`
}

// IssuePublicationRemote is a validated provider observation. SourceUpdatedAt
// is absent when the provider has no content modification clock.
type IssuePublicationRemote struct {
	ExternalID        string     `json:"external_id"`
	LegacyExternalIDs []string   `json:"legacy_external_ids,omitempty"`
	URL               string     `json:"url,omitempty"`
	Locator           string     `json:"locator,omitempty"`
	Status            string     `json:"status"`
	RawStatus         *string    `json:"raw_status,omitempty"`
	ClosedReason      string     `json:"closed_reason,omitempty"`
	Version           time.Time  `json:"version"`
	SourceUpdatedAt   *time.Time `json:"source_updated_at,omitempty"`
	// SourceSnapshot seeds the comparison for the first import.
	SourceSnapshot *SourceSnapshot `json:"source_snapshot,omitempty"`
	// ObservationOnly marks a provider whose imports compare repeated
	// observations instead of a modification clock. Attachment then records the
	// published content revision so the first import can tell whether the
	// native title or body changed after publication.
	ObservationOnly bool `json:"observation_only,omitempty"`
}

// IssuePublicationClaimParams selects the issue to publish or recover. Recovery
// permits a disabled binding and a closed issue; a pending attempt for the same
// issue always claims as recovery.
type IssuePublicationClaimParams struct {
	Link               bool
	ProjectID, IssueID int64
	Provider           string
	Now, StaleBefore   time.Time
	Recovery           bool
}

// IssuePublicationGuard fences later steps to the claimed issue snapshot,
// binding version, and sync claim.
type IssuePublicationGuard struct {
	ProjectID        int64
	ProjectUID       string
	IssueID          int64
	IssueUID         string
	BindingID        int64
	BindingUpdatedAt time.Time
	StartedAt        time.Time
	ContentRevision  int64
	Recovery         bool
}

// IssuePublicationClaim holds the claimed issue and binding. Mapping is set,
// and no sync claim is taken, when the issue is already published. Pending is
// the unfinished attempt for this issue, if any.
type IssuePublicationClaim struct {
	Binding IssueSyncBinding
	Issue   Issue
	Guard   IssuePublicationGuard
	Pending *IssuePublication
	Mapping *ImportMapping
}

// IssuePublicationAttach links a verified remote object to the claimed issue.
// AttemptUID names the pending attempt; it is empty only for restore adoption,
// which requires a disabled binding. Actor is recorded on the audit event.
type IssuePublicationAttach struct {
	Link       bool
	Guard      IssuePublicationGuard
	AttemptUID string
	Remote     IssuePublicationRemote
	Actor      string
}

// IssuePublicationResolve records an attributed attestation that an attempt
// created no remote object.
type IssuePublicationResolve struct {
	Guard      IssuePublicationGuard
	AttemptUID string
	Actor      string
	Message    string
}

// IssuePublicationStore is optional; read-only sync adapters need not publish.
type IssuePublicationStore interface {
	PendingIssuePublication(context.Context, int64) (*IssuePublication, error)
	UnlinkIssueStatus(context.Context, IssuePublicationClaimParams, string) (ImportMapping, []Event, error)
	ClaimIssuePublication(context.Context, IssuePublicationClaimParams) (IssuePublicationClaim, error)
	// BeginIssuePublication records the attempt immediately before its single
	// remote create. It fails if the claimed title or body changed.
	BeginIssuePublication(ctx context.Context, guard IssuePublicationGuard, attemptUID string) (IssuePublication, error)
	RecordIssuePublicationCreated(ctx context.Context, guard IssuePublicationGuard, attemptUID string, remote IssuePublicationRemote) error
	AttachIssuePublication(context.Context, IssuePublicationAttach) (ImportMapping, []Event, error)
	ResolveIssuePublication(context.Context, IssuePublicationResolve) ([]Event, error)
	ReleaseIssuePublication(context.Context, IssuePublicationGuard) error
}

// Publication audit events. They stay local: the recovery journal and its
// resolutions carry no federation authority.
const (
	IssuePublishedEventType           = "issue.published"
	IssuePublicationResolvedEventType = "issue.publication_resolved"
)

// IssuePublishedPayload is the audit payload for IssuePublishedEventType. It
// names the upstream object, never credentials or issue content.
func IssuePublishedPayload(attemptUID, provider, externalID, url string, adopted bool) (string, error) {
	raw, err := json.Marshal(struct {
		AttemptUID string `json:"attempt_uid,omitempty"`
		Provider   string `json:"provider"`
		ExternalID string `json:"external_id"`
		URL        string `json:"url,omitempty"`
		Adopted    bool   `json:"adopted"`
	}{attemptUID, provider, externalID, url, adopted})
	return string(raw), err
}

// IssuePublicationMetaPrefix namespaces recovery records by project UID.
const IssuePublicationMetaPrefix = "issue_publish.pending.v1:"

// IssuePublicationPendingError exposes the identity an operator needs to
// recover an unfinished attempt.
type IssuePublicationPendingError struct {
	AttemptUID string
	Provider   string
	IssueUID   string
	IssueRef   string
	Phase      string
}

func (e *IssuePublicationPendingError) Error() string {
	issueRef := e.IssueRef
	if issueRef == "" {
		issueRef = e.IssueUID
	}
	return fmt.Sprintf("unresolved publication (%s); recover with kata sync %s publish %s --adopt <remote-id> or --resolve-not-created --attempt %s --message '<inspection evidence>'", e.Phase, e.Provider, issueRef, e.AttemptUID)
}
