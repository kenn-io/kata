package db

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors exposed by the Storage contract. The daemon and CLI match
// these with errors.Is; new sentinels live here so impl files stay method-only.

// Issue/project core sentinels.
var (
	// ErrNotFound is returned when a referenced row does not exist (or has
	// been soft-deleted and the lookup did not opt in to deleted rows).
	ErrNotFound = errors.New("not found")

	// ErrOpenChildren is returned when closing a parent issue while it still
	// has open child issues.
	ErrOpenChildren = errors.New("issue has open children")

	// ErrIssueProjectChanged is returned when a guarded mutation finds that
	// its issue moved after the caller resolved the project-scoped route.
	ErrIssueProjectChanged = errors.New("issue project changed")

	// ErrRecurrenceEffectsForbidden refuses an otherwise-valid close before
	// it can update recurrence state or create an unscoped next occurrence.
	ErrRecurrenceEffectsForbidden = errors.New("recurrence effects are forbidden")

	// ErrNoFields is returned by EditIssue when no field changes are
	// requested.
	ErrNoFields = errors.New("no fields to update")

	// ErrInitialLinkTargetNotFound is returned when CreateIssue's InitialLink
	// references a target issue that does not exist (in any project) or is
	// soft-deleted.
	ErrInitialLinkTargetNotFound = errors.New("initial link target not found")

	// ErrInitialLinkInvalidType is returned when CreateIssue's InitialLink
	// names a relation other than "parent_of".
	ErrInitialLinkInvalidType = errors.New("invalid initial link type")

	// ErrAlreadyAssigned is returned by ClaimOwner when another actor already
	// owns the issue and Force=false.
	ErrAlreadyAssigned = errors.New("already assigned")

	// ErrOwnerMismatch is returned by guarded unassign when the current owner
	// does not match the caller's expected owner.
	ErrOwnerMismatch = errors.New("owner mismatch")
)

// EditIssueAtomic sentinels.
var (
	// ErrParentMismatch is returned by EditIssueAtomic when RemoveParent's
	// asserted number does not match the current parent (including the
	// no-parent case). Surfaced by the handler as 409 parent_mismatch.
	ErrParentMismatch = errors.New("parent mismatch")

	// ErrParentCycle is returned when set_parent would create a cycle in the
	// parent graph (the new parent is already a descendant of the issue under
	// edit). Surfaced by the handler as 400 validation.
	ErrParentCycle = errors.New("parent cycle")
)

// MaxParentDepth bounds every parent-chain ancestor walk: the storage
// cycle guard that runs inside link-mutation transactions and the daemon's
// parent --replace pre-flight. The walks MUST share one cap. If the
// pre-flight tolerated deeper chains than the transactional guard, a
// replace on a deep valid chain would pass pre-flight, unlink the old
// parent, then fail the guard — leaving the issue parentless.
const MaxParentDepth = 1024

// Link sentinels.
var (
	// ErrLinkExists is returned when CreateLink tries to add a duplicate edge.
	ErrLinkExists = errors.New("link already exists")
	// ErrParentAlreadySet is returned when CreateLink would set a second parent
	// on a child.
	ErrParentAlreadySet = errors.New("parent already set")
	// ErrSelfLink is returned when CreateLink would link an issue to itself.
	ErrSelfLink = errors.New("self-link not allowed")
)

// Label sentinels.
var (
	// ErrLabelExists is returned by AddLabel when the (issue, label) pair is
	// already present.
	ErrLabelExists = errors.New("label already attached")
	// ErrLabelInvalid is returned when a label string fails validation.
	ErrLabelInvalid = errors.New("invalid label")
)

// Recurrence sentinels.
var (
	// ErrInvalidRecurrence is returned when a recurrence rule fails validation.
	ErrInvalidRecurrence = errors.New("invalid recurrence")
)

// Project archive / alias / merge sentinels.
var (
	// ErrAliasExists is returned when an alias identity is already attached.
	ErrAliasExists = errors.New("alias already attached")

	// ErrProjectAlreadyArchived is returned when RemoveProject is called on a
	// project whose deleted_at is already set.
	ErrProjectAlreadyArchived = errors.New("project already archived")

	// ErrProjectNotArchived is returned when a project is not archived but purge requires it.
	ErrProjectNotArchived = errors.New("project is not archived")

	// ErrProjectHasOpenIssues is returned when RemoveProject is called without
	// Force on a project that still has at least one open, non-deleted issue.
	ErrProjectHasOpenIssues = errors.New("project has open issues")

	// ErrAliasIsLast is returned when DetachProjectAlias is called without
	// Force on the only remaining alias for a project.
	ErrAliasIsLast = errors.New("alias is the last alias for its project")

	// ErrProjectNameExists is returned when a rename asks for a name that
	// another active or archived project holds.
	ErrProjectNameExists = errors.New("project name already exists")

	// ErrProjectMergeSameProject is returned when source and target are the
	// same project row.
	ErrProjectMergeSameProject = errors.New("cannot merge a project into itself")

	// ErrProjectMergeImportMappingCollision is returned when a project move or
	// merge would violate the target's source identity uniqueness.
	ErrProjectMergeImportMappingCollision = errors.New("project merge import mapping collision")

	// ErrProjectMergeArchivedSource is returned when MergeProjects is asked
	// to merge from a project that's been archived via RemoveProject (#24).
	ErrProjectMergeArchivedSource = errors.New("source project is archived")

	// ErrProjectMergeArchivedTarget is returned when the target project is
	// archived.
	ErrProjectMergeArchivedTarget = errors.New("target project is archived")

	// ErrProjectMergeFederationBinding is returned when either side of a
	// project merge has a federation binding.
	ErrProjectMergeFederationBinding = errors.New("project merge federation binding")

	// ErrProjectMergeLeftFederationTarget is returned when merging a project
	// into an unbound project that has left federation.
	ErrProjectMergeLeftFederationTarget = errors.New("cannot merge a project into a shared project after leaving federation")

	// ErrFederationProjectIdentityRequired prevents deleting a former identity
	// that another joined project still needs for portable event envelopes.
	ErrFederationProjectIdentityRequired = errors.New("project identity is required by federation history")

	// ErrProjectMergeIssueSyncBinding is returned when either side of a
	// project merge has an issue sync binding.
	ErrProjectMergeIssueSyncBinding = errors.New("project merge issue sync binding")

	// ErrProjectMergeAccessPolicy is returned when a source project restricted
	// to teams would merge into a target with a different access policy.
	ErrProjectMergeAccessPolicy = errors.New("project merge access policy")

	// ErrProjectMergeCronPassover is returned when a source job's discard
	// cutoff is unreadable, so the merge could not carry it to the target.
	ErrProjectMergeCronPassover = errors.New("project merge cron passover")
)

// CronPassoverMergeError names the unreadable source cutoff that refused a
// merge: one job's cutoff, or the project-wide cutoff that applies to it.
type CronPassoverMergeError struct {
	SourceProject string
	JobUID        string
	ProjectWide   bool
}

func (e *CronPassoverMergeError) Error() string {
	if e.ProjectWide {
		return fmt.Sprintf("project %s has an invalid project-wide discard cutoff", e.SourceProject)
	}
	return fmt.Sprintf("job %s in project %s has an invalid discard cutoff", e.JobUID, e.SourceProject)
}

// Unwrap lets callers match ErrProjectMergeCronPassover.
func (e *CronPassoverMergeError) Unwrap() error { return ErrProjectMergeCronPassover }

// CronPauseMergeError refuses a merge from a project whose cron is paused into
// one whose cron is not, because the source's enabled jobs would start.
type CronPauseMergeError struct {
	SourceProject string
	TargetProject string
}

func (e *CronPauseMergeError) Error() string {
	return fmt.Sprintf("cron is paused in project %s but not in project %s, so the merge would start its enabled jobs", e.SourceProject, e.TargetProject)
}

// Issue sync sentinels.
var (
	// ErrIssueSyncNotEnabled is returned when issue sync state is required
	// but the project has no enabled binding.
	ErrIssueSyncNotEnabled = errors.New("issue sync not enabled")

	// ErrIssueSyncAlreadyRunning is returned when a sync claim finds a
	// non-stale in-flight run.
	ErrIssueSyncAlreadyRunning = errors.New("issue sync already running")

	// ErrIssueSyncProjectAlreadyBound is returned when a project is already
	// bound to a different source for the same provider.
	ErrIssueSyncProjectAlreadyBound = errors.New("issue sync provider already bound to another source")

	// ErrIssueSyncSourceInUse is returned when another binding on the project
	// already has the source key. Import mappings name a source by project and
	// source key only, so two bindings cannot share one.
	ErrIssueSyncSourceInUse = errors.New("another issue sync binding on this project already uses this source")

	// ErrIssueSyncFederationBinding is returned when issue sync conflicts with
	// a federation spoke binding. Issue sync may run on federation hubs.
	ErrIssueSyncFederationBinding = errors.New("issue sync federation binding")
)

// Import sentinel.
var (
	// ErrImportValidation is returned by ImportBatch when the request fails
	// validation (missing fields, bad status, unresolved link target).
	ErrImportValidation = errors.New("invalid import")
)

// Claim sentinels.
var (
	// ErrClaimRequired reports that an issue mutation needs a live claim.
	ErrClaimRequired = errors.New("claim required")
	// ErrClaimDenied reports that another holder owns the relevant claim.
	ErrClaimDenied = errors.New("claim denied")
	// ErrClaimNotHeld reports release or renew by a non-holder.
	ErrClaimNotHeld = errors.New("claim not held")
	// ErrClaimExpired reports that the caller's matching timed claim is stale.
	ErrClaimExpired = errors.New("claim expired")
	// ErrClaimValidation reports an invalid claim request or state transition.
	ErrClaimValidation = errors.New("claim validation")
	// ErrExternalRootValidation reports an invalid root-binding state transition.
	ErrExternalRootValidation = errors.New("external root validation")
	// ErrExternalRootIssueAlreadyBound reports an existing active binding for an issue.
	ErrExternalRootIssueAlreadyBound = errors.New("issue already has an external root binding")
	// ErrExternalRootAlreadyBound reports an existing active binding for an external root.
	ErrExternalRootAlreadyBound = errors.New("external root already bound")
	// ErrExternalRootClaimLost refuses a mutation by a missing or stale claim token.
	ErrExternalRootClaimLost = errors.New("external root claim lost")
	// ErrExternalRootClaimActive refuses an operator mutation that would race a live bridge worker.
	ErrExternalRootClaimActive = errors.New("external root claim is active")
	// ErrExternalRootIssueSyncConflict refuses binding content managed by project issue sync.
	ErrExternalRootIssueSyncConflict = errors.New("issue sync owns issue content")
	// ErrExternalRootFederationConflict refuses a read-only federation transition that would strand an active binding.
	ErrExternalRootFederationConflict = errors.New("active external root binding prevents read-only federation")
	// ErrExternalRootContentOwned refuses a local title/body mutation while an active external-root binding owns that content.
	ErrExternalRootContentOwned = errors.New("external root owns issue title and body")
	// ErrExternalCommentContentOwned refuses a local edit to a comment projected by an active external-root binding.
	ErrExternalCommentContentOwned = errors.New("external root owns comment body")
	// ErrExternalCommentPending reports that another uncertain outbound comment is unresolved.
	ErrExternalCommentPending = errors.New("external comment resolution pending")
	// ErrExternalFieldMappingValidation reports an unusable bidirectional field descriptor.
	ErrExternalFieldMappingValidation = errors.New("external field mapping validation")
	// ErrExternalFieldNotConflicted reports resolution of a field without a current conflict.
	ErrExternalFieldNotConflicted = errors.New("external field is not conflicted")
	// ErrPendingClaimNotAuthoritative reports that a pending claim cannot authorize work.
	ErrPendingClaimNotAuthoritative = errors.New("pending claim not authoritative")
)

// Federation sentinels.
var (
	// ErrFederationEnrollmentTokenConflict reports replay of an enrollment token
	// whose persisted grant differs from the requested grant or is revoked.
	ErrFederationEnrollmentTokenConflict = errors.New("federation enrollment token conflict")
	// ErrRelayRootChanged reports that the project's active root key changed
	// after the relay handshake was prepared; the peer must enroll again.
	ErrRelayRootChanged = errors.New("relay root key changed since the handshake")

	// ErrRemoteEventHashMismatch reports a remote event whose advertised content
	// hash does not match the portable event fields.
	ErrRemoteEventHashMismatch = errors.New("remote event content hash mismatch")

	// ErrRemoteEventConflict reports a duplicate remote event UID with different
	// content than the row already stored locally.
	ErrRemoteEventConflict = errors.New("remote event uid conflict")

	// ErrFederatedReadOnly is returned when a local mutation targets an enabled
	// spoke replica whose local writes are not available for that operation.
	ErrFederatedReadOnly = errors.New("federated spoke project is read-only")

	// ErrFederatedSpokeUnsupported is joined with ErrFederatedReadOnly for Phase 2
	// operations that remain hub-only even when a spoke is push-enabled.
	ErrFederatedSpokeUnsupported = errors.New("federated spoke operation unsupported")

	// ErrRecurringHubRequired identifies native recurring definition writes on a
	// spoke. It is joined with the existing federation refusal sentinels.
	ErrRecurringHubRequired = errors.New("native recurring jobs are created and edited on the project's owning hub")

	// ErrFederatedMoveUnsupported is returned when a move involves any federated
	// project. Cross-project federated move semantics need a separate design.
	ErrFederatedMoveUnsupported = errors.New("federated project move unsupported")
	// ErrFederatedMoveIntoLeftProject is returned when moving a task into an
	// unbound project that has left federation.
	ErrFederatedMoveIntoLeftProject = errors.New("cannot move tasks into a shared project after leaving federation")
	// ErrFederatedMoveUnsharedHistory identifies local-only history blocking a move.
	ErrFederatedMoveUnsharedHistory = errors.New("project has retained local events after rejoin")

	// ErrFederationMoveSourceUnauthorized reports missing or invalid source credential proof.
	ErrFederationMoveSourceUnauthorized = errors.New("federated move source authority missing")

	// ErrFederationResetBlockedByPendingPush is returned when a federation reset
	// is blocked because there are pending push events.
	ErrFederationCrossProjectBoundary = errors.New("cross-project links involving a relayed project are unsupported")

	ErrFederationResetBlockedByDownstream = errors.New("federation change blocked by active downstream enrollments")

	ErrFederationResetBlockedByPendingPush = errors.New("federation reset blocked by pending push")

	// ErrFederationPushQuarantined reports that the federation push channel is
	// quarantined.
	ErrFederationPushQuarantined = errors.New("federation push quarantined")

	ErrFederationPullQuarantined = errors.New("federation pull quarantined")

	// Relay delivery cannot be discarded by advancing the legacy push cursor.
	ErrRelayQuarantineSkipUnsupported = errors.New("relay quarantine requires retry after compatible recovery; skip is unsupported")

	// ErrFederationPushPending is returned when push cannot be turned off
	// because local-origin events still wait for the hub to accept them.
	ErrFederationPushPending = errors.New("federation push has local changes the hub has not accepted")

	// ErrFederationClaimsHeld is returned when push cannot be turned off
	// because this replica still holds a live claim or has a claim request
	// waiting for the hub.
	ErrFederationClaimsHeld = errors.New("federation replica holds live claims or pending claim requests")

	// ErrFederationRunsActive is returned when a spoke's bound actor still has
	// a running cron run, which a later observation must continue as the same
	// actor.
	ErrFederationRunsActive = errors.New("federation replica has unfinished cron runs")

	// ErrFederationBoundActorChanged is returned when a binding's bound actor
	// is neither the expected old actor nor the requested new one.
	ErrFederationBoundActorChanged = errors.New("federation bound actor changed")

	// ErrFederationResetBlockedByQuarantine is returned when a federation reset
	// cannot proceed due to an active quarantine.
	ErrFederationResetBlockedByQuarantine = errors.New("federation reset blocked by quarantine")

	// ErrRelayResetRequiresRootProof refuses legacy cursor-only reset of a
	// negotiated replica; only a verified root checkpoint may replace it.
	ErrRelayResetRequiresRootProof = errors.New("relay reset requires a verified root checkpoint")

	// ErrFederationResetBlockedByExternalRoot is returned when reset would destroy external-root binding history.
	ErrFederationResetBlockedByExternalRoot = errors.New("federation reset blocked by external root history")

	// ErrFederationQuarantineRetryUnsupportedDirection is returned when retry is
	// requested for a legacy non-push quarantine. Negotiated relay quarantine
	// retries preserve the exact retained hop identities in either direction.
	ErrFederationQuarantineRetryUnsupportedDirection = errors.New("federation quarantine retry unsupported direction")

	// ErrFederationIngestValidation is returned by IngestFederationEvents when a
	// batch fails validation.
	ErrFederationIngestValidation = errors.New("federation ingest validation")

	// ErrFederationNotSpoke is returned when a leave is attempted on a project
	// whose binding is not a spoke (e.g. a hub).
	ErrFederationNotSpoke = errors.New("federation binding is not a spoke")

	// ErrFederationRebindConflict is returned when the current binding endpoint
	// or hub identity no longer matches an endpoint rebind's source snapshot.
	ErrFederationRebindConflict = errors.New("federation rebind conflict")

	// ErrFederationProjectNotEmpty requires explicit adoption of local data.
	ErrFederationProjectNotEmpty = errors.New("federation attachment requires an empty project")
)

// LinkServerMismatchError identifies projects that cannot sync a link. From is
// a spoke project of the link, and To is the project the message asks to
// connect to From's hub. Neither field gives the link direction.
type LinkServerMismatchError struct {
	From, To string
}

func (e *LinkServerMismatchError) Error() string {
	return fmt.Sprintf("can't link: connect project %s to the same server as %s first", e.To, e.From)
}

func (e *LinkServerMismatchError) Unwrap() error {
	return ErrFederatedReadOnly
}

// LinkTargetNotFoundError carries the requested issue row id (globally unique
// since storage v16) when an add-edge or set-parent operation references an
// issue that doesn't exist. Wraps ErrNotFound so existing errors.Is checks
// keep working.
type LinkTargetNotFoundError struct {
	Number int64
}

func (e *LinkTargetNotFoundError) Error() string {
	return fmt.Sprintf("link target #%d not found", e.Number)
}

func (e *LinkTargetNotFoundError) Unwrap() error { return ErrNotFound }

// LinkTargetArchivedError is returned when an add-side link mutation (an
// initial link, an atomic-edit add or set-parent, or a standalone link
// insert) resolves a target whose project is archived inside the mutation
// transaction. Removals never raise it: existing links to archived projects
// stay removable. Handlers gate the same condition before the transaction;
// this catches an archival that commits between that preflight and the
// insert. ShortID and Project name the target for the API message.
type LinkTargetArchivedError struct {
	Number  int64
	ShortID string
	Project string
}

func (e *LinkTargetArchivedError) Error() string {
	return fmt.Sprintf("link target %s#%s is in archived project %q", e.Project, e.ShortID, e.Project)
}

// ProjectHasOpenIssuesError carries the open-issue count alongside the
// sentinel error so handlers can format the refusal message with the actual
// number ("3 open issues remain").
type ProjectHasOpenIssuesError struct {
	OpenIssues int64
}

func (e *ProjectHasOpenIssuesError) Error() string {
	return fmt.Sprintf("%v: %d", ErrProjectHasOpenIssues, e.OpenIssues)
}

func (e *ProjectHasOpenIssuesError) Unwrap() error { return ErrProjectHasOpenIssues }

// ProjectFederatedError reports that a project still has a federation binding
// and must be detached before it can be purged.
type ProjectFederatedError struct {
	Role FederationRole
}

func (e *ProjectFederatedError) Error() string {
	return fmt.Sprintf("project is federated (role=%s)", e.Role)
}

// ProjectMergeUIDCollisionError identifies the existing object that prevents
// a project snapshot from being merged into the target.
type ProjectMergeUIDCollisionError struct {
	Kind string
	UID  string
}

func (e *ProjectMergeUIDCollisionError) Error() string {
	return fmt.Sprintf("project merge refused: %s UID %q already exists", e.Kind, e.UID)
}

// ProjectMergeImportMappingCollision identifies one import mapping identity
// that already exists on the target project.
type ProjectMergeImportMappingCollision struct {
	Source     string
	ExternalID string
	ObjectType string
}

// ProjectMergeImportMappingCollisionError carries the import mapping
// identities that blocked a project move or merge.
type ProjectMergeImportMappingCollisionError struct {
	Mappings []ProjectMergeImportMappingCollision
}

func (e *ProjectMergeImportMappingCollisionError) Error() string {
	parts := make([]string, 0, len(e.Mappings))
	for _, m := range e.Mappings {
		parts = append(parts, fmt.Sprintf("%s/%s/%s", m.Source, m.ObjectType, m.ExternalID))
	}
	return fmt.Sprintf("%v: %s", ErrProjectMergeImportMappingCollision, strings.Join(parts, ", "))
}

func (e *ProjectMergeImportMappingCollisionError) Unwrap() error {
	return ErrProjectMergeImportMappingCollision
}

// RecurrencePinnedError is returned by MoveIssueProject when the issue
// is part of a recurrence series (recurrence_id IS NOT NULL).
type RecurrencePinnedError struct{}

func (e *RecurrencePinnedError) Error() string {
	return "cannot move: issue is part of a recurrence series"
}

// NativeRecurringParentPinnedError is returned when an issue move would
// separate a native recurring job from its bound parent.
type NativeRecurringParentPinnedError struct{}

func (e *NativeRecurringParentPinnedError) Error() string {
	return "cannot move: issue is the parent of a native recurring job"
}

// RevisionConflictError reports that a caller's IfMatchRev does not match the
// current revision of the guarded record.
type RevisionConflictError struct {
	CurrentRevision int64
}

func (e *RevisionConflictError) Error() string {
	return fmt.Sprintf("revision conflict: current revision is %d", e.CurrentRevision)
}

// ContentRevisionConflictError reports that a caller's expected content
// revision does not match the issue's current title/body revision.
type ContentRevisionConflictError struct {
	CurrentContentRevision int64
}

func (e *ContentRevisionConflictError) Error() string {
	return fmt.Sprintf("content revision conflict: current content revision is %d", e.CurrentContentRevision)
}

// MetadataGuardConflictError reports that a per-key metadata condition did
// not match the value read inside the mutation transaction.
type MetadataGuardConflictError struct {
	Key string
}

func (e *MetadataGuardConflictError) Error() string {
	return fmt.Sprintf("metadata guard failed for key %q", e.Key)
}

// ErrIssueSyncBindingChanged means an enable snapshot is no longer current.
var ErrIssueSyncBindingChanged = errors.New("issue sync binding changed during validation")

// FederationProjectNotEnrolledCode is the hub's API error code for
// FederationProjectNotEnrolledError.
const FederationProjectNotEnrolledCode = "federation_project_not_enrolled"

// FederationProjectNotEnrolledError reports pushed work that touches an issue
// whose current project has no matching push enrollment for this spoke and
// actor. The route credential is valid; only the other project's grant is
// missing, revoked, or bound to a different spoke or actor. The error may
// name an issue the spoke already holds, but not the project it has not joined.
type FederationProjectNotEnrolledError struct {
	IssueUID string
	Err      error
}

func (e *FederationProjectNotEnrolledError) Error() string {
	if e.IssueUID == "" {
		return "This spoke needs push access to the affected issue's project with the same actor"
	}
	return fmt.Sprintf("issue %s now belongs to a project where this spoke has no push enrollment with the same actor", e.IssueUID)
}

func (e *FederationProjectNotEnrolledError) Unwrap() error { return e.Err }

// ExternalRootHolderError identifies the issue that owns a tracker issue's history.
type ExternalRootHolderError struct {
	IssueID int64
}

func (e *ExternalRootHolderError) Error() string { return ErrExternalRootAlreadyBound.Error() }
func (e *ExternalRootHolderError) Unwrap() error { return ErrExternalRootAlreadyBound }
