// Package db hosts the neutral Storage contract — interface, parameter
// structs, sentinel errors, and pure helpers — shared by every backend.
// Concrete implementations live in sibling packages (sqlitestore and
// pgstore); production entry points pick a backend through the
// storeopen DSN dispatcher and hold a db.Storage thereafter.
package db

import (
	"context"
	"iter"
	"time"

	"go.kenn.io/kata/internal/cron"
)

// Storage is the backend-neutral domain API implemented by both SQLite and
// Postgres. Transactions are an implementation detail and never appear here.
// Production entry points hold a db.Storage; backend selection happens
// through the storeopen DSN dispatcher.
type Storage interface {
	ListCronRequests(context.Context, CronRequestList) ([]CronRequest, error)
	ListCronRequestProjects(context.Context) ([]int64, error)
	SweepCronRequests(context.Context, int64, time.Time) (*Event, error)
	RequestCron(context.Context, RequestCronIn) (RequestCronOut, error)
	SetCronProjectPause(context.Context, SetCronProjectPauseIn) (PatchProjectMetadataOut, error)
	ResumeCronJob(context.Context, ResumeCronJobIn) (ResumeCronJobOut, error)
	CronJobControlRead(context.Context, int64, string) (CronJobControlRead, error)
	ListCronJobControlReads(context.Context, int64, bool) ([]CronJobControlRead, error)
	// Local cron grants; the audit event is returned exactly as committed.
	CronAccessPolicy(context.Context, string) (ProjectCronAccessPolicy, error)
	SetCronAccessPolicy(context.Context, ProjectCronAccessPolicy, string) (ProjectCronAccessPolicy, Event, error)
	CronActorAccess(context.Context, string, string) (CronAccess, error)
	// Shared definitions, native recurring delivery and independently attributed execution evidence.
	ObserveCronRun(context.Context, ObserveCronRun) (CronRunObservationResult, error)
	ReapCronRun(context.Context, ReapCronRun) (CronRunObservationResult, error)
	CronRun(context.Context, int64, string) (CronRunView, error)
	ListCronRuns(context.Context, CronRunList) ([]CronRunView, error)
	CronRunStats(context.Context, CronRunStatsQuery) ([]cron.RunStatRow, bool, error)
	PruneCronRuns(context.Context, PruneCronRuns) (CronRunPruneResult, error)
	ValidateCronJob(context.Context, CronValidationInput) (CronValidation, error)
	ValidateCronWorkflow(context.Context, CronValidationInput) (CronValidation, error)
	PutCronJob(context.Context, PutCronJob) (CronJob, []Event, error)
	PutCronWorkflow(context.Context, PutCronWorkflow) (CronWorkflow, Event, error)
	CronJob(context.Context, int64, string) (CronJob, error)
	CronWorkflow(context.Context, int64, string) (CronWorkflow, error)
	CronWorkflowMetadata(context.Context, int64, string) (CronDefinition, error)
	ListCronJobs(context.Context, CronList) ([]CronJob, error)
	ListCronJobVersions(context.Context, CronVersionList) (CronVersionPage, error)
	ListCronWorkflowVersions(context.Context, CronVersionList) (CronVersionPage, error)
	ListAllCronJobs(context.Context, CronAllList) ([]CronFleetJob, error)
	RecurringCronDelivery(context.Context, CronDeliveryQuery, time.Time) ([]CronDeliveryJob, error)
	ListRecurringCronJobs(context.Context, string, int) ([]RecurringCronCandidate, error)
	DispatchRecurringCron(context.Context, DispatchRecurringCronIn) (DispatchRecurringCronOut, error)
	ExplainRecurringCron(context.Context, int64, string, time.Time) (RecurringExplanation, error)
	ListCronWorkflows(context.Context, CronList) ([]CronWorkflow, error)
	ListCronWorkflowCatalog(context.Context, CronList) (CronWorkflowCatalog, error)
	ExportCronJobs(context.Context, ExportFilter) iter.Seq2[CronJobExport, error]
	ExportCronWorkflows(context.Context, ExportFilter) iter.Seq2[CronWorkflowExport, error]
	ExportCronRuns(context.Context, ExportFilter) iter.Seq2[CronRunExport, error]

	// Daemon-owned MCP Events subscriptions with claim fencing.
	ActivateMCPEventSubscription(ctx context.Context, in MCPEventActivation) (MCPEventSubscription, error)
	RefreshMCPEventSubscription(ctx context.Context, in MCPEventRefresh) (MCPEventSubscription, error)
	GetMCPEventSubscription(ctx context.Context, id string) (MCPEventSubscription, error)
	ListMCPEventSubscriptions(ctx context.Context, principalKey string) ([]MCPEventSubscription, error)
	MCPEventConsentExists(ctx context.Context, principalKey, callbackURL string) (bool, error)
	// CountActiveMCPEventSubscriptions counts active rows daemon-wide, for a
	// pre-check before network activity. Activate stays the authoritative check.
	CountActiveMCPEventSubscriptions(ctx context.Context) (int, error)
	ListDueMCPEventSubscriptions(ctx context.Context, now time.Time, limit int) ([]MCPEventSubscription, error)
	// MarkMCPEventSubscriptionsDirty records that new changes concern the
	// given active subscriptions. It is idempotent.
	MarkMCPEventSubscriptionsDirty(ctx context.Context, ids []string) error
	// MCPEventsRematch reads the range of pulled events federation pulls
	// applied since an Events worker last matched them again, and the token
	// AcknowledgeMCPEventsRematch needs.
	MCPEventsRematch(ctx context.Context) (from, through int64, token string, ok bool, err error)
	// AcknowledgeMCPEventsRematch records that a worker matched the range
	// through matchedThrough, only while the record still holds token.
	AcknowledgeMCPEventsRematch(ctx context.Context, token string, matchedThrough int64) (bool, error)
	// UpdateMCPEventCatalogs stores each active subscription's visible-project
	// fingerprint, computed after the archive head observedThrough, and marks
	// the ones whose fingerprint changed dirty. It stores nothing, and reports
	// false, once a change that can alter visibility follows observedThrough.
	UpdateMCPEventCatalogs(ctx context.Context, versions map[string]string, observedThrough int64) (bool, error)
	// ForgetMCPEventCatalogs replaces active subscriptions' fingerprints with
	// mcpevent.CatalogUnknown, so the next update marks them dirty.
	ForgetMCPEventCatalogs(ctx context.Context, ids []string) error
	// MCPEventsScanPosition reads the daemon-wide event position the delivery
	// worker has matched up to; ok is false before the first scan.
	MCPEventsScanPosition(ctx context.Context) (position int64, ok bool, err error)
	// InitializeMCPEventsScanPosition stores head when no position exists and
	// marks every active subscription dirty in the same transaction.
	InitializeMCPEventsScanPosition(ctx context.Context, head int64) (bool, error)
	// AdvanceMCPEventsScanPosition moves the position only from the expected
	// value; false means another worker moved it first.
	AdvanceMCPEventsScanPosition(ctx context.Context, from, to int64) (bool, error)
	// MCPEventsAccessChangesAfter returns up to limit access audit events with
	// ids in (after, through], ordered by id: project policy and team
	// membership changes, which the hidden system project records.
	MCPEventsAccessChangesAfter(ctx context.Context, after, through int64, limit int) ([]Event, error)
	ClaimMCPEventSubscription(ctx context.Context, in MCPEventClaim) (bool, error)
	RenewMCPEventClaim(ctx context.Context, id, incarnation string, generation int64, token string, until time.Time) (bool, error)
	UpdateMCPEventDelivery(ctx context.Context, in MCPEventDeliveryUpdate) (bool, error)
	EndMCPEventSubscription(ctx context.Context, in MCPEventEnd) (MCPEventSubscription, error)
	// ExpireMCPEventSubscriptions ends expired active grants regardless of retry or
	// claim timing, clears pending deliveries, and fences prior workers.
	ExpireMCPEventSubscriptions(ctx context.Context, now time.Time) (int, error)
	PruneEndedMCPEventSubscriptions(ctx context.Context, now time.Time, caps MCPEventRetention) (int, error)
	MCPEventsKeyCheck(ctx context.Context) (value string, ok bool, err error)
	PutMCPEventsKeyCheckIfAbsent(ctx context.Context, value string) (stored string, err error)
	// ImportMCPEventSubscription is a validated insert-or-replace used only by
	// full import and cutover.
	ImportMCPEventSubscription(ctx context.Context, s MCPEventSubscription) error
	// ExportMCPEventSubscriptions streams every subscription for a full
	// backup. A project-scoped filter yields nothing.
	ExportMCPEventSubscriptions(context.Context, ExportFilter) iter.Seq2[MCPEventSubscriptionExport, error]

	ExportRelayState(ctx context.Context) iter.Seq2[ImportRecord, error]
	AcceptRelayDeliveries(ctx context.Context, bindingUID string, batch RelayBatch) (RelayAcceptance, error)
	SetRelayBindingConfig(ctx context.Context, projectID int64, config RelayBindingConfig, expected ...RelayBindingConfig) (FederationBinding, error)
	// CheckRelayProjectLinks reports existing cross-project links for an authorized
	// active project without changing its root pin or enrollment state.
	CheckRelayProjectLinks(ctx context.Context, projectID int64) error
	CreateRelayEnrollment(ctx context.Context, p CreateRelayEnrollmentParams) (CreatedFederationEnrollment, error)
	PendingRelayDeliveries(ctx context.Context, bindingUID, stream string, limit int) ([]RelayEnvelope, error)
	AckRelayDeliveries(ctx context.Context, bindingUID string, epoch int64, stream string, through int64, digest string) error
	RelayAcknowledgedThrough(ctx context.Context, bindingUID string, epoch int64, stream string) (int64, error)
	RewindRelayDeliveries(ctx context.Context, bindingUID string, epoch int64, through int64) (int, error)
	// root acceptance proofs, independent of compactable event history
	RotateRootAuthority(ctx context.Context, transition RootKeyTransition) error
	RootKeyTransitions(ctx context.Context, projectUID string) ([]RootKeyTransition, error)
	PinRootAuthority(ctx context.Context, pin RootKeyPin) error
	RootAuthority(ctx context.Context, projectUID string) (RootKeyPin, error)
	RootAuthorityKey(ctx context.Context, projectUID, keyID string) (RootKeyPin, error)
	RecordRootAttribution(ctx context.Context, enrollmentID int64, event RemoteEvent, signer RootAttributionSigner) (AttributionReceipt, error)
	ApplyUpstreamAttribution(ctx context.Context, pin RootKeyPin, receipt AttributionReceipt) error
	EntityAttribution(ctx context.Context, projectUID, kind, entityUID string) (AttributionReceipt, error)
	AttributionReceiptsAfter(ctx context.Context, projectUID string, epoch, after int64, limit int) ([]AttributionReceipt, error)
	ExportAttribution(ctx context.Context, filter ExportFilter) iter.Seq2[ImportRecord, error]
	// teams and project visibility; intersects other native grants

	CreateTeam(ctx context.Context, name, adminActor string) (Team, Event, error)
	TeamByUID(ctx context.Context, teamUID string) (Team, error)
	ListTeams(ctx context.Context) ([]Team, error)
	DeleteTeam(ctx context.Context, teamUID, adminActor string) (Event, error)
	TeamMembers(ctx context.Context, teamUID string) ([]string, error)
	SetTeamMembership(ctx context.Context, teamUID, actor string, present bool, adminActor string) (Event, error)
	MigrateTeamActor(ctx context.Context, fromActor, toActor, adminActor string) (Event, error)
	ProjectAccessPolicy(ctx context.Context, projectUID string) (ProjectAccessPolicy, error)
	SetProjectAccessPolicy(ctx context.Context, policy ProjectAccessPolicy, adminActor string) (ProjectAccessPolicy, Event, error)
	AccessibleProjectUIDs(ctx context.Context, actor string) ([]string, error)
	ProjectAccessibleToActor(ctx context.Context, actor, projectUID string) (bool, error)
	AllProjectsAccessibleToActor(ctx context.Context, actor string) (bool, error)
	AnonymousProjectAccess(ctx context.Context, projectID int64) (projectUID string, accessible bool, err error)
	AnonymousAccessibleProjectUIDs(ctx context.Context) ([]string, error)
	ProjectAccessRevision(ctx context.Context) (int64, error)
	ProjectAccessTransactionFence(actor string, projectUIDs []string) TransactionFence
	AllProjectsAccessTransactionFence(actor string) TransactionFence
	ExportProjectAccess(ctx context.Context) iter.Seq2[ImportRecord, error]
	// identity / lifecycle
	// PrepareSetupFinished saves or reuses a delivery identity, or reports completion.
	PrepareSetupFinished(ctx context.Context, observed time.Time) (*SetupFinishedDelivery, bool, error)
	CompleteSetupFinished(ctx context.Context, delivery SetupFinishedDelivery) error

	// ClaimScreenView records one installation/screen/UTC-day visit; Release clears a rejected enqueue.
	ClaimScreenView(ctx context.Context, screen, day string) (bool, error)
	ReleaseScreenView(ctx context.Context, screen, day string) error
	InstanceUID() string
	FormerInstanceUIDs(context.Context) ([]string, error)
	RefreshInstanceUID(ctx context.Context) error
	// InstanceCreatedAt reports when InstanceUID was generated, or zero when
	// the instance predates recording it.
	InstanceCreatedAt(ctx context.Context) (time.Time, error)
	SchemaVersion(ctx context.Context) (int, error)
	Path() string
	Close() error
	RetryTransient(ctx context.Context, op func() error) error

	// projects + aliases
	CreateProject(ctx context.Context, name string) (Project, error)
	CreateProjectAndEvent(ctx context.Context, name, actor string) (Project, Event, error)
	CreateProjectWithUID(ctx context.Context, name, projectUID string) (Project, error)
	CreateProjectWithUIDAndEvent(ctx context.Context, name, projectUID, actor string) (Project, Event, error)
	ProjectByID(ctx context.Context, id int64) (Project, error)
	ProjectByName(ctx context.Context, name string) (Project, error)
	ProjectByNameIncludingArchived(ctx context.Context, name string) (Project, error)
	ProjectByUID(ctx context.Context, uid string) (Project, error)
	ProjectByUIDTx(ctx context.Context, tx Transaction, uid string) (Project, error)
	ListProjects(ctx context.Context) ([]Project, error)
	ListProjectsIncludingArchived(ctx context.Context) ([]Project, error)
	ListProjectsIncludingArchivedTx(ctx context.Context, tx Transaction) ([]Project, error)
	RenameProject(ctx context.Context, id int64, name string) (Project, error)
	RenameProjectAndEvent(ctx context.Context, id int64, name, actor string) (Project, *Event, bool, error)
	RemoveProject(ctx context.Context, p RemoveProjectParams) (Project, *Event, error)
	// CountOpenIssues returns the number of open, non-deleted issues for one
	// project without mutating any state. It mirrors the refusal check inside
	// RemoveProject for preflight callers (e.g. the federation leave route,
	// which must reject an archive before detaching).
	CountOpenIssues(ctx context.Context, projectID int64) (int64, error)
	RestoreProject(ctx context.Context, projectID int64, actor string) (Project, *Event, bool, error)
	// HardDeleteProject removes an initialization orphan and returns the
	// reserved reset cursor that invalidates its deleted lifecycle events.
	HardDeleteProject(ctx context.Context, id int64) (resetID int64, err error)
	MergeProjects(ctx context.Context, p MergeProjectsParams) (ProjectMergeResult, error)
	MoveIssueProject(ctx context.Context, in MoveIssueProjectIn) (MoveIssueProjectOut, error)
	PatchProjectMetadata(ctx context.Context, in PatchProjectMetadataIn) (PatchProjectMetadataOut, error)
	DesignateInboxProject(ctx context.Context, in DesignateInboxProjectIn) (DesignateInboxProjectOut, error)
	BatchProjectStats(ctx context.Context) (map[int64]ProjectStats, error)
	BatchProjectAliases(ctx context.Context) (map[int64][]ProjectAlias, error)
	AliasByID(ctx context.Context, id int64) (ProjectAlias, error)
	AliasByIdentity(ctx context.Context, identity string) (ProjectAlias, error)
	AttachAlias(ctx context.Context, projectID int64, identity, kind string) (ProjectAlias, error)
	ReassignAlias(ctx context.Context, aliasID, projectID int64) error
	DetachProjectAlias(ctx context.Context, p DetachAliasParams) (ProjectAlias, *Event, error)
	ProjectAliases(ctx context.Context, projectID int64) ([]ProjectAlias, error)
	LatestAliasForProject(ctx context.Context, projectID int64) (AliasRow, bool, error)

	// issues
	IssuePlanningDates(context.Context, IssuePlanningDatesIn) (IssuePlanningDates, error)
	CreateIssue(ctx context.Context, p CreateIssueParams) (Issue, Event, error)
	IssueByID(ctx context.Context, id int64) (Issue, error)
	IssueByShortID(ctx context.Context, projectID int64, shortID string, include IncludeDeleted) (Issue, error)
	IssueByUID(ctx context.Context, issueUID string, include IncludeDeleted) (Issue, error)
	// IssuesByUIDs applies IssueByUID's filters to a batch, keyed by UID.
	// Unknown, deleted (unless included) and out-of-scope UIDs are omitted.
	IssuesByUIDs(ctx context.Context, issueUIDs []string, include IncludeDeleted) (map[string]Issue, error)
	IssueUIDPrefixMatch(ctx context.Context, prefix string, limit int, include IncludeDeleted) ([]Issue, error)
	ListIssues(ctx context.Context, p ListIssuesParams) ([]Issue, error)
	ListAllIssues(ctx context.Context, p ListAllIssuesParams) ([]Issue, error)
	CountIssues(ctx context.Context, p ListIssuesParams) (int64, error)
	CountAllIssues(ctx context.Context, p ListAllIssuesParams) (int64, error)
	ReadyIssues(ctx context.Context, projectID int64, limit int, filter ReadyIssuesFilter) ([]Issue, error)
	ReadyIssuesGlobal(ctx context.Context, limit int, filter ReadyIssuesFilter) ([]ReadyGlobalIssue, error)
	ChildrenOfIssue(ctx context.Context, parentIssueID int64) ([]Issue, error)
	OpenChildrenOf(ctx context.Context, parentIssueID int64, limit int) ([]Issue, int, error)
	EditIssue(ctx context.Context, p EditIssueParams) (Issue, *Event, bool, error)
	EditIssueAtomic(ctx context.Context, p EditIssueAtomicParams) (EditIssueAtomicResult, error)
	CloseIssue(ctx context.Context, issueID int64, reason, actor, message string, evidence []Evidence) (Issue, *Event, bool, error)
	CloseIssueWithEvents(ctx context.Context, issueID int64, reason, actor, message string, evidence []Evidence) (Issue, []Event, bool, error)
	// CloseIssueGuarded preserves its attempted issue, event batch, and changed
	// result when commit returns an ambiguous error. A caller holding an
	// idempotency lock can compare those events with the persisted receipt.
	CloseIssueGuarded(ctx context.Context, p CloseIssueParams) (Issue, []Event, bool, error)
	ReopenIssue(ctx context.Context, issueID int64, actor string) (Issue, *Event, bool, error)
	ReopenIssueGuarded(ctx context.Context, p ReopenIssueParams) (Issue, *Event, bool, error)
	// SoftDeleteIssue records a non-empty reason on its issue.soft_deleted event.
	SoftDeleteIssue(ctx context.Context, issueID int64, actor, reason string) (Issue, *Event, bool, error)
	RestoreIssue(ctx context.Context, issueID int64, actor string) (Issue, *Event, bool, error)
	PurgeIssue(ctx context.Context, issueID int64, actor string, reason *string) (PurgeLog, error)
	// PurgeProject permanently deletes an archived project and all its
	// project-scoped rows, writing a project_purge_log tombstone. Refuses
	// active (ErrProjectNotArchived) or federated (*ProjectFederatedError)
	// projects; ErrNotFound if the project does not exist. With
	// RetireHubBinding it also accepts a hub project and removes its binding.
	PurgeProject(ctx context.Context, p PurgeProjectParams) (ProjectPurgeLog, error)
	ClaimOwner(ctx context.Context, p ClaimOwnerParams) (ClaimResult, error)
	// ClaimNextReady selects one issue, returns empty, or replays a prior assignment.
	ClaimNextReady(ctx context.Context, projectID int64, p ClaimNextReadyParams) (ClaimResult, error)
	ExpireAssignments(ctx context.Context, p ExpireAssignmentsParams) ([]Event, error)
	UpdateOwner(ctx context.Context, issueID int64, newOwner *string, actor string) (Issue, *Event, bool, error)
	UnassignOwner(ctx context.Context, issueID int64, actor string, expectedOwner *string) (Issue, *Event, bool, error)
	UpdateOwnerGuarded(ctx context.Context, p UpdateOwnerParams) (Issue, *Event, bool, error)
	UpdatePriority(ctx context.Context, issueID int64, newPriority *int64, actor string) (Issue, *Event, bool, error)
	UpdatePriorityGuarded(ctx context.Context, p UpdatePriorityParams) (Issue, *Event, bool, error)
	PatchIssueMetadata(ctx context.Context, in PatchIssueMetadataIn) (PatchIssueMetadataOut, error)
	// ListDueNotificationIssueIDs returns live open issues that may be due at now,
	// or hold an automatic inbox entry that may need cleanup.
	ListDueNotificationIssueIDs(ctx context.Context, now time.Time) ([]int64, error)
	ReconcileDueNotification(ctx context.Context, in ReconcileDueNotificationIn) (ReconcileDueNotificationOut, error)
	// EnsureScheduledReachedFloor stores at as the reached-schedule floor on the
	// first call and returns the stored floor on every call.
	EnsureScheduledReachedFloor(ctx context.Context, at time.Time) (time.Time, error)
	IssueQualifiersByUIDs(ctx context.Context, uids []string) (map[string]IssueQualifier, error)
	PurgeResetCheck(ctx context.Context, afterID, projectID int64) (int64, error)

	// comments
	CreateComment(ctx context.Context, p CreateCommentParams) (Comment, Event, error)
	EditComment(ctx context.Context, p EditCommentParams) (Comment, *Event, bool, error)
	RewriteAuthorIdentity(ctx context.Context, p RewriteAuthorIdentityParams) (RewriteAuthorIdentityResult, error)
	CommentBodyByID(ctx context.Context, id int64) (string, error)
	CommentIssueIDsByUIDs(ctx context.Context, uids []string) (map[string]int64, error)
	CommentsByIssue(ctx context.Context, issueID int64) ([]Comment, error)
	ReadCommentGraph(ctx context.Context, query CommentGraphQuery) (CommentGraphData, error)

	// labels
	AddLabel(ctx context.Context, issueID int64, label, author string) (IssueLabel, error)
	AddLabelAndEvent(ctx context.Context, issueID int64, ev LabelEventParams) (IssueLabel, Event, error)
	RemoveLabel(ctx context.Context, issueID int64, label string) error
	RemoveLabelAndEvent(ctx context.Context, issueID int64, ev LabelEventParams) (Event, error)
	// ChangeLabelsAndEvents removes p.Remove, then adds p.Add, in one transaction.
	// Each label that actually changes emits one issue.unlabeled or issue.labeled
	// event; absent removes and already-attached adds are skipped silently. An
	// invalid add label returns ErrLabelInvalid and rolls back every change;
	// remove labels are not validated, so callers check them with ValidLabel.
	// Returns the issue's labels after the change (sorted, non-nil) and the
	// emitted events in order.
	ChangeLabelsAndEvents(ctx context.Context, issueID int64, p ChangeLabelsParams) ([]string, []Event, error)
	HasLabel(ctx context.Context, issueID int64, label string) (bool, error)
	LabelByEndpoints(ctx context.Context, issueID int64, label string) (IssueLabel, error)
	LabelCounts(ctx context.Context, projectID int64) ([]LabelCount, error)
	LabelsByIssue(ctx context.Context, issueID int64) ([]IssueLabel, error)
	LabelsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64][]string, error)
	// LiveClaimsByIssues returns the unreleased claims of the given issues in
	// ProjectID, keyed by issue ID, in one statement. Like ClaimStatusReadOnly
	// it never expires a timed claim or writes; callers compare ExpiresAt
	// themselves. Empty input returns an empty map without a query.
	LiveClaimsByIssues(ctx context.Context, projectID int64, issueIDs []int64) (map[int64]IssueClaim, error)
	// EffectiveCloseMessages returns, per issue UID, the message of the
	// issue.closed event the closed status of that issue of ProjectID still
	// rests on, in one statement. An issue reopened since, never closed, or
	// whose status a sync, import or restatement changed after its last close
	// is absent.
	// Empty input returns an empty map without a query.
	EffectiveCloseMessages(ctx context.Context, projectID int64, issueUIDs []string) (map[string]string, error)
	LabelsForIssue(ctx context.Context, issueID int64) ([]string, error)

	// links
	CreateLink(ctx context.Context, p CreateLinkParams) (Link, error)
	CreateLinkAndEvent(ctx context.Context, p CreateLinkParams, ev LinkEventParams) (Link, Event, error)
	DeleteLinkByID(ctx context.Context, linkID int64) error
	DeleteLinkAndEvent(ctx context.Context, link Link, ev LinkEventParams) (Event, error)
	LinkByID(ctx context.Context, id int64) (Link, error)
	LinkByEndpoints(ctx context.Context, fromIssueID, toIssueID int64, linkType string) (Link, error)
	LinksByIssue(ctx context.Context, issueID int64) ([]Link, error)
	ParentOf(ctx context.Context, childIssueID int64) (Link, error)
	RelationshipsByIssues(ctx context.Context, issueIDs []int64) (map[int64]IssueRelationships, error)
	ParentShortIDsByIssues(ctx context.Context, issueIDs []int64) (map[int64]string, error)
	// LinkedIssuesByIDs applies IssueByID's filters to a batch, keyed by ID.
	// Unknown and out-of-scope IDs are omitted.
	LinkedIssuesByIDs(ctx context.Context, issueIDs []int64) (map[int64]LinkedIssue, error)
	// LinkedChildrenByIssues applies ChildrenOfIssue's filters to a batch of
	// parents, keyed by parent ID, with each parent's children in ID order.
	LinkedChildrenByIssues(ctx context.Context, parentIssueIDs []int64) (map[int64][]LinkedIssue, error)

	// recurrences
	CreateRecurrence(ctx context.Context, in CreateRecurrenceIn) (Recurrence, Event, error)
	CreateRecurrenceForIssue(ctx context.Context, in CreateRecurrenceForIssueIn) (CreateRecurrenceForIssueOut, error)
	GetRecurrenceByID(ctx context.Context, id int64) (Recurrence, error)
	GetRecurrenceByUID(ctx context.Context, recUID string) (Recurrence, error)
	ListRecurrencesByProject(ctx context.Context, projectID int64) ([]Recurrence, error)
	PatchRecurrence(ctx context.Context, in PatchRecurrenceIn) (PatchRecurrenceOut, error)
	SoftDeleteRecurrence(ctx context.Context, in SoftDeleteRecurrenceIn) (Event, error)
	MaterializeNext(ctx context.Context, recurrenceID int64, afterKey, actor string) (MaterializeNextOut, error)

	// events / idempotency / close-throttle
	EventsAfter(ctx context.Context, p EventsAfterParams) ([]Event, error)
	EventsByUIDs(ctx context.Context, projectID int64, uids []string) ([]Event, error)
	EventsInWindow(ctx context.Context, p EventsInWindowParams) ([]Event, error)
	MaxEventID(ctx context.Context) (int64, error)
	MaxLocalOriginEventID(ctx context.Context, projectID int64) (int64, error)
	MaxFederationBaselineEventID(ctx context.Context, projectID, sinceEventID int64) (int64, error)
	// AcquireIdempotencyLock serializes one project/key mutation decision until
	// the returned release function runs. Implementations must coordinate every
	// daemon that can write the same backend, not only goroutines in one server.
	AcquireIdempotencyLock(ctx context.Context, projectID int64, key string) (release func() error, err error)
	LookupIdempotency(ctx context.Context, projectID int64, key string, since time.Time) (*IdempotencyMatch, error)
	LookupIssueMutationIdempotency(ctx context.Context, projectID int64, eventType, key string, since time.Time) (*IdempotencyMatch, error)
	// LookupIssueMutationIdempotencyByIssue follows one stable issue identity
	// across project moves, including receipts written before soft deletion.
	LookupIssueMutationIdempotencyByIssue(ctx context.Context, issueUID, eventType, key string, since time.Time) (*IdempotencyMatch, error)
	// LookupCommentIdempotency scopes comment keys by issue UID so a committed
	// receipt survives a later project move without making keys global.
	LookupCommentIdempotency(ctx context.Context, issueUID, key string, since time.Time) (*CommentIdempotencyMatch, error)
	InsertCloseThrottledEvent(ctx context.Context, issueID int64, actor string, payload CloseThrottledPayload) (Event, error)
	RecentSiblingCloses(ctx context.Context, parentIssueID, excludeIssueID int64, actor string, since time.Time) ([]Event, error)
	RecentSameMessageClose(ctx context.Context, parentIssueID, excludeIssueID int64, actor, normalizedMessage string, since time.Time) (*Event, error)

	// search
	SearchComments(ctx context.Context, p SearchFTSParams, hits []SearchCandidate) error
	SearchFTS(ctx context.Context, p SearchFTSParams) ([]SearchCandidate, error)
	// SearchFTSAny finds at least one query term in title and body documents only
	// for look-alike checks. Comments don't contribute candidates, scores, or MatchedIn flags.
	// With TitleQuery on stores of 5k+ issues, SQLite can retrieve title matches
	// that can reach the similarity threshold, ordered by similarity score then
	// ID, with Score holding that similarity (title overlap alone with
	// TitleOnly). Where that lookup does not apply (a non-ASCII title, a title
	// with no word to filter on, a rarest title word too frequent to walk, more
	// than Limit warnings or 200 eligible titles) it uses BM25 ranking and
	// Score is that relevance. Limit and match flags apply to both paths.
	SearchFTSAny(ctx context.Context, p SearchFTSParams) ([]SearchCandidate, error)

	// embeddings (semantic search)
	// ListIssueContent returns live issues in live projects (soft-deleted
	// issues are excluded — the feed's content is sent to the embedding
	// endpoint, and deletion must stop that outbound flow) with id >
	// afterID, ordered by id ascending, at most limit rows. It feeds the
	// vector mirror.
	ListIssueContent(ctx context.Context, afterID int64, limit int) ([]IssueContent, error)
	// Only live comments outside spoke projects can reach the provider.
	// The batch lookup rechecks the same projection at dispatch.
	ListCommentContent(ctx context.Context, afterID int64, limit int) ([]CommentContent, error)
	CommentContentByUIDs(ctx context.Context, uids []string) ([]CommentContent, error)

	// import support
	ImportBatch(ctx context.Context, p ImportBatchParams) (ImportBatchResult, []Event, error)
	UpsertImportMapping(ctx context.Context, p ImportMappingParams) (ImportMapping, error)
	ImportMappingBySource(ctx context.Context, projectID int64, source, objectType, externalID string) (ImportMapping, error)
	ImportMappingsByProjectSource(ctx context.Context, projectID int64, source string) ([]ImportMapping, error)
	ImportCommentMappingsByIssue(ctx context.Context, issueID int64) ([]ImportMapping, error)
	ImportReplay(ctx context.Context, recs []ImportRecord, opts ImportOptions) error

	// external root bridges
	CreateExternalRootBinding(ctx context.Context, p CreateExternalRootBindingParams) (ExternalRootBinding, Event, error)
	ExternalRootBindingByIssue(ctx context.Context, issueID int64) (ExternalRootBinding, error)
	ExternalRootBindingByID(ctx context.Context, bindingID int64) (ExternalRootBinding, error)
	ExternalRootBindingByExternalKey(ctx context.Context, connectorInstance, externalRootKey string) (ExternalRootBinding, error)
	ListDueExternalRootBindings(ctx context.Context, now, staleBefore time.Time, limit int) ([]ExternalRootBinding, error)
	ClaimExternalRootBinding(ctx context.Context, bindingID int64, token string, now, staleBefore time.Time) (ExternalRootBinding, bool, error)
	ClaimExternalRootBindingForManualReconcile(ctx context.Context, bindingID int64, token string, now, staleBefore time.Time) (ExternalRootBinding, bool, error)
	ClaimExternalRootBindingForManualAction(ctx context.Context, bindingID int64, token string, now, staleBefore time.Time) (ExternalRootBinding, bool, error)
	RenewExternalRootClaim(ctx context.Context, bindingID int64, token string, at time.Time) (ExternalRootBinding, error)
	ReleaseExternalRootClaim(ctx context.Context, bindingID int64, token string) (ExternalRootBinding, error)
	RecordExternalRootSuccess(ctx context.Context, p ExternalRootSuccessParams) (ExternalRootBinding, error)
	RecordExternalRootError(ctx context.Context, p ExternalRootErrorParams) (ExternalRootBinding, error)
	ApplyExternalRootProjection(ctx context.Context, p ExternalRootProjectionParams) (Issue, *Event, bool, error)
	ApplyExternalFieldProjection(ctx context.Context, p ExternalFieldProjectionParams) (Issue, *Event, bool, error)
	UpsertExternalCommentProjection(ctx context.Context, p ExternalCommentProjectionParams) (Comment, *Event, bool, error)
	EnsureExternalRootLifecycleRequest(ctx context.Context, p ExternalCommentProjectionParams) (Comment, []Event, bool, error)
	PauseExternalRootBinding(ctx context.Context, p ExternalRootActionParams) (ExternalRootBinding, Event, error)
	ResumeExternalRootBinding(ctx context.Context, p ExternalRootActionParams) (ExternalRootBinding, Event, error)
	UnbindExternalRootBinding(ctx context.Context, p ExternalRootActionParams) (ExternalRootBinding, Event, error)
	SetPendingExternalComment(ctx context.Context, p SetPendingExternalCommentParams) (ExternalRootBinding, error)
	ClearPendingExternalComment(ctx context.Context, p ClearPendingExternalCommentParams) (ExternalRootBinding, Event, error)
	ListExternalFieldMappings(ctx context.Context, connectorInstance string) ([]ExternalFieldMapping, error)
	UpsertExternalFieldMapping(ctx context.Context, p ExternalFieldMappingParams) (ExternalFieldMapping, error)
	UnmapExternalField(ctx context.Context, connectorInstance, kataField string) (ExternalFieldMapping, error)
	ExternalFieldStates(ctx context.Context, bindingID int64) ([]ExternalFieldState, error)
	UpsertExternalFieldState(ctx context.Context, p ExternalFieldStateParams) (ExternalFieldState, *Event, error)
	ResolveExternalFieldConflict(ctx context.Context, p ResolveExternalFieldConflictParams) (ExternalFieldState, Event, error)

	// GitHub sync
	UpsertIssueSyncBinding(ctx context.Context, p UpsertIssueSyncBindingParams) (IssueSyncBinding, error)
	IssueSyncBindingByProjectProvider(ctx context.Context, projectID int64, provider string) (IssueSyncBinding, error)
	IssueSyncStatusByBinding(ctx context.Context, bindingID int64) (IssueSyncStatus, error)
	DisableIssueSyncBindingByID(ctx context.Context, bindingID int64) (IssueSyncBinding, error)
	IssueSyncBindingByID(ctx context.Context, bindingID int64) (IssueSyncBinding, error)
	NextIssueSyncDue(ctx context.Context, provider string, staleBefore time.Time) (time.Time, error)
	ListDueIssueSyncBindings(ctx context.Context, provider string, now, staleBefore time.Time, limit int) ([]IssueSyncBinding, error)
	ClaimIssueSyncBinding(ctx context.Context, bindingID int64, provider string, now, staleBefore time.Time) (IssueSyncBinding, bool, error)
	RenewIssueSyncClaim(ctx context.Context, bindingID int64, startedAt, now time.Time) error
	RecordIssueSyncSuccess(ctx context.Context, p IssueSyncSuccessParams) (IssueSyncStatus, error)
	RecordIssueSyncError(ctx context.Context, p IssueSyncErrorParams) (IssueSyncStatus, error)
	RefreshIssueSyncBinding(ctx context.Context, p IssueSyncBindingUpdateParams) (IssueSyncBinding, error)

	// API tokens / system project
	EnsureSystemProject(ctx context.Context) error
	SystemProject(ctx context.Context) (Project, error)
	CreateAPIToken(ctx context.Context, p CreateAPITokenParams) (APIToken, Event, error)
	RevokeAPIToken(ctx context.Context, id int64, adminActor string) (APIToken, Event, error)
	ResolveAPIToken(ctx context.Context, plaintext string) (APIToken, error)
	ListAPITokens(ctx context.Context) ([]APIToken, error)
	IssueScopedTokenTransactionFence(admitted APIToken) TransactionFence
	APITokenByID(context.Context, int64) (APIToken, error)
	IssueScopedMembers(context.Context, APITokenScope) ([]Issue, error)
	IssueInScope(context.Context, APITokenScope, ...int64) (bool, error)

	// claims
	AcquireClaim(ctx context.Context, p AcquireClaimParams) (LeaseResult, error)
	RenewClaim(ctx context.Context, p RenewClaimParams) (LeaseResult, error)
	ReleaseClaim(ctx context.Context, p ReleaseClaimParams) (LeaseResult, error)
	ForceReleaseClaim(ctx context.Context, p ForceReleaseClaimParams) (LeaseResult, error)
	ClaimStatus(ctx context.Context, projectID int64, issueRef string, now time.Time) (ClaimStatus, error)
	ClaimStatusReadOnly(ctx context.Context, projectID int64, issueRef string, now time.Time) (ClaimStatus, error)
	EnqueuePendingClaim(ctx context.Context, p PendingClaimParams) (PendingClaimRequest, error)
	ResolvePendingClaim(ctx context.Context, requestUID string, claim IssueClaim) error
	RejectPendingClaim(ctx context.Context, requestUID, reason string, now time.Time) error
	ClaimCleanupRequests(ctx context.Context, projectID int64) ([]string, error)
	FinishClaimCleanup(ctx context.Context, requests []string) error
	ListPendingClaimRequests(ctx context.Context, projectID int64, limit int) ([]PendingClaimRequest, error)
	ListPendingClaimRequestsForIssue(ctx context.Context, projectID int64, issueUID string, limit int) ([]PendingClaimRequest, error)
	CountLiveClaims(ctx context.Context, projectID int64) (int64, error)
	CountPendingClaims(ctx context.Context, projectID int64) (int64, error)
	MarkPendingClaimAttempt(ctx context.Context, requestUID, lastError string, now time.Time) error
	MarkPendingClaimAccepted(ctx context.Context, requestUID, lastError string, now time.Time) error
	ClaimStatusRefreshError(ctx context.Context, projectID int64, issueUID string) (ClaimStatusRefreshError, error)
	MarkClaimStatusRefreshError(ctx context.Context, projectID int64, issueUID string, statusCode int, lastError string, now time.Time) error
	ClearClaimStatusRefreshError(ctx context.Context, projectID int64, issueUID string) error
	UpsertClaimCache(ctx context.Context, claim IssueClaim) error
	ApplyClaimStatus(ctx context.Context, projectID int64, issueUID string, status ClaimStatus) error
	CheckClaimGate(ctx context.Context, p ClaimGateParams) error
	ExpireTimedClaims(ctx context.Context, now time.Time, limit int) ([]Event, error)
	ExpireTimedClaimsForProject(ctx context.Context, projectID int64, now time.Time, limit int) ([]Event, error)
	UnresolvedClaimViolationsForIssue(ctx context.Context, projectID int64, issueUID string, limit int) ([]ClaimViolationSummary, int64, error)
	UnresolvedClaimViolationsForProject(ctx context.Context, projectID int64, limit int) ([]ClaimViolationSummary, int64, error)

	// federation: bindings + sync status + quarantines
	ListFederationBindings(ctx context.Context) ([]FederationBinding, error)
	FederationBindingByProject(ctx context.Context, projectID int64) (FederationBinding, error)
	RebindFederationBinding(ctx context.Context, p RebindFederationBindingParams) (FederationBinding, error)
	FederationSyncStatusByProject(ctx context.Context, projectID int64) (FederationSyncStatus, error)
	RecordFederationSyncPullStarted(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationSyncPullSuccess(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationHeldPullSuccess(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationSyncPushStarted(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationSyncPushSuccess(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationSyncReset(ctx context.Context, projectID int64, at time.Time) error
	RecordFederationSyncError(ctx context.Context, projectID int64, syncErr error, at time.Time) error
	ClearFederationSyncError(ctx context.Context, projectID int64) error
	RecordFederationQuarantine(ctx context.Context, p RecordFederationQuarantineParams) (FederationQuarantine, error)
	ActiveFederationQuarantine(ctx context.Context, projectID int64, direction FederationQuarantineDirection) (FederationQuarantine, error)
	ActiveFederationQuarantinesByProject(ctx context.Context, projectID int64) ([]FederationQuarantine, error)
	CountActiveFederationEnrollments(ctx context.Context, projectID int64) (int64, error)
	SkipFederationQuarantine(ctx context.Context, p SkipFederationQuarantineParams) (FederationQuarantine, error)
	RetryFederationQuarantine(ctx context.Context, p RetryFederationQuarantineParams) (FederationQuarantine, error)
	UpsertFederationBinding(ctx context.Context, b FederationBinding) (FederationBinding, error)
	IsFederationRetainedProject(ctx context.Context, uid string) (bool, error)
	// LocallyMovedIssues lists issues that moved from the project to another
	// local project outside federation. Syncing the project leaves them there.
	LocallyMovedIssues(ctx context.Context, projectID int64) ([]LocallyMovedIssue, error)
	LeaveFederationReplica(ctx context.Context, projectID int64) (LeaveFederationResult, error)
	AdoptProjectIntoFederation(ctx context.Context, p AdoptProjectIntoFederationParams) (AdoptProjectIntoFederationResult, error)
	AdvanceFederationPullCursor(ctx context.Context, projectID, nextCursor int64) error
	ReconcileLocalFederationEcho(ctx context.Context, projectID int64, ev RemoteEvent) (bool, error)
	InsertRemoteEvent(ctx context.Context, projectID int64, ev RemoteEvent) (bool, error)
	InsertRemoteEvents(ctx context.Context, projectID int64, events []RemoteEvent) ([]bool, error)
	ReadFederation(ctx context.Context, params FederationReadParams) (FederationReadResult, error)
	EnableProjectFederation(ctx context.Context, projectID int64, actor string) (FederationBinding, error)
	RefreshProjectFederationBaseline(ctx context.Context, projectID int64, actor string) (FederationBinding, bool, error)
	MaterializeFederatedProject(ctx context.Context, projectID int64) error
	ResetFederatedProject(ctx context.Context, projectID, replayHorizonEventID, pullCursorEventID int64) error

	// federation: enrollments
	CreateFederationEnrollment(ctx context.Context, p CreateFederationEnrollmentParams) (CreatedFederationEnrollment, error)
	CreateProjectFederationEnrollment(ctx context.Context, p CreateFederationEnrollmentParams) (CreatedFederationEnrollment, error)
	FindActiveFederationEnrollment(ctx context.Context, p ActiveFederationEnrollmentParams) (FederationEnrollment, error)
	RotateFederationEnrollment(ctx context.Context, p CreateFederationEnrollmentParams) (CreatedFederationEnrollment, error)
	SetFederationSpokeName(context.Context, string, string) error
	ListFederationSpokeNames(context.Context) (map[string]string, error)
	ListFederationEnrollments(ctx context.Context) ([]FederationEnrollment, error)
	ListProjectFederationEnrollments(ctx context.Context, projectID int64) ([]FederationEnrollment, error)
	RevokeFederationEnrollment(ctx context.Context, id int64) error
	AuthorizeFederationToken(ctx context.Context, token string, projectID int64, capability string) (FederationEnrollment, error)
	FederationEnrollmentTransactionFence(enrollment FederationEnrollment, projectID int64, capability string) TransactionFence

	// export (JSONL)
	ExportMeta(ctx context.Context) iter.Seq2[MetaKV, error]
	ExportProjects(ctx context.Context, f ExportFilter) iter.Seq2[ProjectExport, error]
	ExportProjectAliases(ctx context.Context, f ExportFilter) iter.Seq2[AliasExport, error]
	ExportIssueSyncBindings(ctx context.Context, f ExportFilter) iter.Seq2[IssueSyncBindingExport, error]
	ExportIssueSyncStatus(ctx context.Context, f ExportFilter) iter.Seq2[IssueSyncStatusExport, error]
	ExportRecurrences(ctx context.Context, f ExportFilter) iter.Seq2[RecurrenceExport, error]
	ExportIssues(ctx context.Context, f ExportFilter) iter.Seq2[IssueExport, error]
	ExportComments(ctx context.Context, f ExportFilter) iter.Seq2[CommentExport, error]
	ExportIssueLabels(ctx context.Context, f ExportFilter) iter.Seq2[IssueLabelExport, error]
	ExportLinks(ctx context.Context, f ExportFilter) iter.Seq2[LinkExport, error]
	ExportImportMappings(ctx context.Context, f ExportFilter) iter.Seq2[ImportMappingExport, error]
	ExportExternalFieldMappings(ctx context.Context, f ExportFilter) iter.Seq2[ExternalFieldMappingExport, error]
	ExportExternalRootBindings(ctx context.Context, f ExportFilter) iter.Seq2[ExternalRootBindingExport, error]
	ExportExternalFieldStates(ctx context.Context, f ExportFilter) iter.Seq2[ExternalFieldStateExport, error]
	ExportFederationBindings(ctx context.Context, f ExportFilter) iter.Seq2[FederationBindingExport, error]
	ExportFederationSyncStatus(ctx context.Context, f ExportFilter) iter.Seq2[FederationSyncStatusExport, error]
	ExportFederationQuarantine(ctx context.Context, f ExportFilter) iter.Seq2[FederationQuarantineExport, error]
	ExportFederationEnrollments(ctx context.Context, f ExportFilter) iter.Seq2[FederationEnrollmentExport, error]
	ExportIssueClaims(ctx context.Context, f ExportFilter) iter.Seq2[IssueClaimExport, error]
	ExportPendingClaimRequests(ctx context.Context, f ExportFilter) iter.Seq2[PendingClaimRequestExport, error]
	ExportEvents(ctx context.Context, f ExportFilter) iter.Seq2[EventExport, error]
	ExportPurgeLog(ctx context.Context, f ExportFilter) iter.Seq2[PurgeLogExport, error]
	ExportProjectPurgeLog(ctx context.Context, f ExportFilter) iter.Seq2[ProjectPurgeLogExport, error]
	ExportSequences(ctx context.Context) iter.Seq2[SequenceExport, error]

	// federation: push + ingest
	PendingFederationPushEvents(ctx context.Context, projectID int64, originInstanceUID string, afterID int64, limit int) ([]Event, error)
	KeepFederationEventLocal(ctx context.Context, projectID, eventID int64) (bool, error)
	KeepFederationDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error)
	HasKeptFederationEvents(ctx context.Context, projectID int64) (bool, error)
	KeepFederationCommentDependentLocal(ctx context.Context, projectID, eventID int64) (bool, error)
	FederationKeptIssue(ctx context.Context, projectID int64, issueUID string) (bool, error)
	PendingFederationPushStats(ctx context.Context, projectID int64, originInstanceUID string, afterID int64) (int64, int64, error)
	AdvanceFederationPushCursor(ctx context.Context, projectID, nextCursor int64) error
	// AcknowledgeFederationPush advances the push cursor. It also deletes this
	// home's own adoption snapshots that the hub acknowledged without storing
	// and rebuilds the project from the remaining history, all in one
	// transaction. It changes nothing and returns ErrFederationPushAwaitsPull
	// while the home has no other history of one of those issues.
	AcknowledgeFederationPush(ctx context.Context, projectID, nextCursor int64, supersededEventUIDs []string) error
	// AcknowledgeFederationPushEvents records specific local-origin events as
	// accepted by the hub and advances the monotonic push cursor only through
	// consecutive acknowledged events, keeping any earlier unresolved events
	// pending.
	AcknowledgeFederationPushEvents(ctx context.Context, projectID int64, eventUIDs []string) error
	// IsFederationEventAcknowledged reports whether an event in ProjectID is
	// already accepted on the hub (through the push cursor, an out-of-order
	// acknowledgement marker, or a pulled remote event), excluding locally
	// retained events and unpushed former-instance events.
	IsFederationEventAcknowledged(ctx context.Context, projectID int64, eventUID string) (bool, error)
	EnableFederationPush(ctx context.Context, projectID int64, cursor int64) (FederationBinding, error)
	// DisableFederationPushWhenSettled turns push off for a direct spoke
	// binding in the same transaction that proves no local-origin event above
	// the push cursor, no live claim held by this replica, no open claim
	// request, and no cron run still running as the bound actor remains.
	// Otherwise it changes nothing and returns ErrFederationPushPending,
	// ErrFederationClaimsHeld, or ErrFederationRunsActive. An enabled binding
	// whose project has an active external root binding returns
	// ErrExternalRootFederationConflict, as UpsertFederationBinding does for a
	// read-only spoke. A binding whose push is already off is returned
	// unchanged once the same claim and cron run checks pass.
	DisableFederationPushWhenSettled(ctx context.Context, projectID int64, originInstanceUID string) (FederationBinding, error)
	// ReplaceFederationBoundActorWhenSettled changes a direct spoke binding's
	// bound actor from fromActor to toActor under the same settled checks,
	// with pending push checked only while push is on. It returns the binding
	// unchanged when it already has toActor and ErrFederationBoundActorChanged
	// when it has neither actor.
	ReplaceFederationBoundActorWhenSettled(ctx context.Context, projectID int64, originInstanceUID, fromActor, toActor string) (FederationBinding, error)
	ResetFederatedProjectIfNoPendingPush(ctx context.Context, projectID, replayHorizonEventID, pullCursorEventID int64, originInstanceUID string, pushCursorEventID int64) error
	IngestFederationEvents(ctx context.Context, p FederationIngestParams) (FederationIngestResult, error)

	// federation: relay reset & backup recovery
	CreateRelayReset(ctx context.Context, bindingUID string, signer RootAttributionSigner, opts ...RelayResetCreateOptions) (RelayResetCheckpoint, error)
	InstallRelayReset(ctx context.Context, bindingUID string, manifest RootResetManifest, snapshot RootResetSnapshot, translation RelayResetTranslation, opts ...RelayResetInstallOptions) error
	RelayBindingCursorState(ctx context.Context, bindingUID string, epoch int64) (RelayCursorState, error)
	RelayOutboxDigestAt(ctx context.Context, bindingUID, stream string, epoch, sequence int64) (string, bool, error)
	RelayRootRollbackState(ctx context.Context, q RelayRootRollbackQuery) (RelayRootRollbackInfo, error)
	RelayRootRollbackActive(ctx context.Context, projectUID string) (bool, error)
	RewindRelayArtifactDeliveries(ctx context.Context, bindingUID string, epoch int64, through int64) (int, error)
	RelayCheckpointMetadata(ctx context.Context, projectUID string) (RelayCheckpointMeta, error)
	RecordRelayCheckpointOmissions(ctx context.Context, projectID int64, projectUID, bindingUID string, epoch int64, checkpointReceiptUIDs map[string]struct{}) (bool, error)
	RecordRelayPendingReplacementRootEpoch(ctx context.Context, projectUID string, minRootEpoch int64) error
	RelayPendingReplacementRootEpoch(ctx context.Context, projectUID string) (int64, error)

	// federation: per-task relay push holds
	ActiveRelayPushHolds(ctx context.Context, bindingUID string) ([]RelayPushHold, error)
	HoldRelayPushQuarantine(ctx context.Context, p HoldRelayPushQuarantineParams) (FederationQuarantine, RelayPushHold, error)
	AbsorbHeldRelayOutboxEvents(ctx context.Context, projectID int64, bindingUID string, epoch int64) (int, error)
	HasSendableRelayOutboxEvents(ctx context.Context, bindingUID string, epoch int64) (bool, error)
	ReopenedRelayIssuesAfter(ctx context.Context, bindingUID string, epoch int64, afterSeq int64, closedIssues []string) (RelayTrailingReopenSpan, error)
	DeferRelayOutboxGroup(ctx context.Context, bindingUID string, epoch int64, seedSubjects []string) (int, error)
}

// ParentLinkReplacementStorage is implemented by native stores that can swap
// a parent link and emit its unlink/link events atomically.
type ParentLinkReplacementStorage interface {
	ReplaceParentAndEvents(context.Context, ReplaceParentAndEventsParams) (ReplaceParentAndEventsResult, error)
}
