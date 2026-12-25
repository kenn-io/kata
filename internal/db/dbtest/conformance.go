// Package dbtest provides backend-neutral behavioral checks for db.Storage
// implementations. Backend packages supply only a fresh-store factory and an
// explicit list of temporary parity gaps.
package dbtest

import (
	"context"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest/adoption"
	"go.kenn.io/kata/internal/db/dbtest/beadslinks"
	"go.kenn.io/kata/internal/db/dbtest/claimnext"
)

// Backend configures one conformance run. Open must return a fresh store for
// every subtest. ExpectedFailures is an exact xfail manifest: a listed
// scenario must fail with the configured error, and unexpectedly passing it
// fails the suite until the stale entry is removed.
type Backend struct {
	Name                                string
	SearchIndexesEmoji                  bool
	Open                                func(t *testing.T) db.Storage
	OpenSame                            func(t *testing.T, store db.Storage) db.Storage
	InstallExternalRootClock            func(db.Storage, func() time.Time) func()
	InstallRelayHistoryFullScanObserver func(db.Storage, func()) func()
	OpenWithRelayCheckpointCapacity     func(t *testing.T, capacity int64) db.Storage
	SeedLegacyPendingClaim              func(context.Context, db.Storage, string) error
	SeedClaimViolation                  func(context.Context, db.Storage, db.Project, db.Issue, string, jsontext.Value) error
	SeedUnsupportedFederationEvent      func(context.Context, db.Storage, db.Project, string) error
	// DetachEventIssueID clears an event's local issue row ID so it names its
	// subject by UID alone, as a relayed or detached-replica event does.
	DetachEventIssueID             func(context.Context, db.Storage, int64) error
	BackdateCommentCreated         func(context.Context, db.Storage, int64, time.Time) error
	InstallEnrollmentInsertFailure func(context.Context, db.Storage) (func() error, error)
	InstallEnrollmentRotationStage func(db.Storage, func(context.Context) error) func()
	SetArtifactStagingExpiry       func(ctx context.Context, store db.Storage, projectUID, digest, expiry string) error
	ArtifactStagingExpiry          func(ctx context.Context, store db.Storage, projectUID, digest string) (*string, error)
	// InstallRelayAckRowCounter counts every federation_relay_outbox row that an
	// acknowledgement UPDATE matches from installation until remove runs.
	InstallRelayAckRowCounter         func(ctx context.Context, store db.Storage) (count func(context.Context) (int64, error), remove func() error, err error)
	InstallImportMappingUpdateCounter func(ctx context.Context, store db.Storage) (count func(context.Context, string) (int64, error), remove func() error, err error)
	// LegacyAPITokenLookup runs the token lookup of the release before
	// read-only tokens on the backend's tables: the active row whose
	// token_hash equals the given plain sha256 hex digest, with no access
	// check. It reports whether such a row exists.
	LegacyAPITokenLookup func(ctx context.Context, store db.Storage, plainDigest string) (id int64, found bool, err error)
	// SetAPITokenHash overwrites a stored token digest, to seed a row whose
	// digest and access disagree.
	SetAPITokenHash  func(ctx context.Context, store db.Storage, id int64, hash string) error
	ExpectedFailures map[string]error
	// Parallel is how many scenarios may hold a store at once. Zero or one
	// runs them one at a time. Each scenario uses its own database, so the
	// limit protects shared resources such as a server's connection slots.
	Parallel int
}

type scenario struct {
	name           string
	methods        []string
	run            func(t *testing.T, store db.Storage) error
	runWithBackend func(t *testing.T, store db.Storage, backend Backend) error
}

var storageScenarios = []scenario{
	{name: "live claims by issues", methods: []string{"CreateProject", "CreateIssue", "AcquireClaim", "ReleaseClaim", "LiveClaimsByIssues"}, run: checkLiveClaimsByIssues},
	{name: "effective close messages", methods: []string{"CreateProject", "CreateIssue", "CloseIssue", "ReopenIssue", "MoveIssueProject", "UpsertIssueSyncBinding", "UpsertImportMapping", "ClaimIssueSyncBinding", "InsertRemoteEvent", "EffectiveCloseMessages"}, run: checkEffectiveCloseMessages},
	{name: "comment display", run: checkCommentDisplay},
	{name: "comment display moved export", runWithBackend: checkCommentDisplayMovedExport},
	{name: "event teammate", runWithBackend: checkEventTeammate},
	{name: "event transcript", runWithBackend: CheckEventTranscript},
	{name: "cron access backup", runWithBackend: checkCronAccessBackup},
	{name: "cron access export snapshot", methods: []string{"ExportProjectAccess", "MergeProjects", "SetCronAccessPolicy"}, runWithBackend: checkCronAccessExportSnapshot},
	{name: "cron access merge caller", methods: []string{"MergeProjects"}, run: checkCronAccessMergeCaller},
	{name: "cron access team deletion", run: checkCronAccessTeamDeletion},
	{name: "cron access project lifecycle", run: checkCronAccessProjectLifecycle},
	{name: "cron access adoption local", run: checkCronAccessAdoptionLocal},
	{name: "cron access legacy ingest", run: checkCronAccessLegacyIngest},
	{name: "cron access relay ingest", run: checkCronAccessRelayIngest},
	{name: "cron access policy", methods: []string{"CronAccessPolicy", "SetCronAccessPolicy", "CronActorAccess"}, run: checkCronAccessPolicy},
	{name: "cron access concurrent CAS", run: checkCronAccessConcurrentCAS},
	{name: "cron access corruption", run: checkCronAccessCorruption},
	{name: "cron access mutations", run: checkCronAccessMutations},
	{name: "cron definition editors", methods: []string{"AdoptProjectIntoFederation", "PutCronJob", "PutCronWorkflow", "CronJob", "CronWorkflow", "ListCronJobs", "ListCronWorkflows", "CronJobControlRead", "ListCronJobControlReads"}, run: checkCronDefinitionEditors},
	{name: "cron definition editor retained history", methods: []string{"InsertRemoteEvent", "MaterializeFederatedProject", "CronJob", "CronWorkflow"}, runWithBackend: checkCronDefinitionEditorHistory},
	{name: "cron fleet reads", methods: []string{"CreateProject", "PutCronJob", "ObserveCronRun", "ListCronRuns", "ListAllCronJobs", "RemoveProject"}, run: checkCronFleetReads},
	{name: "former instance identities", methods: []string{"ImportReplay", "FormerInstanceUIDs", "ExportMeta", "ExportEvents"}, runWithBackend: checkFormerInstanceIdentities},
	{name: "argv compatibility stored reads", methods: []string{"CreateProject", "PutCronWorkflow", "CronWorkflow", "CronWorkflowMetadata", "ListCronWorkflows", "ListCronWorkflowCatalog", "PutCronJob", "ObserveCronRun"}, runWithBackend: checkArgvCompatStoredReads},
	{name: "argv retained materialization", methods: []string{"CreateProject"}, runWithBackend: checkArgvCompatRetainedMaterialization},
	{name: "argv pull null workflow shape", methods: []string{"CreateProject", "EnableProjectFederation", "PutCronWorkflow", "ReadFederation"}, run: checkArgvCompatPullNullShape},
	{name: "argv compatibility remote rollback", methods: []string{"CreateProject", "EnableProjectFederation", "UpsertFederationBinding", "FederationBindingByProject", "EventsByUIDs", "MaxEventID", "InsertRemoteEvents", "IngestFederationEvents"}, run: checkArgvCompatRemoteRollback},
	{name: "argv owner restore supported winner", runWithBackend: checkArgvOwnerRestoreSupportedWinner},
	{name: "argv job workflow admission", runWithBackend: checkArgvJobWorkflowAdmission},
	{name: "argv snapshot held revision", methods: []string{"CreateProject", "PutCronWorkflow", "PutCronJob", "ObserveCronRun", "EventsByUIDs", "CronWorkflow", "ListCronWorkflows", "ListCronWorkflowCatalog"}, runWithBackend: checkArgvSnapshotHeldRevision},
	{name: "argv projection repair", methods: []string{"CreateProject"}, runWithBackend: checkArgvProjectionRepair},
	{name: "argv federation negotiation and reset protection", methods: []string{"CreateProject", "EnableProjectFederation", "PutCronWorkflow", "PutCronJob", "ReadFederation", "IngestFederationEvents", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"}, runWithBackend: checkArgvNegotiationAndResetProtection},
	{name: "restored unsupported workflow catalog", methods: []string{"CreateProject", "PutCronWorkflow", "ImportReplay", "ProjectByUID", "CronWorkflow", "EventsByUIDs", "ListCronWorkflows", "ListCronWorkflowCatalog"}, runWithBackend: checkRestoredUnsupportedWorkflowCatalog},
	{name: "recurring delivery durable scan", run: checkRecurringDeliveryDurableScan},
	{name: "recurring delivery status", methods: []string{"RecurringCronDelivery"}, run: checkRecurringDeliveryStatus},
	{name: "recurring delivery evidence", runWithBackend: checkRecurringDeliveryEvidence},
	{name: "attachment close evidence", methods: []string{"CloseIssueGuarded", "PatchIssueMetadata", "EventsByUIDs"}, run: checkAttachmentCloseEvidence},
	{name: "close verification fence", methods: []string{"CloseIssueGuarded", "PatchIssueMetadata", "CreateComment", "SoftDeleteIssue", "PurgeIssue", "PurgeResetCheck", "MoveIssueProject", "RewriteAuthorIdentity", "CreateLinkAndEvent", "AddLabel", "EnableProjectFederation", "IngestFederationEvents"}, run: checkCloseVerificationFence},
	{name: "search paths", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "SearchFTS", "SearchFTSAny"}, run: checkSearchPaths},
	{name: "search CJK", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "CloseIssue", "SearchFTS"}, runWithBackend: checkSearchCJK},
	{name: "search tokenizer words", methods: []string{"CreateProject", "CreateIssue", "SearchFTS", "SearchFTSAny", "SearchComments"}, runWithBackend: checkSearchTokenizerWords},
	{name: "cron definition versions", methods: []string{"ListCronJobVersions", "ListCronWorkflowVersions"}, run: checkCronDefinitionVersions},
	{name: "cron definition versions snapshots", run: checkCronDefinitionVersionsSnapshots},
	{name: "cron definition versions corruption merge", run: checkCronDefinitionVersionsCorruptionMerge},
	{name: "cron definition versions without current row", methods: []string{"PutCronWorkflow", "ListCronJobVersions", "ListCronWorkflowVersions"}, run: checkCronDefinitionVersionsWithoutCurrentRow},
	{name: "cron request reads", methods: []string{"ListCronRequests"}, run: checkCronRequestReads},
	{name: "cron request sweep", methods: []string{"ListCronRequestProjects", "SweepCronRequests"}, run: checkCronRequestSweep},
	{name: "cron requests", methods: []string{"RequestCron"}, runWithBackend: checkCronRequests},
	{name: "cron control reads", methods: []string{"CronJobControlRead", "ListCronJobControlReads", "ResumeCronJob", "PutCronJob", "CreateProject", "CreateIssue"}, runWithBackend: checkCronControlReads},
	{name: "cron job last run", methods: []string{"CronJobControlRead", "ListCronJobControlReads", "ListAllCronJobs", "ObserveCronRun", "PutCronJob", "CreateProject"}, run: checkCronJobLastRun},
	{name: "cron enabled deleted parent", run: checkCronEnabledDeletedParent},
	{name: "cron enabled adapter target", methods: []string{"CreateIssue", "CreateProject", "CronJob", "MoveIssueProject", "PutCronJob"}, run: checkCronEnabledAdapterTarget},
	{name: "cron project pause", methods: []string{"SetCronProjectPause", "PatchProjectMetadata", "DispatchRecurringCron", "ObserveCronRun", "AdoptProjectIntoFederation", "FederationBindingByProject", "MaxEventID", "ProjectByID"}, runWithBackend: checkCronProjectPause},
	{name: "cron passover import", methods: []string{"ImportReplay", "CronJobControlRead", "DispatchRecurringCron", "CreateProject", "CreateIssue", "PutCronJob", "IssueByUID", "ProjectByUID"}, runWithBackend: checkCronPassoverImport},
	{name: "cron passover", methods: []string{"DispatchRecurringCron", "CreateProject", "CreateIssue", "PutCronJob", "IssueByID", "ListIssues", "ChildrenOfIssue"}, runWithBackend: checkCronPassover},
	{name: "cron discard resume", methods: []string{"ResumeCronJob", "SetCronProjectPause", "PutCronJob", "CronJob", "ProjectByID", "CreateProject"}, runWithBackend: checkCronDiscardResume},
	{name: "cron discard relay", methods: []string{"ResumeCronJob", "PutCronJob", "PutCronWorkflow", "CreateProject", "CreateProjectWithUID", "EnableProjectFederation", "PinRootAuthority", "UpsertFederationBinding", "CreateAPIToken", "CreateRelayEnrollment", "SetRelayBindingConfig", "PendingRelayDeliveries", "AcceptRelayDeliveries", "AckRelayDeliveries", "CronJob", "ProjectByID"}, runWithBackend: checkCronDiscardRelay},
	{name: "cron passover merge", methods: []string{"DispatchRecurringCron", "CreateProject", "CreateIssue", "PutCronJob", "IssueByID", "ProjectByID", "CloseIssue", "ReopenIssue", "ResumeCronJob", "MergeProjects", "ChildrenOfIssue", "CronJob"}, runWithBackend: checkCronPassoverMerge},
	{name: "cron control ingress", methods: []string{"CreateProject", "UpsertFederationBinding", "IngestFederationEvents", "ProjectByID", "PinRootAuthority", "SetRelayBindingConfig", "CreateAPIToken", "CreateRelayEnrollment", "AcceptRelayDeliveries"}, run: checkCronControlIngress},
	{name: "setup finished delivery", methods: []string{"PrepareSetupFinished", "CompleteSetupFinished", "SystemProject", "CloseIssue", "SoftDeleteIssue", "RemoveProject"}, runWithBackend: checkSetupFinishedDelivery},
	{name: "IssuePublishPendingDetails", runWithBackend: checkIssuePublishPendingDetails},
	{name: "IssuePublishFederatedLifecycle", runWithBackend: checkIssuePublishFederatedLifecycle},
	{name: "IssuePublishKnownRemoteMappingFence", runWithBackend: checkIssuePublishKnownRemoteMappingFence},

	{name: "IssuePublishLifecycleFence", runWithBackend: checkIssuePublishLifecycleFence},
	{name: "IssuePublishCrossProviderPending", run: checkIssuePublishCrossProviderPending},
	{name: "IssuePublishLifecycleRace", runWithBackend: checkIssuePublishLifecycleRace},
	{name: "IssuePublishLifecycleAllowsRecovery", runWithBackend: checkIssuePublishLifecycleAllowsRecovery},
	{name: "IssuePublishExportIsolation", runWithBackend: checkIssuePublishExportIsolation},
	{name: "IssuePublishReplayAuthority", runWithBackend: checkIssuePublishReplayAuthority},

	{name: "IssuePublishMappedDuringPending", runWithBackend: checkIssuePublishMappedDuringPending},
	{name: "IssuePublishOwnership", runWithBackend: checkIssuePublishOwnership},

	{name: "IssuePublishConfigRecovery", runWithBackend: checkIssuePublishConfigRecovery},
	{name: "IssuePublishModeChangeDiscardsIntent", runWithBackend: checkIssuePublishModeChangeDiscardsIntent},
	{name: "IssuePublishFederationAdoption", runWithBackend: checkIssuePublishFederationAdoption},
	{name: "IssuePublishMoveDestination", runWithBackend: checkIssuePublishMoveDestination},
	{name: "IssuePublishMovePendingBaseline", runWithBackend: checkIssuePublishMovePendingBaseline},
	{name: "IssuePublishEditDuringCreate", runWithBackend: checkIssuePublishEditDuringCreate},
	{name: "IssuePublishPreflightContent", runWithBackend: checkIssuePublishPreflightContent},
	{name: "IssuePublishTickTickRecoveryStatus", runWithBackend: checkIssuePublishTickTickRecoveryStatus},
	{name: "IssuePublishStatusOnlyImportRecordsSourceVersion", runWithBackend: checkIssuePublishStatusOnlyImportRecordsSourceVersion},
	{name: "IssuePublishInputFences", runWithBackend: checkIssuePublishInputFences},
	{name: "IssuePublishConcurrentClaim", runWithBackend: checkIssuePublishConcurrentClaim},

	{name: "IssuePublishResolve", runWithBackend: checkIssuePublishResolve},
	{name: "IssuePublishDisabledAdoption", runWithBackend: checkIssuePublishDisabledAdoption},

	{name: "IssuePublishAttach", runWithBackend: checkIssuePublishAttach},
	{name: "IssuePublishRemoteClose", runWithBackend: checkIssuePublishRemoteClose},
	{name: "IssuePublishFederatedMove", runWithBackend: checkIssuePublishFederatedMove},
	{name: "IssuePublishUnrelatedFederatedEdit", runWithBackend: checkIssuePublishUnrelatedFederatedEdit},
	{name: "IssuePublishLegacyAliasCollision", runWithBackend: checkIssuePublishLegacyAliasCollision},
	{name: "IssuePublishImportFence", runWithBackend: checkIssuePublishImportFence},
	{name: "IssuePublishConflict", runWithBackend: checkIssuePublishConflict},

	{name: "IssuePublishFederatedIntent", runWithBackend: checkIssuePublishFederatedIntent},
	{name: "IssuePublishRejectsUnobservedRemote", runWithBackend: checkIssuePublishRejectsUnobservedRemote},
	{name: "IssuePublishTransitions", runWithBackend: checkIssuePublishTransitions},
	{name: "comment graph project access", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "MoveIssueProject", "ReadCommentGraph"}, run: checkCommentGraphProjectAccess},
	{name: "recurring adoption snapshots", run: checkRecurringAdoptionSnapshots},
	{name: "recurring tombstone adoption", run: checkRecurringTombstoneAdoption},
	{name: "recurring adoption refusal", run: checkRecurringAdoptionRefusal},
	{name: "recurring moved child adoption refusal", methods: []string{"CreateProject", "CreateIssue", "PutCronJob", "DispatchRecurringCron", "IssueByUID", "MoveIssueProject", "AdoptProjectIntoFederation", "EnableProjectFederation", "ReadFederation", "MaxEventID", "ProjectByUID"}, run: checkRecurringMovedChildAdoptionRefusal},
	{name: "recurring template protection", run: checkRecurringTemplateProtection},
	{name: "recurring feature probe candidates", runWithBackend: checkRecurringFeatureProbeCandidates},
	{name: "recurring recovery", runWithBackend: checkRecurringRecovery},
	{name: "recurring parent project move", methods: []string{"CreateProject", "CreateIssue", "PutCronJob", "IssueByID", "IssueByUID", "CronJob", "MaxEventID", "MoveIssueProject"}, run: checkRecurringParentProjectMove},
	{name: "adopted recurrence", methods: []string{"UpsertFederationBinding", "CloseIssueWithEvents", "SoftDeleteRecurrence"}, run: checkAdoptedRecurrence},
	{name: "relayed recurrence", methods: []string{"AcceptRelayDeliveries", "CreateRelayEnrollment"}, run: checkRelayedRecurrence},
	{name: "pushed recurrence", methods: []string{"IngestFederationEvents", "MaterializeNext"}, run: checkPushedRecurrence},
	{name: "pushed recurrence close before snapshot", methods: []string{"IngestFederationEvents", "EnableProjectFederation"}, run: checkPushedCloseBeforeSnapshot},
	{name: "recurring metadata attachment", methods: []string{"CreateProject", "CreateIssue", "PutCronJob", "IssueByID", "IssueByUID", "DispatchRecurringCron", "CreateRecurrenceForIssue"}, runWithBackend: checkRecurringMetadataAttachment},
	{name: "recurring owner race and fence", runWithBackend: checkRecurringOwnerRaceAndFence},
	{name: "recurring spoke authority", run: checkRecurringSpokeAuthority},
	{name: "recurring federation", runWithBackend: checkRecurringFederation},
	{name: "recurring atomic rollback", runWithBackend: checkRecurringAtomicRollback},
	{name: "recurring lifecycle", run: checkRecurringLifecycle},
	{name: "recurring metadata protection", run: checkRecurringMetadataProtection},
	{name: "recurring project metadata keys", run: checkRecurringProjectMetadataKeys},
	{name: "recurring backlog matches delivery", methods: []string{"CloseIssue", "ReopenIssue", "DispatchRecurringCron"}, run: checkRecurringBacklogMatchesDelivery},
	{name: "recurring dispatch decisions", methods: []string{"ExplainRecurringCron", "DispatchRecurringCron"}, run: checkRecurringDispatchDecisions},
	{name: "recurring explain archived binding", methods: []string{"ExplainRecurringCron"}, run: checkRecurringExplainArchivedBinding},
	{name: "recurring explain", methods: []string{"ExplainRecurringCron"}, run: checkRecurringExplain},
	{name: "recurring cron", methods: []string{"ListRecurringCronJobs", "DispatchRecurringCron"}, runWithBackend: checkRecurringCron},
	{name: "close transcript", run: checkCloseTranscript},
	{name: "close removes needs review", methods: []string{"CreateProject", "CreateIssue", "AddLabelAndEvent", "CloseIssueWithEvents", "HasLabel", "EventsAfter"}, run: checkCloseRemovesNeedsReview},
	{name: "comment notifications", methods: []string{"CreateComment", "PatchIssueMetadata"}, run: checkCommentNotifications},
	{name: "comment metadata multi issue", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "EventsAfter", "IssueByID", "MaxEventID", "PatchIssueMetadata"}, run: checkCommentMetadataMultiIssue},
	{name: "metadata patch transaction hook", methods: []string{"CreateIssue", "CreateProject", "EventsAfter", "PatchIssueMetadata"}, run: checkMetadataPatchTransactionHook},
	{name: "comment graph deleted source", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "IssueByID", "MoveIssueProject", "ReadCommentGraph", "SoftDeleteIssue"}, run: checkCommentGraphDeletedSource},
	{name: "selected comment graph", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "EditComment", "ImportReplay", "IssueByID", "MoveIssueProject", "ReadCommentGraph", "SoftDeleteIssue"}, run: checkSelectedCommentGraph},
	{name: "comment graph purge evidence order", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "ImportReplay", "IssueByID", "IssueByUID", "MoveIssueProject", "ProjectByUID", "PurgeIssue", "ReadCommentGraph"}, run: checkCommentGraphPurgeEvidenceOrder},
	{name: "comment graph purge evidence from hidden source", methods: []string{"CreateComment", "ImportReplay", "IssueByUID", "PurgeIssue", "ReadCommentGraph", "SoftDeleteIssue"}, run: checkCommentGraphPurgeEvidenceFromHiddenSource},
	{name: "comment event export after target deletion", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "EventsByUIDs", "ExportComments", "ExportEvents", "ExportExternalFieldMappings", "ExportExternalFieldStates", "ExportExternalRootBindings", "ExportFederationBindings", "ExportFederationEnrollments", "ExportFederationQuarantine", "ExportFederationSyncStatus", "ExportImportMappings", "ExportIssueClaims", "ExportIssueLabels", "ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta", "ExportPendingClaimRequests", "ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects", "ExportPurgeLog", "ExportRecurrences", "ExportSequences", "ImportReplay", "ProjectByUID", "PurgeIssue", "ReadCommentGraph", "SoftDeleteIssue"}, runWithBackend: checkCommentEventExportAfterTargetDeletion},
	{name: "move snapshot project scope", methods: []string{"CreateIssue", "CreateProject", "CreateLink", "EnableProjectFederation", "MoveIssueProject", "EventsAfter"}, run: checkMoveSnapshotProjectScope},
	{name: "move snapshot reply project scope", methods: []string{"CreateIssue", "CreateProject", "CreateComment", "CreateLink", "EnableProjectFederation", "MoveIssueProject", "EventsAfter", "PurgeIssue"}, run: checkMoveSnapshotReplyProjectScope},
	{name: "move returns committed event", methods: []string{"CreateIssue", "CreateProject", "EventsAfter", "MaxEventID", "MoveIssueProject"}, run: checkMoveReturnsCommittedEvent},
	{name: "moved issue ordinary purge resets", methods: []string{"MoveIssueProject", "PurgeIssue", "PurgeResetCheck"}, run: checkMovedIssueOrdinaryPurgeResets},
	{name: "moved issue adoption resets", methods: []string{"CreateProject", "CreateIssue", "MaxEventID", "MoveIssueProject", "EventsAfter", "AdoptProjectIntoFederation", "PurgeResetCheck"}, run: checkMovedIssueAdoptionResets},
	{name: "comment reply project purge lineage", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "EventsByUIDs", "ExportPurgeLog", "MoveIssueProject", "PurgeProject", "ReadCommentGraph", "RemoveProject"}, run: checkCommentReplyProjectPurgeLineage},
	{name: "comment reply purge", methods: []string{"PurgeIssue", "CommentsByIssue"}, run: checkCommentReplyPurge},
	{name: "reply-only purge advances snapshot cursor", methods: []string{"CreateComment", "CreateIssue", "ImportReplay", "IssueByUID", "ProjectByUID", "PurgeIssue"}, run: checkReplyOnlyPurgeAdvancesSnapshotCursor},
	{name: "federation reset advances snapshot cursor", methods: []string{"CreateProject", "CreateIssue", "UpsertFederationBinding", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"}, run: checkFederationResetAdvancesSnapshotCursor},
	{name: "imported comment purge advances snapshot cursor", methods: []string{"ImportReplay", "IssueByUID", "ProjectByUID", "PurgeIssue"}, run: checkImportedCommentPurgeAdvancesSnapshotCursor},
	{name: "eventless archived project purge advances snapshot cursor", methods: []string{"ImportReplay", "ProjectByUID", "PurgeProject"}, run: checkEventlessArchivedProjectPurgeAdvancesSnapshotCursor},
	{name: "comment snapshot marks purged reply target removed", methods: []string{"CreateComment", "CreateIssue", "CreateProject", "PurgeIssue", "ReadCommentGraph"}, run: checkCommentSnapshotPurgedReplyTarget},
	{name: "comment reply replay", methods: []string{"ExportComments", "ImportReplay"}, runWithBackend: checkCommentReplyReplay},
	{name: "comment reply snapshot", methods: []string{"EnableProjectFederation", "EventsAfter"}, run: checkCommentReplySnapshot},
	{name: "comment reply federation", methods: []string{"InsertRemoteEvent", "MaterializeFederatedProject"}, run: checkCommentReplyFederation},
	{name: "comment reply envelope", methods: []string{"CreateComment"}, run: checkCommentReplyEnvelope},
	{name: "comment issue ids by uids", methods: []string{"CommentIssueIDsByUIDs"}, run: checkCommentIssueIDsByUIDs},
	{name: "issues by uids", methods: []string{"CreateProject", "CreateIssue", "SoftDeleteIssue", "IssueByUID", "IssuesByUIDs"}, run: checkIssuesByUIDs},
	{name: "comment replies", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "EditComment", "CommentsByIssue"}, run: checkCommentReplies},
	{name: "creation pagination precision", methods: []string{"ListIssues", "ListAllIssues", "SearchFTS"}, run: checkCreationPaginationPrecision},
	{name: "list exact title", methods: []string{"ListIssues"}, run: checkListExactTitle},
	{name: "list pagination", methods: []string{"ListIssues", "ListAllIssues", "CountIssues", "CountAllIssues"}, run: checkListPagination},
	{name: "search pagination", methods: []string{"SearchFTS", "SearchFTSAny"}, run: checkSearchPagination},
	{name: "relay ingress", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "IssueByUID", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayIngressAtomicity(t, store)
		RunRelayRejectsIssueMoves(t, store)
		return nil
	}},
	{name: "relay topology", methods: []string{"SetRelayBindingConfig"}, run: func(t *testing.T, store db.Storage) error { RunRelayTopology(t, store); return nil }},
	{name: "relay enrollment", methods: []string{"CreateRelayEnrollment"}, run: func(t *testing.T, store db.Storage) error { RunRelayEnrollmentScope(t, store); return nil }},
	{name: "relay cross-project boundary", methods: []string{"AcceptRelayDeliveries", "AckRelayDeliveries", "AdoptProjectIntoFederation", "AuthorizeFederationToken", "CheckRelayProjectLinks", "CloseIssueWithEvents", "CreateAPIToken", "CreateIssue", "CreateLink", "CreateLinkAndEvent", "CreateProject", "CreateProjectWithUID", "CreateRelayEnrollment", "CreateTeam", "DeleteLinkAndEvent", "EditIssueAtomic", "EventsAfter", "FederationBindingByProject", "InstanceUID", "IssueByID", "IssueByUID", "LinkByID", "LinksByIssue", "MoveIssueProject", "ParentOf", "PendingRelayDeliveries", "PinRootAuthority", "ProjectAccessPolicy", "ProjectByID", "ProjectByUID", "RemoveProject", "RootAuthority", "SetProjectAccessPolicy", "SetRelayBindingConfig", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayCrossProjectBoundary(t, store, backend)
		return nil
	}},
	{name: "relay archived source restoration", runWithBackend: checkRelayArchivedSourceRestoration},
	{name: "relay archived peer reconnect", run: checkRelayArchivedPeerReconnect},
	{name: "relay cross-link reset history", runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayCrossLinkResetHistory(t, store, backend)
		return nil
	}},
	{name: "relay direct spoke migration", runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayDirectSpokeMigration(t, store, backend)
		return nil
	}},
	{name: "relay checkpoint capacity", methods: []string{"CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "ListFederationEnrollments", "PinRootAuthority", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, _ db.Storage, backend Backend) error {
		RunRelayCheckpointCapacity(t, backend)
		return nil
	}},
	{name: "relay checkpoint status bounds encoded actor", methods: []string{"AckRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "PendingRelayDeliveries", "PinRootAuthority", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayCheckpointStatusBoundsEncodedActor(t, store)
		return nil
	}},
	{name: "relay checkpoint admission matches reset", methods: []string{"AckRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "PendingRelayDeliveries", "PinRootAuthority", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, _ db.Storage, backend Backend) error {
		RunRelayCheckpointAdmissionMatchesReset(t, backend)
		return nil
	}},
	{name: "relay enrollment history validation cache", methods: []string{"InsertRemoteEvents", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "CreateComment", "ProjectAccessTransactionFence", "RemoveProject", "PurgeProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayEnrollmentHistoryValidationCache(t, store, backend)
		return nil
	}},
	{name: "relay checkpoint history validation cache", methods: []string{"InsertRemoteEvents", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "CreateComment", "PendingRelayDeliveries", "RemoveProject", "PurgeProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayCheckpointHistoryValidationCache(t, store, backend)
		return nil
	}},
	{name: "relay unrelated checkpoint cache", methods: []string{"CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "PendingRelayDeliveries", "PinRootAuthority", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, _ db.Storage, backend Backend) error {
		RunRelayUnrelatedCheckpointCache(t, backend)
		return nil
	}},
	{name: "relay named evidence cache", methods: []string{"CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "InsertRemoteEvents", "PinRootAuthority", "RenameProject", "UpsertFederationBinding"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayNamedEvidenceCache(t, store, backend)
		return nil
	}},
	{name: "relay ingest returns local issue ids", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "IssueByUID", "PinRootAuthority", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayIngestReturnsLocalIssueIDs(t, store)
		return nil
	}},
	{name: "legacy relay admission", methods: []string{"IngestFederationEvents", "CreateRelayEnrollment", "RevokeFederationEnrollment"}, run: func(t *testing.T, store db.Storage) error {
		RunLegacyRelayAdmission(t, store)
		RunLegacyRelayParentUIDCollision(t, store)
		return nil
	}},
	{name: "relay cross project removal", run: func(t *testing.T, store db.Storage) error { RunRelayCrossProjectRemoval(t, store); return nil }},
	{name: "relay event release peer access", runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayEventReleasePeerAccess(t, store, backend)
		return nil
	}},
	{name: "relay offers legacy ingested events", methods: []string{"IngestFederationEvents", "PendingRelayDeliveries", "PatchIssueMetadata"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayOffersLegacyIngestedEvents(t, store)
		return nil
	}},
	{name: "relay receipt replacement", methods: []string{"AcceptRelayDeliveries", "ApplyUpstreamAttribution"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayReceiptReplacement(t, store)
		return nil
	}},
	{name: "relay rewind", methods: []string{"RelayAcknowledgedThrough", "RewindRelayDeliveries", "FederationBindingByProject", "PendingRelayDeliveries", "AckRelayDeliveries"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayRewind(t, store)
		return nil
	}},
	{name: "relay delivery", methods: []string{"PendingRelayDeliveries", "AckRelayDeliveries", "ExportRelayState"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayOutboxAtomicity(t, store)
		seen := 0
		for record, err := range store.ExportRelayState(t.Context()) {
			require.NoError(t, err)
			require.NoError(t, db.ValidateRelayDeliveryRecord(record))
			seen++
		}
		require.Positive(t, seen)
		return nil
	}},
	{name: "relay link boundary keeps same-project effects", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "DeleteLinkAndEvent", "IngestFederationEvents", "IssueByUID", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayLinkBoundaryKeepsSameProjectEffects(t, store)
		return nil
	}},
	{name: "link server boundary", methods: []string{"CreateProject", "CreateIssue", "CreateLinkAndEvent", "EditIssueAtomic", "EventsAfter", "IssueByID", "LinksByIssue", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunLinkServerBoundary(t, store)
		return nil
	}},
	{name: "relay link boundary follows active grants", methods: []string{"CreateAPIToken", "CreateIssue", "CreateLinkAndEvent", "CreateProject", "CreateRelayEnrollment", "IngestFederationEvents", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayLinkBoundaryFollowsActiveGrants(t, store)
		return nil
	}},
	{name: "relay deferred link guard outlives binding", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateIssue", "CreateProject", "CreateRelayEnrollment", "LinksByIssue", "MaterializeFederatedProject", "PinRootAuthority", "RevokeFederationEnrollment", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayDeferredLinkGuardOutlivesBinding(t, store)
		return nil
	}},
	{name: "relay acknowledgement touches only unacknowledged rows", methods: []string{"PendingRelayDeliveries", "AckRelayDeliveries", "ExportRelayState"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunRelayAckTouchesOnlyUnacknowledgedRows(t, store, backend)
		return nil
	}},

	{name: "root key rotation", methods: []string{"RotateRootAuthority", "RootAuthorityKey", "RootKeyTransitions"}, run: func(t *testing.T, store db.Storage) error {
		RunRootKeyRotation(t, store)
		return nil
	}},

	{name: "root attribution", methods: []string{"PinRootAuthority", "RootAuthority", "RecordRootAttribution", "ApplyUpstreamAttribution", "EntityAttribution", "AttributionReceiptsAfter", "ExportAttribution"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayAttribution(t, store)
		RunUpstreamAttribution(t, store)
		return nil
	}},
	{name: "project access", methods: []string{"CreateTeam", "TeamByUID", "ListTeams", "DeleteTeam", "TeamMembers", "SetTeamMembership", "MigrateTeamActor", "ProjectAccessPolicy", "SetProjectAccessPolicy", "AccessibleProjectUIDs", "ProjectAccessibleToActor", "AnonymousAccessibleProjectUIDs", "AnonymousProjectAccess", "ProjectAccessRevision", "ProjectAccessTransactionFence", "ExportProjectAccess"}, run: func(t *testing.T, store db.Storage) error {
		RunProjectAccessMergeIsolation(t, store)
		RunProjectAccessConformance(t, store)
		RunProjectAccessTokenEnrollment(t, store)
		return nil
	}},
	{name: "archived project portable export replay", methods: []string{"CreateProject", "CreateIssue", "RemoveProject", "UpsertFederationBinding", "PinRootAuthority", "ExportProjects", "ExportIssues", "ExportEvents", "ExportAttribution", "ImportReplay"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunArchivedPortableDataExport(t, store, backend)
		return nil
	}},
	{name: "parent replacement with removed expected link", methods: []string{"CreateProject", "CreateIssue", "CreateLinkAndEvent", "DeleteLinkAndEvent", "ParentOf"}, run: func(t *testing.T, store db.Storage) error {
		RunParentReplacementMissingExpectedLink(t, store)
		return nil
	}},
	{name: "local comment replies", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "CloseIssue", "SoftDeleteIssue", "CommentsByIssue"}, run: checkLocalCommentReplies},
	{name: "concurrent local comment replies", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "CommentsByIssue"}, run: checkConcurrentLocalCommentReplies},
	{name: "comment read graph", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "ReadCommentGraph", "IssueByID", "MoveIssueProject", "PurgeIssue"}, run: checkCommentReadGraph},
	{name: "screen view claims", methods: []string{"ClaimScreenView", "ReleaseScreenView"}, run: checkScreenViewClaims},
	{name: "federated parked move recovery", methods: []string{"IsFederationRetainedProject", "MaxEventID", "LeaveFederationReplica", "FederationBindingByProject", "CreateComment", "PendingFederationPushEvents", "PendingFederationPushStats", "ResetFederatedProjectIfNoPendingPush", "AdvanceFederationPushCursor", "ResetFederatedProject", "EventsByUIDs", "CommentsByIssue", "ProjectByUID", "ProjectAccessPolicy", "RestoreProject", "CreateIssue", "CreateProject", "CreateProjectWithUID", "EnableProjectFederation", "InsertRemoteEvents", "CreateLinkAndEvent", "MaterializeFederatedProject", "MoveIssueProject", "UpsertFederationBinding", "IssueByUID"}, runWithBackend: checkFederatedParkedMoveRecovery},
	{name: "remote event batch insert", methods: []string{"InsertRemoteEvents", "AdoptProjectIntoFederation", "MaterializeFederatedProject"}, runWithBackend: checkRemoteEventBatchInsert},
	{name: "pushed definition authorship", methods: []string{"PutCronWorkflow", "IngestFederationEvents", "CronWorkflow"}, run: checkPushedDefinitionAuthorship},
	{name: "federation push disable waits for local work", methods: []string{"CreateProject", "CreateIssue", "UpsertFederationBinding", "DisableFederationPushWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "UpsertClaimCache", "ApplyClaimStatus", "EnqueuePendingClaim", "RejectPendingClaim", "FederationBindingByProject", "IssueByID"}, run: checkFederationPushDisableWaitsForLocalWork},
	{name: "federation push disable refuses an external root", methods: []string{"CreateProject", "CreateIssue", "CreateExternalRootBinding", "UpsertFederationBinding", "DisableFederationPushWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject", "ExternalRootBindingByID"}, run: checkFederationPushDisableRefusesExternalRoot},
	{name: "federation bound actor replacement waits for work", methods: []string{"CreateProject", "CreateIssue", "ObserveCronRun", "AdoptProjectIntoFederation", "EnableFederationPush", "ReplaceFederationBoundActorWhenSettled", "MaxLocalOriginEventID", "AdvanceFederationPushCursor", "FederationBindingByProject", "UpsertFederationBinding"}, run: checkFederationBoundActorReplacementWaitsForWork},
	{name: "adoption session features", methods: []string{"CreateProject", "CreateIssue", "MoveIssueProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "AdoptProjectIntoFederation", "ProjectByID", "CronRun", "FederationBindingByProject", "EventsAfter", "MaxEventID"}, run: checkAdoptionSessionFeatures},
	{name: "run actor survives push enablement", methods: []string{"ObserveCronRun", "AdoptProjectIntoFederation", "EnableFederationPush"}, run: checkRunActorSurvivesPushEnablement},
	{name: "old spoke run session race", run: checkOldSpokeRunSessionRace},
	{name: "hub accepts known run actor", methods: []string{"ObserveCronRun", "IngestFederationEvents"}, run: checkHubAcceptsKnownRunActor},
	{name: "cron reads tolerate tightened rules", methods: []string{"PutCronJob", "CronJob", "ListCronJobs", "ExportCronJobs"}, run: checkCronReadsTolerateTightenedRules},
	{name: "cron rejects impossible schedules", methods: []string{"PutCronJob", "CronJob", "ListCronJobs", "DispatchRecurringCron"}, run: checkCronRejectsImpossibleSchedules},
	{name: "federation metadata requires enabled hub", methods: []string{"CreateProject", "AdoptProjectIntoFederation", "ReadFederation"}, run: checkFederationMetadataRequiresEnabledHub},
	{name: "federation metadata run sessions", run: checkFederationMetadataRunSessions},
	{name: "federation metadata zoned date after purge", methods: []string{"CreateProject", "CreateIssue", "EnableProjectFederation", "PurgeIssue", "ReadFederation", "FederationBindingByProject"}, run: checkFederationMetadataZonedDateAfterPurge},
	{name: "federation metadata moved zoned date history", methods: []string{"CreateProject", "CreateIssue", "EnableProjectFederation", "PatchIssueMetadata", "MoveIssueProject", "ReadFederation"}, run: checkFederationMetadataMovedZonedDateHistory},
	{name: "peer ingest committed events", methods: []string{"IngestFederationEvents"}, run: checkPeerIngestCommittedEvents},
	{name: "issue events require header identity", methods: []string{"CreateProject", "EnableProjectFederation", "EventsByUIDs", "IngestFederationEvents", "InsertRemoteEvents"}, run: checkIssueEventsRequireHeaderIdentity},
	{name: "relay rejects header-less issue events", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "EventsByUIDs", "PinRootAuthority", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayRejectsHeaderlessIssueEvents(t, store)
		return nil
	}},
	{name: "issue documents require every field", methods: []string{"CreateProject", "EnableProjectFederation", "EventsByUIDs", "IngestFederationEvents", "InsertRemoteEvents"}, run: checkIssueDocumentsRequireEveryField},
	{name: "relay rejects incomplete issue documents", methods: []string{"AcceptRelayDeliveries", "CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "EventsByUIDs", "PinRootAuthority", "UpsertFederationBinding"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayRejectsIncompleteIssueDocuments(t, store)
		return nil
	}},
	{name: "cron run reap", methods: []string{"ReapCronRun", "ObserveCronRun", "CronRun"}, run: checkCronRunReap},
	{name: "cron run reap feature admission", methods: []string{"ReapCronRun", "ObserveCronRun", "CronRun", "UpsertFederationBinding"}, run: checkCronRunReapFeatureAdmission},
	{name: "cron run reap restored deadline", methods: []string{"ReapCronRun", "ObserveCronRun", "CronRun", "ImportReplay"}, runWithBackend: checkCronRunReapRestoredDeadline},
	{name: "independent run observations", methods: []string{"ObserveCronRun", "CronRun", "ListCronRuns", "ExportCronJobs", "ExportCronWorkflows", "ExportCronRuns"}, run: checkIndependentRunObservations},
	{name: "cron definition export deleted filter", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "ExportCronJobs", "ExportCronWorkflows", "ExportCronRuns"}, run: checkCronDefinitionExportDeletedFilter},
	{name: "cron data blocks orphan cleanup", methods: []string{"CreateProject", "HardDeleteProject", "PutCronJob", "ObserveCronRun", "CronJob", "CronRun", "ProjectByID"}, run: checkCronDataBlocksOrphanCleanup},
	{name: "cron run revision after remote winner", methods: []string{"CreateProject", "PutCronJob", "ObserveCronRun", "EnableProjectFederation", "InsertRemoteEvent", "MaterializeFederatedProject", "CronRun"}, run: checkCronRunRevisionAfterRemoteWinner},
	{name: "run history instants", methods: []string{"ObserveCronRun", "ListCronRuns"}, run: checkRunHistoryInstants},
	{name: "skipped run round trip", methods: []string{"CreateProject", "PutCronJob", "ObserveCronRun", "CronRun"}, run: checkSkippedRunRoundTrip},
	{name: "run names", methods: []string{"ObserveCronRun", "ListCronRuns", "CronRun", "SoftDeleteIssue"}, run: checkRunNames},
	{name: "cron run stats", methods: []string{"CronRunStats"}, run: checkCronRunStats},
	{name: "cron run stats skipped", methods: []string{"CreateProject", "PutCronJob", "ObserveCronRun", "CronRunStats"}, run: checkCronRunStatsSkipped},
	{name: "cron run prune", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "PruneCronRuns", "CronRun", "ListCronRuns"}, run: checkCronRunPrune},
	{name: "cron run prune relay reset", methods: []string{"CreateProject", "PutCronJob", "ObserveCronRun", "PruneCronRuns", "CreateRelayEnrollment"}, runWithBackend: checkCronPruneRelayReset},
	{name: "cron backup tombstone round trip", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "ImportReplay", "CronJob", "CronWorkflow", "CronRun", "ListCronJobs", "ListCronWorkflows"}, runWithBackend: checkCronBackupTombstoneRoundTrip},
	{name: "cron summary step controls", methods: []string{"ObserveCronRun", "CronRun", "ListCronRuns"}, run: checkCronSummaryStepControls},
	{name: "cron run reasons", methods: []string{"ObserveCronRun", "ListCronRuns"}, run: checkCronRunReasons},
	{name: "cron summary admission", methods: []string{"ObserveCronRun"}, run: checkCronSummaryAdmission},
	{name: "cron summary probe candidates", methods: []string{"ObserveCronRun"}, runWithBackend: checkCronSummaryProbeCandidates},
	{name: "cron summary escaped members", methods: []string{"ObserveCronRun"}, runWithBackend: checkCronSummaryEscapedMembers},
	{name: "cron summary last evidence removal", methods: []string{"ObserveCronRun"}, runWithBackend: checkCronSummaryLastEvidenceRemoval},
	{name: "cron summary features", methods: []string{"ObserveCronRun", "ReadFederation", "ImportReplay"}, runWithBackend: checkCronSummaryFeatures},
	{name: "cron summary relay acceptance", methods: []string{"AcceptRelayDeliveries", "CronRun"}, run: checkCronSummaryRelayAcceptance},
	{name: "cron summary relay skew", methods: []string{"ObserveCronRun", "PendingRelayDeliveries", "CreateRelayEnrollment"}, runWithBackend: checkCronSummaryRelaySkew},
	{name: "cron project purge", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "RemoveProject", "PurgeProject", "CronJob", "CronWorkflow", "CronRun"}, run: checkCronProjectPurge},
	{name: "run observation validation", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "CreateIssue", "ObserveCronRun", "CronRun"}, run: checkRunObservationValidation},
	{name: "run reference restore", methods: []string{"ImportReplay"}, runWithBackend: checkRunReferenceRestore},
	{name: "run reference federation", methods: []string{"InsertRemoteEvent", "IngestFederationEvents"}, run: checkRunReferenceFederation},
	{name: "run compacted provenance", methods: []string{"ResetFederatedProject", "MaterializeFederatedProject"}, runWithBackend: checkRunCompactedProvenance},
	{name: "issue planning dates", methods: []string{"IssuePlanningDates"}, run: checkIssuePlanningDates},
	{name: "native cron remote validation", methods: []string{}, runWithBackend: checkNativeCronValidation},
	{name: "native cron adoption author", methods: []string{}, runWithBackend: checkNativeCronAdoptionAuthor},
	{name: "adoption conflicting mappings", methods: []string{"ImportBatch", "IngestFederationEvents"}, runWithBackend: withAdoptionHelpers(adoption.ConflictingMappings)},
	{name: "adoption sync mappings", methods: []string{"AdoptProjectIntoFederation", "IngestFederationEvents", "ImportBatch"}, runWithBackend: withAdoptionHelpers(adoption.SyncMappings)},
	{name: "federation adoption moved close", methods: []string{"MoveIssueProject", "EffectiveCloseMessages"}, runWithBackend: checkAdoptionMovedClose},
	{name: "federation adoption synced close", methods: []string{"LeaveFederationReplica", "InsertRemoteEvents"}, runWithBackend: checkAdoptionSyncedClose},
	{name: "federation adoption rejoin reopened", methods: []string{"LeaveFederationReplica"}, runWithBackend: checkAdoptionRejoin(true)},
	{name: "federation adoption rejoin reclosed", methods: []string{"LeaveFederationReplica"}, runWithBackend: checkAdoptionRejoin(false)},
	{name: "federation adoption close rejoin", methods: []string{"AdoptProjectIntoFederation", "IngestFederationEvents", "LeaveFederationReplica"}, runWithBackend: func(t *testing.T, source db.Storage, backend Backend) error {
		return adoption.CloseRejoin(t, source, adoptionHelpers(backend).Push)
	}},
	{name: "federation adoption closes", methods: []string{"IngestFederationEvents", "AdoptProjectIntoFederation", "InsertRemoteEvents", "SearchFTS"}, runWithBackend: checkAdoptionCloses},
	{name: "federation repeated import", methods: []string{"IngestFederationEvents", "AdoptProjectIntoFederation", "CommentsByIssue", "LabelsByIssue"}, runWithBackend: checkFederationRepeatedImport},
	{name: "federation repeated import placement", methods: []string{"IngestFederationEvents", "AdoptProjectIntoFederation", "ReadFederation", "LinksByIssue"}, runWithBackend: checkFederationRepeatedImportPlacement},
	{name: "federation acknowledge push", methods: []string{"AcknowledgeFederationPush", "AdoptProjectIntoFederation", "InsertRemoteEvents", "EventsAfter", "FederationBindingByProject", "MaxEventID"}, run: checkFederationAcknowledgePush},
	{name: "federation import issue held elsewhere", methods: []string{"IngestFederationEvents", "RemoveProject"}, runWithBackend: checkFederationImportIssueHeldElsewhere},
	{name: "soft delete reason federates", methods: []string{"IngestFederationEvents", "SoftDeleteIssue", "EventsAfter"}, runWithBackend: checkSoftDeleteReasonFederates},
	{name: "project purge retires hub binding", methods: []string{"PurgeProject", "RemoveProject", "EnableProjectFederation", "ListFederationEnrollments"}, run: checkProjectPurgeRetiresHubBinding},
	{name: "project purge keeps spoke refusal", methods: []string{"PurgeProject", "AdoptProjectIntoFederation"}, run: checkProjectPurgeKeepsSpokeRefusal},
	{name: "native cron federation", methods: []string{"ReadFederation"}, runWithBackend: checkNativeCronFederation},
	{name: "native cron push", methods: []string{}, runWithBackend: checkNativeCronPush},
	{name: "native cron definitions", methods: []string{"PutCronJob", "PutCronWorkflow", "CronJob", "CronWorkflow", "ListCronJobs", "ListCronWorkflows"}, run: checkNativeCronDefinitions},
	{name: "cron validate", methods: []string{"ValidateCronJob", "ValidateCronWorkflow"}, run: checkCronValidate},
	{name: "cron validate native", methods: []string{}, run: checkCronValidateNative},
	{name: "cron validate dependencies", methods: []string{}, run: checkCronValidateDependencies},
	{name: "cron validate collisions", methods: []string{}, run: checkCronValidateCollisions},
	{name: "cron validate native collisions", methods: []string{}, run: checkCronValidateNativeCollisions},
	{name: "cron validate read-only spoke", methods: []string{}, run: checkCronValidateReadOnlySpoke},
	{name: "cron validate fresh native collisions", methods: []string{}, run: checkCronValidateFreshNativeCollision},
	{name: "cron validate collision read bounds", methods: []string{}, run: checkCronValidateCollisionReadBounds},
	{name: "native cron constraints", methods: []string{}, run: checkNativeCronConstraints},
	{name: "native cron dormant storage", methods: []string{}, run: checkNativeCronDormancy},
	{name: "cron project merge restore", methods: []string{"CreateProject", "PutCronJob", "PutCronWorkflow", "ObserveCronRun", "MergeProjects", "ImportReplay"}, runWithBackend: checkCronProjectMergeRestore},
	{name: "mcp events activate", methods: []string{"ActivateMCPEventSubscription", "GetMCPEventSubscription", "ListMCPEventSubscriptions", "ImportMCPEventSubscription"}, run: checkMCPEventsActivate},
	{name: "mcp events consent", methods: []string{"ImportMCPEventSubscription", "MCPEventConsentExists", "CountActiveMCPEventSubscriptions"}, run: checkMCPEventsConsent},
	{name: "mcp events nullable round trip", methods: []string{"ImportMCPEventSubscription", "GetMCPEventSubscription", "ListDueMCPEventSubscriptions"}, run: checkMCPEventsNullableRoundTrip},
	{name: "mcp events import", methods: []string{"ImportMCPEventSubscription", "GetMCPEventSubscription"}, run: checkMCPEventsImport},
	{name: "mcp events quota race", methods: []string{"ActivateMCPEventSubscription", "ImportMCPEventSubscription", "EndMCPEventSubscription"}, run: checkMCPEventsQuotaRace},
	{name: "mcp events daemon quota", methods: []string{"ActivateMCPEventSubscription"}, run: checkMCPEventsDaemonQuota},
	{name: "mcp events refresh", methods: []string{"RefreshMCPEventSubscription", "ImportMCPEventSubscription"}, run: checkMCPEventsRefresh},
	{name: "mcp events refresh settle interleave", methods: []string{"RefreshMCPEventSubscription", "UpdateMCPEventDelivery", "GetMCPEventSubscription"}, run: checkMCPEventsRefreshSettleInterleave},
	{name: "mcp events claims", methods: []string{"ClaimMCPEventSubscription", "RenewMCPEventClaim", "UpdateMCPEventDelivery"}, run: checkMCPEventsClaims},
	{name: "mcp events incarnation", methods: []string{"EndMCPEventSubscription", "ClaimMCPEventSubscription", "RenewMCPEventClaim", "UpdateMCPEventDelivery", "RefreshMCPEventSubscription"}, run: checkMCPEventsIncarnation},
	{name: "mcp events delivery transitions", methods: []string{"UpdateMCPEventDelivery", "ClaimMCPEventSubscription"}, run: checkMCPEventsDeliveryTransitions},
	{name: "mcp events end", methods: []string{"EndMCPEventSubscription"}, run: checkMCPEventsEnd},
	{name: "mcp events list due", methods: []string{"ListDueMCPEventSubscriptions"}, run: checkMCPEventsListDue},
	{name: "mcp events expiry maintenance", methods: []string{"ExpireMCPEventSubscriptions"}, run: checkMCPEventsExpiryMaintenance},
	{name: "mcp events prune age", methods: []string{"PruneEndedMCPEventSubscriptions"}, run: checkMCPEventsPruneAge},
	{name: "mcp events prune caps", methods: []string{"PruneEndedMCPEventSubscriptions"}, run: checkMCPEventsPruneCaps},
	{name: "mcp events activate fenced by end", methods: []string{"ActivateMCPEventSubscription", "EndMCPEventSubscription", "GetMCPEventSubscription"}, run: checkMCPEventsActivateRaceWithEnd},
	{name: "mcp events refresh after expiry", methods: []string{"RefreshMCPEventSubscription"}, run: checkMCPEventsRefreshAfterExpiry},
	{name: "mcp events mark dirty", methods: []string{"MarkMCPEventSubscriptionsDirty", "ImportMCPEventSubscription"}, run: checkMCPEventsMarkDirty},
	{name: "mcp events access changes", methods: []string{"MCPEventsAccessChangesAfter", "CreateTeam", "SetTeamMembership", "SetProjectAccessPolicy"}, run: checkMCPEventsAccessChanges},
	{name: "mcp events update catalogs", methods: []string{"UpdateMCPEventCatalogs", "ForgetMCPEventCatalogs", "ImportMCPEventSubscription"}, run: checkMCPEventsUpdateCatalogs},
	{name: "mcp events rematch", methods: []string{"MCPEventsRematch", "AcknowledgeMCPEventsRematch", "InitializeMCPEventsScanPosition"}, run: checkMCPEventsRematch},
	{name: "mcp events scan position", methods: []string{"MCPEventsScanPosition", "InitializeMCPEventsScanPosition", "AdvanceMCPEventsScanPosition"}, run: checkMCPEventsScanPosition},
	{name: "mcp events list due fairness", methods: []string{"ListDueMCPEventSubscriptions", "ClaimMCPEventSubscription"}, run: checkMCPEventsListDueFairness},
	{name: "mcp events end releases claim", methods: []string{"EndMCPEventSubscription", "RenewMCPEventClaim"}, run: checkMCPEventsEndReleasesClaim},
	{name: "mcp events end survives generation bump", methods: []string{"EndMCPEventSubscription", "ImportMCPEventSubscription", "GetMCPEventSubscription", "ClaimMCPEventSubscription", "UpdateMCPEventDelivery"}, run: checkMCPEventsEndSurvivesGenerationBump},
	{name: "mcp events export", methods: []string{"ImportMCPEventSubscription", "ExportMCPEventSubscriptions"}, run: checkMCPEventsExport},
	{name: "mcp events key check", methods: []string{"MCPEventsKeyCheck", "PutMCPEventsKeyCheckIfAbsent"}, run: checkMCPEventsKeyCheck},
	{name: "purge attribution and gate", methods: []string{"PurgeIssue", "EntityAttribution", "AttributionReceiptsAfter"}, run: func(t *testing.T, store db.Storage) error {
		RunPurgeAttributionAndGate(t, store)
		return nil
	}},
	{name: "pending creation lifecycle", methods: []string{"ApplyUpstreamAttribution", "ExportMeta", "LeaveFederationReplica", "PurgeIssue", "PurgeProject", "SetRelayBindingConfig"}, run: func(t *testing.T, store db.Storage) error {
		RunPendingCreationLifecycle(t, store)
		return nil
	}},
	{name: "relay reset drops orphan pending creations", methods: []string{"ExportMeta", "PinRootAuthority", "SetRelayBindingConfig"}, run: func(t *testing.T, store db.Storage) error {
		RunRelayResetDropsOrphanPendingCreations(t, store)
		return nil
	}},
	{name: "project merge access and artifacts", methods: []string{"MergeProjects", "SetProjectAccessPolicy"}, run: func(t *testing.T, store db.Storage) error {
		RunProjectMergeAccessAndArtifacts(t, store)
		return nil
	}},
	{name: "project merge duplicate artifact", methods: []string{"MergeProjects", "MoveIssueProject"}, run: func(t *testing.T, store db.Storage) error {
		RunProjectMergeDuplicateArtifact(t, store)
		return nil
	}},
	{name: "project merge artifact retention", methods: []string{"MergeProjects"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		RunProjectMergeArtifactRetention(t, store, backend)
		return nil
	}},

	{name: "external import mapping target repair", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "ImportReplay"}, runWithBackend: checkImportMappingTargetRepair},
	{name: "external import unchanged mapping", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "LabelsByIssue"}, runWithBackend: checkImportUnchangedMapping},
	{name: "external import updates deleted issues", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "SoftDeleteIssue", "RestoreIssue", "CommentsByIssue", "IssueByID"}, run: checkImportDeletedIssue},
	{name: "external import derived status", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "EditIssue"}, run: checkImportDerivedStatus},
	{name: "external import status expiry after mode switch", methods: []string{"ClaimOwner", "CreateProject", "EventsAfter", "ExpireAssignments", "ImportBatch", "ImportMappingBySource", "IssueByID"}, run: checkImportStatusCloseClearsAssignmentExpiry},
	{name: "external import status observation acknowledgement", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "ReopenIssue"}, run: checkImportStatusObservationAcknowledgement},
	{name: "external import occurrence clears close", methods: []string{"CloseIssue", "EditIssue", "ImportBatch"}, run: checkImportOccurrenceClearsClose},
	{name: "external import status keeps local closure", methods: []string{"CloseIssueWithEvents", "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID"}, run: checkImportStatusKeepsLocalClosure},
	{name: "external import keeps source actors in a relayed project", methods: []string{"CommentsByIssue", "CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "PinRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding"}, run: checkImportRelayActor},
	{name: "issue status federation intent", methods: []string{"IngestFederationEvents", "MaterializeFederatedProject", "CreateIssue", "UpsertIssueSyncBinding"}, run: checkIssueStatusFederationIntent},
	{name: "issue status native intent", methods: []string{"CloseIssueWithEvents", "ReopenIssue", "CreateIssue", "UpsertIssueSyncBinding"}, runWithBackend: checkIssueStatusNativeIntent},
	{name: "issue status mapping reads", methods: []string{"CreateProject", "CreateIssue", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding"}, run: checkIssueStatusMappingReads},
	{name: "issue status mapping storage", methods: []string{"CreateProject", "CreateIssue", "UpsertImportMapping"}, run: checkIssueStatusMappingStorage},
	{name: "issue status observation", methods: []string{"CreateProject", "CreateIssue", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding"}, runWithBackend: checkIssueStatusObservation},
	{name: "issue status content isolation", methods: []string{"CreateProject", "ImportBatch", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding"}, run: checkIssueStatusContentIsolation},
	{name: "issue status close metadata", methods: []string{"CreateProject", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding", "UpsertImportMapping"}, run: checkIssueStatusProviderCloseMetadata},
	{name: "issue status archive fence", methods: []string{"CreateProject", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding", "RemoveProject", "RestoreProject", "IssueSyncStatusByBinding"}, run: checkIssueStatusArchiveFence},
	{name: "issue status locator", methods: []string{"CreateIssue", "CreateProject", "CloseIssue", "ClaimIssueSyncBinding", "SoftDeleteIssue", "UpsertIssueSyncBinding", "UpsertImportMapping"}, runWithBackend: checkIssueStatusLocator},
	{name: "issue status locator providers", methods: []string{"CreateIssue", "CreateProject", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding", "UpsertImportMapping"}, run: checkIssueStatusLocatorProviders},
	{name: "federated move cron metadata", methods: []string{"DispatchRecurringCron", "IngestFederationEvents"}, run: checkFederatedMoveCronMetadata},
	{name: "federated move guards", methods: []string{"AdvanceFederationPushCursor", "ClaimExternalRootBinding", "CreateComment", "CreateExternalRootBinding", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "CreateRecurrence", "DisableFederationPushWhenSettled", "EditIssue", "EnableProjectFederation", "FederationBindingByProject", "FederationEnrollmentTransactionFence", "IngestFederationEvents", "IssueByID", "LeaveFederationReplica", "MaterializeNext", "MaxEventID", "MoveIssueProject", "ProjectByID", "RecordFederationQuarantine", "RemoveProject", "ReplaceFederationBoundActorWhenSettled", "SkipFederationQuarantine", "UpsertFederationBinding", "UpsertImportMapping", "UpsertIssueSyncBinding"}, runWithBackend: checkFederatedMoveGuards},
	{name: "federated former project identity cleanup", methods: []string{"PurgeProject", "MergeProjects", "LeaveFederationReplica", "RemoveProject", "ResetFederatedProject"}, run: checkFederatedFormerProjectIdentityCleanup},
	{name: "federated former project identity adoption", methods: []string{"AdoptProjectIntoFederation", "LeaveFederationReplica", "ResetFederatedProject"}, run: checkFederatedFormerProjectIdentityAdoption},
	{name: "federated receiver departing references", methods: []string{"InsertRemoteEvents", "MaterializeFederatedProject", "IssueByShortID", "CreateIssue", "PurgeIssue", "MergeProjects"}, runWithBackend: checkFederatedReceiverDepartingReferences},
	{name: "federated snapshot relocation boundaries", methods: []string{"InsertRemoteEvents", "MaterializeFederatedProject", "UpsertImportMapping", "CreateExternalRootBinding", "ClaimExternalRootBinding"}, run: checkFederatedSnapshotRelocationBoundaries},
	{name: "federated snapshot relocates held issue", methods: []string{"InsertRemoteEvents", "MaterializeFederatedProject", "RefreshProjectFederationBaseline"}, runWithBackend: checkFederatedSnapshotRelocatesHeldIssue},
	{name: "federated pulled move apply reset", methods: []string{"InsertRemoteEvents", "MaterializeFederatedProject", "PurgeResetCheck", "IssueByShortID"}, runWithBackend: checkFederatedPulledMoveApplyReset},
	{name: "federated scoped move apply", methods: []string{"CreateProject", "CreateProjectWithUID", "CreateIssue", "CreateComment", "EnableProjectFederation", "UpsertFederationBinding", "IngestFederationEvents", "InsertRemoteEvents", "ReadFederation", "MaterializeFederatedProject", "PurgeResetCheck", "IssueByUID", "IssueByShortID", "CommentsByIssue"}, runWithBackend: checkFederatedScopedMoveApply},
	{name: "federated moved issue current project reset", methods: []string{"IngestFederationEvents", "ReadFederation", "PurgeResetCheck"}, runWithBackend: checkFederatedMovedIssueCurrentProjectReset},
	{name: "federated move author baseline", methods: []string{"RewriteAuthorIdentity", "MoveIssueProject", "ReadFederation", "MaterializeFederatedProject"}, runWithBackend: checkFederatedMoveAuthorBaseline},
	{name: "federated move delivery", methods: []string{"IngestFederationEvents"}, run: checkFederatedMoveDelivery},
	{name: "federated move reenrollment baseline", methods: []string{"AdvanceFederationPushCursor", "CreateProject", "CreateIssue", "EnableProjectFederation", "MoveIssueProject", "UpsertFederationBinding", "LeaveFederationReplica", "RemoveProject", "PurgeProject", "ReadFederation"}, run: checkFederatedMoveReenrollmentBaseline},
	{name: "federated move acknowledgement retry", methods: []string{"IngestFederationEvents", "MoveIssueProject", "RevokeFederationEnrollment", "RemoveProject"}, run: checkFederatedMoveAcknowledgementRetry},
	{name: "federated move snapshot authority", methods: []string{"CreateProject", "CreateIssue", "CreateComment", "EnableProjectFederation", "CreateFederationEnrollment", "IngestFederationEvents", "MaterializeFederatedProject"}, run: checkFederatedMoveSnapshotAuthority},
	{name: "moved ordinary issue adoption", methods: []string{"CreateProject", "CreateIssue", "MoveIssueProject", "AdoptProjectIntoFederation", "IssueByUID", "PendingFederationPushEvents"}, run: checkMovedOrdinaryIssueAdoption},
	{name: "federated cron run issue authority", methods: []string{"IngestFederationEvents", "MoveIssueProject", "ObserveCronRun"}, run: checkFederatedCronRunIssueAuthority},
	{name: "federated reference batch authority", methods: []string{"IngestFederationEvents"}, run: checkFederatedReferenceBatchAuthority},
	{name: "federated parent without reference controller", methods: []string{"IngestFederationEvents"}, run: checkFederatedParentWithoutReferenceController},
	{name: "federated fresh current project authority", methods: []string{"IngestFederationEvents", "MoveIssueProject"}, run: checkFederatedFreshCurrentProjectAuthority},
	{name: "federated partial not-enrolled ingest", methods: []string{"IngestFederationEvents", "AcknowledgeFederationPushEvents", "IsFederationEventAcknowledged", "MoveIssueProject"}, run: checkFederatedPartialNotEnrolledIngest},
	{name: "federated move reset after acknowledged source leave", methods: []string{"CreateIssue", "CreateComment", "MoveIssueProject", "AdvanceFederationPushCursor", "LeaveFederationReplica", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush", "EventsByUIDs"}, run: checkFederatedMoveResetAfterAcknowledgedSourceLeave},
	{name: "federated overtaken move source leave", methods: []string{"CreateIssue", "CreateComment", "MoveIssueProject", "InsertRemoteEvents", "MaterializeFederatedProject", "LeaveFederationReplica", "RemoveProject", "DisableFederationPushWhenSettled", "AdvanceFederationPushCursor", "ResetFederatedProjectIfNoPendingPush", "PendingFederationPushEvents", "PendingFederationPushStats", "EventsByUIDs", "FederationBindingByProject", "ReplaceFederationBoundActorWhenSettled"}, runWithBackend: checkFederatedOvertakenMoveSourceLeave},
	{name: "federated move reset retained link", methods: []string{"CreateLinkAndEvent", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"}, run: checkFederatedMoveResetRetainedLink},
	{name: "federated move source reset", methods: []string{"ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush"}, run: checkFederatedMoveSourceReset},
	{name: "federated move detached destination", methods: []string{"LeaveFederationReplica", "MaterializeFederatedProject"}, run: checkFederatedMoveDetachedDestination},
	{name: "federated move purge former streams", methods: []string{"PurgeIssue", "ReadFederation"}, run: checkFederatedMovePurgeFormerStreams},
	{name: "federated move replay access revision", methods: []string{"IngestFederationEvents", "InsertRemoteEvents", "MaterializeFederatedProject"}, run: checkFederatedMoveReplayAccessRevision},
	{name: "federated move replay embedding artifacts", methods: []string{"IngestFederationEvents", "InsertRemoteEvents", "MaterializeFederatedProject"}, run: checkFederatedMoveReplayEmbeddingArtifacts},
	{name: "federated read pages", methods: []string{"ReadFederation"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		checkFederatedReadPages(t, store, backend)
		return nil
	}},
	{name: "federated quiet poll feed", methods: []string{"ReadFederation", "MoveIssueProject", "PurgeIssue"}, runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
		checkFederatedQuietPollFeed(t, store, backend)
		return nil
	}},
	{name: "federated move remote edit history", methods: []string{"AdvanceFederationPushCursor", "CreateProject", "CreateIssue", "EditIssue", "EventsByUIDs", "MoveIssueProject", "InsertRemoteEvents", "MaterializeFederatedProject", "ResetFederatedProject", "UpsertFederationBinding", "IssueByUID", "ReadFederation"}, runWithBackend: checkFederatedMoveRemoteEditHistory},
	{name: "federated move snapshot retained comment edit", methods: []string{"CreateComment", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID", "CommentsByIssue"}, run: checkFederatedMoveSnapshotRetainedCommentEdit},
	{name: "federated move snapshot comment from repeated import", methods: []string{"CreateComment", "EditComment", "CreateFederationEnrollment", "CreateIssue", "CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID", "CommentsByIssue"}, run: checkFederatedMoveSnapshotCommentFromRepeatedImport},
	{name: "federated move authoring gates", methods: []string{"MoveIssueProject", "SetRelayBindingConfig", "CreateRelayEnrollment", "InsertRemoteEvents"}, runWithBackend: checkFederatedMoveAuthoringGates},
	{name: "federated issue move", methods: []string{"MoveIssueProject", "IngestFederationEvents", "InsertRemoteEvents", "ReadFederation", "MaterializeFederatedProject"}, runWithBackend: checkFederatedIssueMove},
	{name: "same hub move gates", methods: []string{"MoveIssueProject"}, run: checkSameHubMoveGates},
	{name: "issue move old refs", methods: []string{"MoveIssueProject"}, run: checkMoveOldRefs},
	{name: "issue move reused old refs", methods: []string{"CreateProject", "CreateIssue", "MoveIssueProject", "IssueByShortID", "IssueByUID", "SoftDeleteIssue", "RestoreIssue", "PurgeIssue"}, run: checkMoveReusedOldRefs},
	{name: "issue move tree external claim", methods: []string{"MoveIssueProject"}, run: checkMoveTreeExternalClaim},
	{name: "issue move tree expanded fence", methods: []string{"MoveIssueProject"}, run: checkMoveTreeExpandedFence},
	{name: "issue move tree mapping collision", methods: []string{"MoveIssueProject"}, run: checkMoveTreeMappingCollision},
	{name: "issue move merge reservations", methods: []string{"MoveIssueProject", "MergeProjects"}, run: checkMergeMoveReservations},
	{name: "issue move tree", methods: []string{"MoveIssueProject"}, run: checkMoveTree},
	{name: "issue move tree guards", methods: []string{"MoveIssueProject"}, run: checkMoveTreeGuards},
	{name: "issue move tree stops at deleted issue", methods: []string{"MoveIssueProject", "SoftDeleteIssue"}, run: checkMoveTreeStopsAtDeletedIssue},
	{name: "close rechecks evidence targets", methods: []string{"CloseIssueGuarded", "SoftDeleteIssue"}, run: checkCloseRechecksEvidenceTargets},
	{name: "issue move tree archived descendant", methods: []string{"MoveIssueProject", "RemoveProject"}, run: checkMoveTreeArchivedDescendant},
	{name: "issue status move", methods: []string{"CreateProject", "CreateIssue", "CloseIssueWithEvents", "MoveIssueProject", "UpsertIssueSyncBinding", "UpsertImportMapping"}, run: checkIssueStatusMove},
	{name: "issue status settings keep content cursor", methods: []string{"CreateProject", "UpsertIssueSyncBinding"}, run: checkIssueStatusSettingsKeepContentCursor},
	{name: "issue status page isolates invalid mapping", methods: []string{"CreateProject", "CreateIssue", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding", "UpsertImportMapping"}, run: checkIssueStatusPageIsolatesInvalidMapping},
	{name: "issue status claim recovery", methods: []string{"CreateProject", "ClaimIssueSyncBinding", "UpsertIssueSyncBinding"}, run: checkIssueStatusClaimRecovery},
	{name: "external import local activity", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "CreateComment", "EditIssueAtomic", "EditIssue", "ReopenIssue"}, run: checkImportLocalActivity},
	{name: "external import presentation labels stale replay", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue", "EditIssue"}, run: checkImportPresentationLabelStaleReplay},
	{name: "external import presentation labels", methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue", "AddLabel", "RemoveLabelAndEvent", "EditIssue"}, run: checkImportPresentationLabels},
	{
		name:    "issue revision owner",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject", "IssueByID", "PatchIssueMetadata", "UnassignOwner", "UpdateOwner"},
		run:     checkIssueRevisionOwner,
	},
	{
		name:    "issue revision edits",
		methods: []string{"CreateIssue", "CreateProject", "EditIssue", "EditIssueAtomic", "IssueByID"},
		run:     checkIssueRevisionEdits,
	},
	{
		name:    "edit expected content revision",
		methods: []string{"CreateIssue", "CreateProject", "EditIssueAtomic", "EventsAfter", "IssueByID"},
		run:     checkEditExpectedContentRevision,
	},
	{
		name:    "issue revision status",
		methods: []string{"CloseIssue", "CreateIssue", "CreateProject", "IssueByID", "PatchIssueMetadata", "ReopenIssue"},
		run:     checkIssueRevisionStatus,
	},
	{
		name:    "issue revision import",
		methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID"},
		run:     checkIssueRevisionImport,
	},
	{
		name:    "issue revision author rewrite",
		methods: []string{"CreateIssue", "CreateProject", "IssueByID", "RewriteAuthorIdentity"},
		run:     checkIssueRevisionAuthorRewrite,
	},
	{
		name:    "issue revision priority",
		methods: []string{"CreateIssue", "CreateProject", "EditIssueAtomic", "IssueByID", "UpdatePriorityGuarded"},
		run:     checkIssueRevisionPriority,
	},
	{
		name:    "issue revision labels",
		methods: []string{"AddLabelAndEvent", "ChangeLabelsAndEvents", "CreateIssue", "CreateProject", "IssueByID", "RemoveLabelAndEvent"},
		run:     checkIssueRevisionLabels,
	},
	{
		name:    "issue revision links",
		methods: []string{"CreateIssue", "CreateLinkAndEvent", "CreateProject", "DeleteLinkAndEvent", "EditIssueAtomic", "IssueByID"},
		run:     checkIssueRevisionLinks,
	},
	{
		name:    "issue revision guarded lifecycle",
		methods: []string{"CloseIssue", "CreateIssue", "CreateProject", "ReopenIssueGuarded", "UpdateOwnerGuarded"},
		run:     checkIssueRevisionGuardedLifecycle,
	},
	{
		name:    "issue revision federation parity",
		methods: []string{"CreateProject", "InsertRemoteEvent", "IssueByUID", "MaterializeFederatedProject", "UpsertFederationBinding"},
		run:     checkIssueRevisionFederationParity,
	},
	{
		name:    "issue revision create initial links",
		methods: []string{"CreateIssue", "CreateProject", "IssueByID", "UpdatePriorityGuarded"},
		run:     checkIssueRevisionCreateInitialLinks,
	},
	{name: "search close message ranking", methods: []string{"SearchFTS"}, run: checkCloseMessageRanking},
	{name: "search close message words", methods: []string{"SearchFTS", "CloseIssue", "MoveIssueProject"}, run: checkCloseMessageWords},
	{name: "search close messages", methods: []string{"SearchFTS", "SearchFTSAny"}, runWithBackend: checkSearchCloseMessages},
	{name: "search status", methods: []string{"SearchFTS", "SearchFTSAny"}, run: checkSearchStatus},
	{name: "lookalike keeps rewritten body duplicate", methods: []string{"CreateProject", "CreateIssue", "SearchFTSAny"}, run: checkLookalikeKeepsRewrittenBodyDuplicate},
	{name: "lookalike finds equivalent title", methods: []string{"CreateProject", "CreateIssue", "SearchFTSAny"}, run: checkLookalikeFindsEquivalentTitle},
	{name: "duplicate survives higher word count distractors", methods: []string{"CreateProject", "CreateIssue", "SearchFTSAny"}, run: checkDuplicateSurvivesHigherWordCountDistractors},
	{name: "restricted search reads", methods: []string{"AddLabel", "CreateComment", "CreateIssue", "CreateProject", "SearchFTS", "SearchFTSAny"}, run: checkRestrictedSearchReads},
	{
		name:    "search assignment expiry",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject", "SearchFTS", "SearchFTSAny"},
		run:     checkSearchRoundTripsAssignmentExpiry,
	},
	{
		name:    "list ordering",
		methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "ListAllIssues", "ListIssues"},
		run:     checkListOrdering,
	},
	{
		name:    "lifecycle",
		methods: []string{"InstanceUID", "Path", "RefreshInstanceUID", "RetryTransient", "SchemaVersion"},
		run:     checkLifecycle,
	},
	{
		name:    "instance creation time",
		methods: []string{"ImportReplay", "InstanceCreatedAt", "InstanceUID"},
		run:     checkInstanceCreatedAt,
	},
	{
		name: "projects",
		methods: []string{
			"CreateProject", "CreateProjectAndEvent", "CreateProjectWithUID", "CreateProjectWithUIDAndEvent",
			"ListProjects", "ListProjectsIncludingArchived", "ProjectByID", "ProjectByName",
			"ProjectByNameIncludingArchived", "ProjectByUID", "ProjectByUIDTx", "RenameProject", "RenameProjectAndEvent",
		},
		run: checkProjects,
	},
	{
		name: "issue event atomicity",
		methods: []string{
			"CreateIssue", "CreateProject", "EventsAfter", "IssueByID", "IssueByShortID", "IssueByUID",
			"ListIssues", "MaxEventID",
		},
		run: checkIssueEventAtomicity,
	},
	{
		name: "project aliases",
		methods: []string{
			"AliasByID", "AliasByIdentity", "AttachAlias", "BatchProjectAliases", "CreateProject", "HardDeleteProject",
			"LatestAliasForProject", "ProjectAliases", "ProjectByID", "ReassignAlias",
		},
		run: checkProjectAliases,
	},
	{
		name:    "idempotency",
		methods: []string{"AcquireIdempotencyLock", "CreateComment", "CreateIssue", "CreateProject", "LookupCommentIdempotency", "LookupIdempotency", "LookupIssueMutationIdempotency"},
		run:     checkIdempotency,
	},
	{
		name:    "historical close receipts",
		methods: []string{"CreateIssue", "CreateProject", "CloseIssueGuarded", "MoveIssueProject", "SoftDeleteIssue", "LookupIssueMutationIdempotencyByIssue"},
		run:     checkHistoricalCloseReceipts,
	},
	{
		name:    "concurrent uniqueness",
		methods: []string{"CreateProject", "ListProjects"},
		run:     checkConcurrentUniqueness,
	},
	{
		name: "purge reset",
		methods: []string{
			"CreateIssue", "CreateProject", "ExportPurgeLog", "ExportSequences",
			"IssueByUID", "PurgeIssue", "PurgeResetCheck",
		},
		run: checkPurgeReset,
	},
	{
		name: "purge preserves signed peer event",
		methods: []string{
			"ApplyUpstreamAttribution", "CreateIssue", "CreateLinkAndEvent", "CreateProject",
			"ExportAttribution", "ExportEvents", "ImportReplay", "LeaveFederationReplica",
			"PurgeIssue", "PinRootAuthority", "UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunPurgePreservesSignedPeerEvent(t, store, backend)
			return nil
		},
	},
	{
		name: "project purge preserves signed peer event",
		methods: []string{
			"ApplyUpstreamAttribution", "CreateIssue", "CreateLinkAndEvent", "CreateProject",
			"ExportAttribution", "ExportEvents", "ImportReplay", "LeaveFederationReplica",
			"PurgeProject", "PinRootAuthority", "RemoveProject", "UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunProjectPurgePreservesSignedPeerEvent(t, store, backend)
			return nil
		},
	},
	{
		name: "live-only backup preserves signed soft-deleted peer",
		methods: []string{
			"ApplyUpstreamAttribution", "CreateIssue", "CreateLinkAndEvent", "CreateProject",
			"ExportAttribution", "ExportEvents", "ImportReplay", "PinRootAuthority",
			"SoftDeleteIssue", "UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunLiveOnlyBackupPreservesSignedSoftDeletedPeer(t, store, backend)
			return nil
		},
	},
	{
		name: "project purge removes relay metadata",
		methods: []string{
			"CreateProject", "ExportAttribution", "ExportMeta", "ExportProjects", "ExportEvents",
			"ImportReplay", "LeaveFederationReplica", "PinRootAuthority",
			"PurgeProject", "RemoveProject", "RotateRootAuthority", "SetRelayBindingConfig",
			"UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunProjectPurgeRemovesRelayMetadata(t, store, backend)
			return nil
		},
	},
	{
		name: "project merge removes relay metadata",
		methods: []string{
			"CreateProject", "ExportAttribution", "ExportMeta", "ExportProjects", "ExportEvents",
			"ImportReplay", "LeaveFederationReplica", "MergeProjects",
			"PinRootAuthority", "RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunProjectMergeRemovesRelayMetadata(t, store, backend)
			return nil
		},
	},
	{
		name: "archived detached relay metadata retains root keys",
		methods: []string{
			"CreateProject", "ExportAttribution", "LeaveFederationReplica",
			"PinRootAuthority", "RemoveProject", "RotateRootAuthority", "SetRelayBindingConfig",
			"UpsertFederationBinding",
		},
		run: func(t *testing.T, store db.Storage) error {
			RunArchivedDetachedRelayMetadataRetainsRootKeys(t, store)
			return nil
		},
	},
	{
		name:    "archived detached receipt export retains root keys",
		methods: []string{"ApplyUpstreamAttribution", "CreateIssue", "CreateProject", "ExportAttribution", "ImportReplay", "LeaveFederationReplica", "PinRootAuthority", "RemoveProject", "UpsertFederationBinding"},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunArchivedDetachedReceiptExport(t, store, backend)
			return nil
		},
	},
	{
		name: "project lifecycle",
		methods: []string{
			"AttachAlias", "CountOpenIssues", "CreateIssue", "CreateProject", "DetachProjectAlias",
			"ExportProjectPurgeLog", "ProjectAliases", "ProjectByID", "PurgeProject", "PurgeResetCheck",
			"RemoveProject", "RestoreProject",
		},
		run: checkProjectLifecycle,
	},
	{
		name: "issue lifecycle",
		methods: []string{
			"BatchProjectStats", "ClaimOwner", "CloseIssue", "CloseIssueGuarded", "CloseIssueWithEvents", "CreateIssue", "CreateProject", "EditIssue",
			"InsertRemoteEvent", "IssueByShortID", "IssueUIDPrefixMatch", "ListAllIssues", "ReopenIssue", "RestoreIssue",
			"SoftDeleteIssue", "UpdateOwner", "UpdatePriority",
		},
		run: checkIssueLifecycle,
	},
	{
		name: "event queries",
		methods: []string{
			"CreateIssue", "CreateProject", "EventsByUIDs", "EventsInWindow", "MaxFederationBaselineEventID",
			"MaxLocalOriginEventID",
		},
		run: checkEventQueries,
	},
	{
		name: "event reference project scope",
		methods: []string{
			"CloseIssueWithEvents", "CreateIssue", "CreateLink", "CreateProject", "EventsAfter", "MoveIssueProject",
			"EventsInWindow", "InsertCloseThrottledEvent", "InsertRemoteEvent", "SearchFTS",
		},
		run: func(t *testing.T, store db.Storage) error {
			RunEventReferenceProjectScope(t, store)
			return nil
		},
	},
	{
		name: "event release exposure",
		methods: []string{
			"CloseIssueWithEvents", "CreateIssue", "CreateLinkAndEvent", "CreateProject", "EventsAfter", "EventsInWindow",
			"InsertRemoteEvent", "MoveIssueProject",
		},
		run: func(t *testing.T, store db.Storage) error {
			RunEventReleaseExposure(t, store)
			return nil
		},
	},
	{
		name:    "uid-only event subject out of reach",
		methods: []string{"CreateIssue", "CreateProject", "EventsAfter", "MoveIssueProject"},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			RunUIDOnlyEventSubjectOutOfReach(t, store, backend)
			return nil
		},
	},
	{
		name:    "archived federation root pin export",
		methods: []string{"CreateProject", "ExportAttribution", "PinRootAuthority", "RemoveProject", "UpsertFederationBinding"},
		run: func(t *testing.T, store db.Storage) error {
			RunArchivedFederationPinExport(t, store)
			return nil
		},
	},
	{
		name: "archive and leave avoids relay debt",
		methods: []string{
			"CreateProject", "FederationBindingByProject", "LeaveFederationReplica", "PinRootAuthority", "RemoveProject",
			"SetRelayBindingConfig", "UpsertFederationBinding",
		},
		run: func(t *testing.T, store db.Storage) error {
			RunArchiveAndLeaveDoesNotCreateRelayDebt(t, store)
			return nil
		},
	},
	{
		name: "issue create envelope",
		methods: []string{
			"CreateIssue", "CreateProject", "ListIssues", "MaxEventID",
		},
		run: checkIssueCreateEnvelope,
	},
	{
		name:    "concurrent issue identity",
		methods: []string{"CreateIssue", "CreateProject"},
		run:     checkConcurrentIssueIdentity,
	},
	{name: "claim next ready after merge", methods: []string{"ClaimNextReady", "MergeProjects"}, run: claimnext.AfterMerge},
	{name: "claim next ready concurrent", methods: []string{"ClaimNextReady"}, run: claimnext.Concurrent},
	{name: "claim next ready selection", methods: []string{"ClaimNextReady"}, run: claimnext.Selection},
	{name: "claim next ready leases", methods: []string{"ClaimNextReady", "AcquireClaim"}, run: claimnext.Leases},
	{
		name:    "concurrent owner claim",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject"},
		run:     checkConcurrentOwnerClaim,
	},
	{
		name:    "concurrent guarded owner claim",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject", "IssueByID"},
		run:     checkConcurrentGuardedOwnerClaim,
	},
	{
		name:    "timed assignment owner mutations",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject", "EditIssue", "EditIssueAtomic", "UnassignOwner", "UpdateOwner"},
		run:     checkTimedAssignmentOwnerMutations,
	},
	{
		name:    "bounded assignment expiry",
		methods: []string{"ClaimOwner", "CloseIssue", "CreateIssue", "CreateProject", "ExpireAssignments", "IssueByID"},
		run:     checkBoundedAssignmentExpiry,
	},
	{
		name:    "expired assignment attention handoff",
		methods: []string{"ClaimOwner", "CreateIssue", "CreateProject", "ExpireAssignments", "IssueByID", "PatchIssueMetadata"},
		run:     checkExpiredAssignmentAttentionHandoff,
	},
	{name: "expired assignment federation replay", runWithBackend: checkExpiredAssignmentFederationReplay},
	{
		name:    "expected owner unassign",
		methods: []string{"CreateIssue", "CreateProject", "UnassignOwner"},
		run:     checkExpectedOwnerUnassign,
	},
	{
		name:    "concurrent expected owner unassign",
		methods: []string{"CreateIssue", "CreateProject", "IssueByID", "UnassignOwner", "UpdateOwner"},
		run:     checkConcurrentExpectedOwnerUnassign,
	},
	{
		name: "comments",
		methods: []string{
			"CommentBodyByID", "CommentsByIssue", "CreateComment", "CreateIssue", "CreateProject",
			"EditComment", "IssueByID", "RewriteAuthorIdentity",
		},
		run: checkComments,
	},
	{
		name: "labels",
		methods: []string{
			"AddLabel", "AddLabelAndEvent", "CreateIssue", "CreateProject", "HasLabel", "LabelByEndpoints",
			"LabelCounts", "LabelsByIssue", "LabelsByIssues", "LabelsForIssue", "RemoveLabel",
			"RemoveLabelAndEvent", "SoftDeleteIssue",
		},
		run: checkLabels,
	},
	{
		name: "change labels",
		methods: []string{
			"AddLabel", "ChangeLabelsAndEvents", "CreateIssue", "CreateProject", "EventsAfter", "IssueByID",
			"LabelsByIssue",
		},
		run: checkChangeLabels,
	},
	{
		name: "links and relationship projections",
		methods: []string{
			"ChildrenOfIssue", "CloseIssue", "CreateIssue", "CreateLink",
			"CreateLinkAndEvent", "CreateProject", "DeleteLinkAndEvent", "DeleteLinkByID",
			"LinkByEndpoints", "LinkByID", "LinksByIssue", "OpenChildrenOf", "ParentOf",
			"ParentShortIDsByIssues",
		},
		run: checkLinksAndRelationshipProjections,
	},
	{
		name: "issue relationships",
		methods: []string{
			"CreateIssue", "CreateLink", "CreateProject", "LinkedChildrenByIssues", "LinkedIssuesByIDs",
			"RelationshipsByIssues", "RemoveProject", "SoftDeleteIssue",
		},
		run: checkIssueRelationships,
	},
	{
		name: "restricted relationship reads",
		methods: []string{
			"ChildrenOfIssue", "CreateIssue", "CreateLink", "CreateProject", "LinkedChildrenByIssues",
			"LinkedIssuesByIDs", "ParentShortIDsByIssues", "ReadyIssues", "ReadyIssuesGlobal", "RelationshipsByIssues",
		},
		run: checkRestrictedRelationshipReads,
	},
	{
		name: "archived link targets",
		methods: []string{
			"CreateIssue", "CreateLink", "CreateLinkAndEvent", "CreateProject", "EditIssueAtomic",
			"IssueByID", "LinksByIssue", "RemoveProject",
		},
		run: checkArchivedLinkTargets,
	},
	{
		name:    "ready assignment expiry",
		methods: []string{"CreateProject", "CreateIssue", "ClaimOwner", "ReadyIssues", "ReadyIssuesGlobal", "IssueByID", "MaxEventID", "PatchIssueMetadata", "AddLabel", "CreateLink"},
		run:     checkReadyAssignmentExpiry,
	},
	{
		name:    "comment embedding content",
		methods: []string{"ListCommentContent", "CommentContentByUIDs"},
		run:     checkCommentEmbeddingContent,
	},
	{
		name: "ready queues and discovery",
		methods: []string{
			"AddLabel", "CloseIssue", "CreateComment", "CreateIssue", "CreateLink", "CreateProject", "EditIssue",
			"IssueQualifiersByUIDs", "ListAllIssues", "ListIssueContent", "PatchIssueMetadata", "ReadyIssues", "ReadyIssuesGlobal", "SearchFTS",
			"SearchFTSAny", "SoftDeleteIssue",
		},
		run: checkReadyQueuesAndDiscovery,
	},
	{
		name:    "ready priority ordering",
		methods: []string{"CreateProject", "CreateIssue", "ReadyIssues", "ReadyIssuesGlobal"},
		run:     checkReadyPriorityOrder,
	},
	{
		name: "api tokens and system project",
		methods: []string{
			"CreateAPIToken", "CreateComment", "CreateIssue", "CreateProject", "EnsureSystemProject",
			"APITokenByID", "IssueInScope", "IssueScopedMembers", "IssueScopedTokenTransactionFence", "ListAPITokens", "ListProjects", "ProjectByID",
			"ResolveAPIToken", "RevokeAPIToken", "SystemProject",
		},
		run: checkAPITokensAndSystemProject,
	},
	{
		name:           "read-only token digest isolation",
		methods:        []string{"CreateAPIToken", "ResolveAPIToken"},
		runWithBackend: checkReadOnlyTokenDigestIsolation,
	},
	{
		name:    "legacy attention recurrence",
		methods: []string{"CreateProject", "CreateIssue", "CreateRecurrence", "CreateRecurrenceForIssue", "PatchRecurrence", "MaterializeNext", "IssueByID"},
		run:     checkLegacyAttentionRecurrence,
	},
	{
		name:    "reclosing an earlier occurrence",
		methods: []string{"CreateProject", "CreateIssue", "CreateRecurrenceForIssue", "CloseIssueWithEvents", "ReopenIssue", "PatchRecurrence", "GetRecurrenceByID", "ListRecurrencesByProject", "IssueByUID", "ListIssues"},
		run:     checkReclosingEarlierOccurrence,
	},
	{
		name: "recurrences",
		methods: []string{
			"CloseIssueWithEvents", "CreateIssue", "CreateProject", "CreateRecurrence", "CreateRecurrenceForIssue", "EventsAfter", "GetRecurrenceByID",
			"GetRecurrenceByUID", "IssueByID", "LabelsForIssue", "ListIssues", "ListRecurrencesByProject",
			"MaterializeNext", "PatchRecurrence", "PurgeIssue", "SoftDeleteRecurrence",
		},
		run: checkRecurrences,
	},
	{
		name: "close audit queries",
		methods: []string{
			"CloseIssue", "CreateIssue", "CreateLink", "CreateProject", "InsertCloseThrottledEvent",
			"RecentSameMessageClose", "RecentSiblingCloses", "RemoveProject",
		},
		run: checkCloseAuditQueries,
	},
	{
		name:    "issue_sync_expected_binding",
		methods: []string{"CreateProject", "UpsertIssueSyncBinding"},
		run:     checkIssueSyncExpectedBinding,
	},
	{
		name:    "issue_status_content_warning",
		methods: []string{"CreateProject", "UpsertIssueSyncBinding", "ClaimIssueSyncBinding", "RecordIssueSyncSuccess", "IssueSyncBindingByID", "IssueSyncStatusByBinding"},
		run:     checkIssueStatusContentWarning,
	},
	{
		name:    "issue sync distinct providers",
		methods: []string{"CreateProject", "UpsertIssueSyncBinding", "IssueSyncBindingByProjectProvider", "IssueSyncStatusByBinding", "DisableIssueSyncBindingByID", "IssueSyncBindingByID", "CreateIssue", "UpsertImportMapping", "CloseIssue", "ReopenIssue"},
		run:     checkIssueSyncDistinctProviders,
	},
	{
		name: "issue sync lifecycle",
		methods: []string{
			"ClaimIssueSyncBinding", "CreateProject", "DisableIssueSyncBindingByID", "IssueSyncBindingByID",
			"IssueSyncStatusByBinding", "ListDueIssueSyncBindings", "NextIssueSyncDue",
			"RecordIssueSyncError", "RecordIssueSyncSuccess", "RefreshIssueSyncBinding", "UpsertIssueSyncBinding",
		},
		run: checkIssueSyncLifecycle,
	},
	{
		name: "notion_sync",
		methods: []string{
			"ClaimIssueSyncBinding", "CreateProject", "DisableIssueSyncBindingByID", "IssueSyncBindingByID",
			"IssueSyncStatusByBinding", "ListDueIssueSyncBindings",
			"RecordIssueSyncError", "RecordIssueSyncSuccess", "RefreshIssueSyncBinding", "UpsertIssueSyncBinding",
			"ImportBatch", "UpsertFederationBinding", "CreateExternalRootBinding", "RemoveProject",
			"CreateIssue", "UpsertImportMapping", "ImportMappingBySource", "PauseExternalRootBinding",
		},
		run: checkNotionSyncStorage,
	},
	{
		name: "metadata and atomic edit",
		methods: []string{
			"CreateIssue", "CreateProject", "DesignateInboxProject", "EditIssueAtomic", "EventsAfter", "IssueByID",
			"LinkByEndpoints", "ListIssueContent", "PatchIssueMetadata", "PatchProjectMetadata", "ProjectByID",
		},
		run: checkMetadataAndAtomicEdit,
	},
	{
		name: "due notifications",
		methods: []string{
			"CreateIssue", "CreateProject", "IssueByID", "ListDueNotificationIssueIDs", "ReconcileDueNotification",
		},
		run: checkDueNotifications,
	},
	{
		name: "due notification candidates",
		run:  checkDueNotificationCandidates,
	},
	{
		name: "due notification unblocked",
		methods: []string{
			"CloseIssue", "CreateIssue", "CreateLink", "CreateProject", "DeleteLinkByID", "EnableProjectFederation", "ImportBatch",
			"ImportMappingBySource", "IngestFederationEvents", "IssueByID", "IssueByUID", "LinkByEndpoints", "ListDueNotificationIssueIDs",
			"PatchIssueMetadata", "ReconcileDueNotification", "RemoveProject", "RenameProject", "ReopenIssue", "SoftDeleteIssue", "UpsertFederationBinding",
		},
		run: checkDueNotificationUnblocked,
	},
	{
		name: "scheduled reached",
		methods: []string{
			"CloseIssue", "CreateIssue", "CreateProject", "EventsByUIDs", "IssueByID", "PatchIssueMetadata",
			"ReconcileDueNotification",
		},
		run: checkScheduledReached,
	},
	{
		name: "scheduled reached floor",
		methods: []string{
			"CreateIssue", "CreateProject", "CreateRecurrenceForIssue", "EnableProjectFederation",
			"EnsureScheduledReachedFloor", "InsertRemoteEvent", "PatchIssueMetadata", "ReconcileDueNotification",
		},
		run: checkScheduledReachedFloor,
	},
	{
		name: "due notification timezones",
		run:  checkDueNotificationTimezones,
	},
	{
		name: "due notification federated clear",
		run:  checkDueNotificationFederatedClear,
	},
	{
		name: "import mappings",
		methods: []string{
			"AddLabel", "CreateComment", "CreateIssue", "CreateLink", "CreateProject",
			"ImportMappingBySource", "ImportMappingsByProjectSource", "UpsertImportMapping",
		},
		run: checkImportMappings,
	},
	{
		name: "external root durable state",
		methods: []string{
			"ClaimExternalRootBinding", "ClaimExternalRootBindingForManualAction", "ClaimExternalRootBindingForManualReconcile",
			"ClearPendingExternalComment", "CreateExternalRootBinding",
			"CreateComment", "CreateIssue", "CreateProject", "CreateProjectWithUID", "EnableProjectFederation",
			"ExternalFieldStates", "ExternalRootBindingByExternalKey", "ExternalRootBindingByID",
			"ExternalRootBindingByIssue", "ImportCommentMappingsByIssue", "ImportMappingBySource", "IngestFederationEvents",
			"IssueByUID", "ListDueExternalRootBindings", "ListExternalFieldMappings",
			"PauseExternalRootBinding", "PendingFederationPushEvents", "RecordExternalRootError",
			"RecordExternalRootSuccess", "ReleaseExternalRootClaim", "RenewExternalRootClaim", "ResolveExternalFieldConflict",
			"ResumeExternalRootBinding", "SetPendingExternalComment", "UnbindExternalRootBinding",
			"UnmapExternalField", "UpsertExternalFieldMapping", "UpsertExternalFieldState",
		},
		runWithBackend: checkExternalRootBindings,
	},
	{
		name: "external root safety invariants",
		methods: []string{
			"ApplyExternalFieldProjection", "ApplyExternalRootProjection", "ClaimExternalRootBinding", "ClearPendingExternalComment", "CreateComment", "CreateLink",
			"CloseIssue", "ExternalRootBindingByID", "EnsureExternalRootLifecycleRequest", "HasLabel", "ImportMappingBySource", "IssueByID",
			"ListDueExternalRootBindings", "ListExternalFieldMappings", "PauseExternalRootBinding", "ReleaseExternalRootClaim", "RemoveLabelAndEvent", "RemoveProject",
			"ImportReplay", "ReopenIssue", "ResolveExternalFieldConflict", "RestoreProject", "ResumeExternalRootBinding", "SetPendingExternalComment", "UpsertExternalCommentProjection",
			"DeleteLinkByID", "SoftDeleteIssue", "UnbindExternalRootBinding", "UnmapExternalField", "UpsertExternalFieldMapping", "UpsertExternalFieldState", "UpsertFederationBinding", "UpsertImportMapping",
		},
		runWithBackend: checkExternalRootSafetyInvariants,
	},
	{
		name: "external root content ownership",
		methods: []string{
			"ApplyExternalRootProjection", "CreateExternalRootBinding", "CreateIssue", "CreateProject", "CreateProjectWithUID",
			"EditIssue", "EditIssueAtomic", "EnableProjectFederation", "ImportBatch",
			"ImportMappingBySource", "IngestFederationEvents", "IssueByID", "MaxEventID",
			"PauseExternalRootBinding", "UnbindExternalRootBinding", "UpsertImportMapping", "UpsertIssueSyncBinding",
		},
		runWithBackend: checkExternalRootContentOwnership,
	},
	{
		name: "project relocation",
		methods: []string{
			"AcquireClaim", "ClaimStatusReadOnly", "CountLiveClaims", "CountPendingClaims", "CreateIssue",
			"ClaimExternalRootBinding", "CreateExternalRootBinding", "CreateLink", "CreateProject", "CreateRecurrence", "EnqueuePendingClaim",
			"EventsAfter", "ExternalRootBindingByID", "ImportMappingBySource", "IssueByID", "LinkByEndpoints",
			"ListPendingClaimRequestsForIssue", "MaterializeNext", "MoveIssueProject", "RemoveProject", "UnbindExternalRootBinding",
			"MaxEventID", "ReleaseExternalRootClaim", "UpsertFederationBinding", "UpsertImportMapping", "UpsertIssueSyncBinding",
		},
		run: checkProjectRelocation,
	},
	{
		name: "project merge",
		methods: []string{
			"AttachAlias", "ClaimExternalRootBinding", "CreateExternalRootBinding", "CreateIssue", "CreateLink", "CreateProject",
			"CreateRecurrence", "EventsAfter", "ExternalRootBindingByID", "ImportMappingBySource",
			"IssueByID", "IssueByShortID", "LinksByIssue", "MergeProjects", "ProjectAliases",
			"ListRecurrencesByProject", "PatchProjectMetadata", "ProjectByID", "PurgeIssue", "ReleaseExternalRootClaim", "RemoveProject",
			"SetCronProjectPause", "SystemProject", "UpsertImportMapping", "UpsertIssueSyncBinding",
		},
		run: checkProjectMerge,
	},
	{
		name: "active projection exports",
		methods: []string{
			"AddLabel", "AttachAlias", "CreateComment", "CreateIssue", "CreateLink", "CreateProject",
			"CreateRecurrence", "ExportComments", "ExportEvents", "ExportImportMappings", "ExportIssueLabels",
			"ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta",
			"ExportProjectAliases", "ExportProjects", "ExportRecurrences", "SoftDeleteIssue", "UpsertImportMapping",
			"UpsertIssueSyncBinding",
		},
		run: checkActiveProjectionExports,
	},
	{
		name: "claim lease lifecycle",
		methods: []string{
			"AcquireClaim", "ClaimStatus", "ClaimStatusReadOnly", "CloseIssueWithEvents", "CountLiveClaims",
			"CountPendingClaims", "CreateIssue", "CreateProject", "EnableProjectFederation",
			"ExpireTimedClaims", "ExpireTimedClaimsForProject",
			"ForceReleaseClaim", "ReleaseClaim", "RenewClaim", "SoftDeleteIssue",
		},
		run: checkClaimLeaseLifecycle,
	},
	{
		name: "pending claim and cache lifecycle",
		methods: []string{
			"ApplyClaimStatus", "CheckClaimGate", "ClaimStatusReadOnly", "ClaimStatusRefreshError",
			"ClearClaimStatusRefreshError", "CountPendingClaims", "CreateIssue", "CreateProject",
			"EnqueuePendingClaim", "ExportIssueClaims", "ExportPendingClaimRequests",
			"ListPendingClaimRequests", "ListPendingClaimRequestsForIssue",
			"MarkClaimStatusRefreshError", "MarkPendingClaimAccepted", "MarkPendingClaimAttempt", "RejectPendingClaim",
			"ResolvePendingClaim", "SoftDeleteIssue", "UpsertClaimCache",
		},
		runWithBackend: checkPendingClaimAndCacheLifecycle,
	},
	{
		name:    "claim cleanup",
		methods: []string{"ClaimCleanupRequests", "FinishClaimCleanup"},
		run:     checkClaimCleanup,
	},
	{
		name: "claim violation queries",
		methods: []string{
			"AcquireClaim", "CreateIssue", "CreateProject", "ReleaseClaim",
			"UnresolvedClaimViolationsForIssue", "UnresolvedClaimViolationsForProject",
		},
		runWithBackend: checkClaimViolationQueries,
	},
	{
		name:    "federation spoke names",
		methods: []string{"CreateProject", "RemoveProject", "PurgeProject", "CreateFederationEnrollment", "ListFederationSpokeNames", "SetFederationSpokeName", "ListFederationEnrollments", "ExportMeta", "ExportProjects", "ExportFederationEnrollments", "ImportReplay"},
		run:     func(t *testing.T, store db.Storage) error { RunFederationSpokeNames(t, store); return nil },
	},
	{
		name: "federation control lifecycle",
		methods: []string{
			"ActiveFederationQuarantine", "ActiveFederationQuarantinesByProject",
			"AdvanceFederationPullCursor", "AdvanceFederationPushCursor", "AuthorizeFederationToken",
			"ClearFederationSyncError", "CloseIssueWithEvents", "CountActiveFederationEnrollments", "CreateFederationEnrollment",
			"CreateProjectFederationEnrollment",
			"CreateIssue", "CreateLink", "CreateProject", "EnableFederationPush", "ExportFederationBindings",
			"ExportFederationEnrollments", "ExportFederationQuarantine", "ExportFederationSyncStatus",
			"FederationBindingByProject", "FederationEnrollmentTransactionFence",
			"FederationSyncStatusByProject", "FindActiveFederationEnrollment", "ListFederationBindings",
			"ListFederationEnrollments", "LinkByEndpoints", "PurgeIssue", "RecordFederationQuarantine", "RecordFederationSyncError",
			"RecordFederationSyncPullStarted", "RecordFederationSyncPullSuccess", "RecordFederationHeldPullSuccess",
			"RecordFederationSyncPushStarted", "RecordFederationSyncPushSuccess",
			"RecordFederationSyncReset", "RetryFederationQuarantine", "RevokeFederationEnrollment",
			"SkipFederationQuarantine", "UpsertFederationBinding",
		},
		run: checkFederationControlLifecycle,
	},
	{
		name: "federation binding endpoint rebind",
		methods: []string{
			"CreateProject", "FederationBindingByProject", "RebindFederationBinding",
			"UpsertFederationBinding",
		},
		run: checkFederationBindingEndpointRebind,
	},
	{
		name: "federation enrollment rotation",
		methods: []string{
			"CreateFederationEnrollment", "CreateProject", "ListFederationEnrollments",
			"RotateFederationEnrollment",
		},
		runWithBackend: checkFederationEnrollmentRotation,
	},
	{
		name: "project federation enrollment scope",
		methods: []string{
			"CreateFederationEnrollment", "CreateProject", "ListFederationEnrollments",
			"ListProjectFederationEnrollments", "RevokeFederationEnrollment",
		},
		run: checkProjectFederationEnrollmentScope,
	},
	{name: "federation rejoin cron dependents", run: checkFederationRejoinCronDependents},
	{name: "federation rejoin reset retention", run: checkFederationRejoinResetRetention},
	{name: "federation rejoin local events", run: checkFederationRejoinLocalEvents, methods: []string{"FederationKeptIssue", "HasKeptFederationEvents", "KeepFederationEventLocal", "KeepFederationDependentLocal"}},
	{name: "federation rejoin move gate", run: checkFederationRejoinMoveGate},
	{name: "federation rejoin comment reply", methods: []string{"KeepFederationCommentDependentLocal"}, run: checkFederationRejoinCommentReply},
	{
		name:    "federation materializing event",
		methods: []string{"CreateProject", "CreateIssue", "UpsertFederationBinding", "MoveIssueProject", "PendingFederationPushEvents", "EventsAfter", "IsFederationEventAcknowledged", "AcknowledgeFederationPushEvents"},
		run:     checkFederationMaterializingEvent,
	},
	{
		name:    "federation push snapshot runs",
		methods: []string{"CreateProject", "CreateIssue", "InsertRemoteEvent", "PendingFederationPushEvents"},
		run:     checkFederationPushSnapshotRuns,
	},
	{
		name: "federation event transport",
		methods: []string{
			"AddLabelAndEvent", "CommentsByIssue", "CreateComment", "CreateIssue", "CreateLinkAndEvent",
			"CreateProject", "CreateProjectWithUID", "EditIssueAtomic", "EnableProjectFederation",
			"EventsByUIDs", "IngestFederationEvents", "InsertRemoteEvent", "IssueByUID",
			"LabelByEndpoints", "LinkByEndpoints", "PendingFederationPushEvents",
			"PendingFederationPushStats", "ReconcileLocalFederationEcho", "UpsertFederationBinding",
		},
		runWithBackend: checkFederationEventTransport,
	},
	{
		name: "federation reset lifecycle",
		methods: []string{
			"AcquireClaim", "CountLiveClaims", "CountPendingClaims", "CreateExternalRootBinding", "CreateIssue", "CreateProject",
			"EnqueuePendingClaim", "EventsAfter", "ExternalRootBindingByID", "FederationBindingByProject", "IssueByUID", "MaxEventID",
			"RecordFederationQuarantine", "ResetFederatedProject", "ResetFederatedProjectIfNoPendingPush",
			"UnbindExternalRootBinding", "UpsertFederationBinding",
		},
		runWithBackend: checkFederationResetLifecycle,
	},
	{
		name: "federation projection lifecycle",
		methods: []string{
			"AcquireClaim", "CommentsByIssue", "CountLiveClaims", "CreateComment", "CreateIssue",
			"CreateProject", "CreateProjectWithUID", "EnableProjectFederation", "EventsAfter",
			"FederationBindingByProject", "InsertRemoteEvent", "IssueByUID", "LabelsForIssue",
			"LeaveFederationReplica", "MaterializeFederatedProject", "MaxEventID", "ProjectByID",
			"RefreshProjectFederationBaseline", "UpsertFederationBinding",
		},
		run: checkFederationProjectionLifecycle,
	},
	{
		name: "federation teammate remote validation",
		methods: []string{
			"CreateProject", "EventsByUIDs", "InsertRemoteEvent", "IssueByUID",
			"MaterializeFederatedProject", "UpsertFederationBinding",
		},
		run: checkFederationTeammateRemoteValidation,
	},
	{
		name: "federation ingest lifecycle",
		methods: []string{
			"AcquireClaim", "CommentsByIssue", "CreateProject", "EnableProjectFederation",
			"EventsByUIDs", "IngestFederationEvents", "IssueByUID",
			"UnresolvedClaimViolationsForIssue",
		},
		run: checkFederationIngestLifecycle,
	},
	{
		name: "federation ingest actor rebind retry",
		methods: []string{
			"CommentsByIssue", "CreateFederationEnrollment", "CreateProject", "EnableProjectFederation", "EventsByUIDs",
			"IngestFederationEvents", "InsertRemoteEvent", "IssueByUID", "MaxEventID",
		},
		run: checkFederationIngestActorRebindRetry,
	},
	{
		name: "federation adoption ingest lifecycle",
		methods: []string{
			"CreateFederationEnrollment", "CreateProject", "EnableProjectFederation",
			"IngestFederationEvents", "IssueByUID", "ListFederationEnrollments",
		},
		run: checkFederationAdoptionIngestLifecycle,
	},
	{
		name:    "federation link history",
		methods: []string{"CreateProject", "EnableProjectFederation", "IngestFederationEvents", "IssueByUID", "LinksByIssue", "MaterializeFederatedProject"},
		run:     checkFederationLinkHistory,
	},
	{
		name: "federation snapshot link dates",
		methods: []string{
			"CreateProject", "CreateIssue", "CreateLink", "EnableProjectFederation",
			"EventsAfter", "DeleteLinkByID", "MaterializeFederatedProject", "LinkByEndpoints",
		},
		run: checkFederationSnapshotLinkDates,
	},
	{
		name: "federation project adoption",
		methods: []string{
			"AcquireClaim", "AdoptProjectIntoFederation", "CountLiveClaims", "CountPendingClaims",
			"CreateComment", "CreateExternalRootBinding", "CreateIssue", "CreateProject", "EnqueuePendingClaim", "EventsAfter",
			"FederationBindingByProject", "IssueByUID", "PatchProjectMetadata",
			"PendingFederationPushStats", "ProjectByID", "RemoveProject",
		},
		run: checkFederationProjectAdoption,
	},
	{
		name: "federation adoption after disconnect",
		methods: []string{
			"AckRelayDeliveries", "AdoptProjectIntoFederation", "ApplyUpstreamAttribution",
			"CreateIssue", "CreateProject", "ExportAttribution", "ExportRelayState",
			"LeaveFederationReplica", "PendingRelayDeliveries", "PinRootAuthority",
			"RotateRootAuthority", "SetRelayBindingConfig", "UpsertFederationBinding",
		},
		run: checkFederationAdoptionAfterDisconnect,
	},
	{
		name: "federation adoption project access",
		methods: []string{
			"AdoptProjectIntoFederation", "CreateProject", "CreateTeam", "ProjectAccessPolicy",
			"ProjectAccessRevision", "SetProjectAccessPolicy",
		},
		run: func(t *testing.T, store db.Storage) error {
			return checkAdoptionPreservesProjectAccessPolicy(t, store)
		},
	},
	{
		name: "federation enrollment project export",
		methods: []string{
			"CreateAPIToken", "CreateProject", "CreateRelayEnrollment", "ExportFederationEnrollments",
			"ImportReplay", "PinRootAuthority", "UpsertFederationBinding",
		},
		runWithBackend: func(t *testing.T, store db.Storage, backend Backend) error {
			return checkProjectScopedRelayEnrollmentExportRoundTrip(t, store, backend)
		},
	},
	{
		name:    "empty federation attachment",
		methods: []string{"AdoptProjectIntoFederation", "CreateProjectAndEvent", "CreateIssue", "CreateRecurrence", "PatchProjectMetadata", "PendingFederationPushEvents", "EventsAfter", "ImportReplay"},
		run:     checkEmptyFederationAttachment,
	},
	{
		name: "external import lifecycle",
		methods: []string{
			"AddLabel", "ClaimIssueSyncBinding", "CommentsByIssue", "CreateLink", "CreateProject",
			"EventsAfter", "ImportBatch", "ImportMappingBySource", "IssueByID", "LabelsByIssue",
			"LinkByEndpoints", "LinkByID", "ListIssues", "UpsertFederationBinding",
			"UpsertIssueSyncBinding",
		},
		run: checkExternalImportLifecycle,
	},
	{
		name: "external import edge cases",
		methods: []string{
			"CommentsByIssue", "CreateLink", "CreateProject", "EditIssue", "ImportBatch",
			"ImportMappingBySource", "IssueByID", "LinkByEndpoints", "LinkByID",
			"UpsertFederationBinding",
		},
		run: checkExternalImportEdgeCases,
	},
	{
		name:    "beads reimport",
		methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "CreateLink", "LinkByEndpoints", "DeleteLinkByID", "LinkByID", "ParentOf"},
		run:     checkBeadsReimport,
	},
	{name: "beads outdated child keeps its link", methods: []string{"ImportBatch"}, run: beadslinks.CheckOutdatedChild},
	{name: "beads relation listed twice", methods: []string{"ImportBatch"}, run: beadslinks.CheckRelationListedTwice},
	{name: "beads relation to a moved issue", methods: []string{"ImportBatch", "MoveIssueProject"}, run: beadslinks.CheckRelationToMovedIssue},
	{
		name: "external import parent cycle",
		methods: []string{
			"CreateLink", "CreateProject", "ImportBatch", "ImportMappingBySource",
			"IssueByID", "LinkByEndpoints", "LinkByID", "MaxEventID",
		},
		run: checkImportParentCycle,
	},
	{
		name: "external import parent swap",
		methods: []string{
			"CreateProject", "ImportBatch", "ImportMappingBySource", "LinkByEndpoints",
		},
		run: checkImportParentSwap,
	},
	{
		name: "external import comment timestamp precision",
		methods: []string{
			"CommentsByIssue", "CreateProject", "EventsAfter", "ImportBatch",
			"ImportMappingBySource",
		},
		run: checkImportCommentTimestampPrecision,
	},
	{
		name: "external import assignment expiry",
		methods: []string{
			"ClaimOwner", "CreateProject", "EventsAfter", "ExpireAssignments",
			"ImportBatch", "ImportMappingBySource", "IssueByID",
		},
		run: checkExternalImportAssignmentExpiry,
	},
	{
		name:    "github local activity",
		methods: []string{"CreateProject", "ImportBatch", "ImportMappingBySource", "IssueByID", "CreateComment", "AddLabel", "CommentsByIssue", "LabelsByIssue", "EventsAfter", "ClaimOwner", "CloseIssue", "ReopenIssue", "EditIssueAtomic"},
		run:     checkGitHubLocalActivity,
	},
	{
		name: "external import source owns owner",
		methods: []string{
			"ClaimOwner", "CreateComment", "CreateProject", "EventsAfter",
			"ImportBatch", "ImportMappingBySource", "IssueByID",
		},
		run: checkImportSourceOwnsOwner,
	},
	{
		name: "snapshot replay core",
		methods: []string{
			"AddLabel", "AttachAlias", "CommentsByIssue", "CreateAPIToken", "CreateComment",
			"CreateIssue", "CreateLink", "CreateProject", "EventsByUIDs", "ExportComments",
			"ExportEvents", "ExportFederationBindings", "ExportFederationEnrollments",
			"ExportFederationQuarantine", "ExportFederationSyncStatus", "ExportImportMappings",
			"ExportIssueClaims", "ExportIssueLabels", "ExportIssueSyncBindings", "ExportIssueSyncStatus",
			"ExportIssues", "ExportLinks", "ExportMeta", "ExportPendingClaimRequests",
			"ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects", "ExportPurgeLog",
			"ExportRecurrences", "ExportSequences", "ImportReplay", "IssueByUID", "LabelsByIssue",
			"LinkByEndpoints", "ListAPITokens", "ProjectAliases", "ProjectByUID", "ResolveAPIToken",
			"RevokeAPIToken", "SchemaVersion", "SystemProject", "UpsertImportMapping",
		},
		runWithBackend: checkSnapshotReplayCore,
	},
	{
		name: "snapshot replay extended state",
		methods: []string{
			"ActiveFederationQuarantine", "CommentsByIssue", "ExportExternalFieldMappings",
			"ExportExternalFieldStates", "ExportExternalRootBindings", "ExportImportMappings",
			"ExportProjectPurgeLog", "ExportPurgeLog", "ExportSequences", "FederationBindingByProject",
			"FederationSyncStatusByProject", "GetRecurrenceByUID", "ImportReplay", "IssueByUID",
			"LabelsByIssue",
			"ListFederationEnrollments", "ListPendingClaimRequests", "ProjectAliases", "ProjectByUID",
		},
		run: checkSnapshotReplayExtendedState,
	},
	{
		name:    "snapshot replay rejects malformed retained status scan",
		methods: []string{"ImportReplay", "CreateProject", "ProjectByUID"},
		run:     checkSnapshotReplayRejectsMalformedRetainedStatusScan,
	},
	{
		name:    "snapshot replay preserves published content revisions",
		methods: []string{"ImportReplay", "IssueByID", "IssueSyncBindingByID", "ImportMappingBySource"},
		run:     checkSnapshotReplayPreservesPublishedRevision,
	},
	{
		name:    "snapshot replay rejects invalid external root frontiers",
		methods: []string{"ImportReplay", "ProjectByUID"},
		run:     checkSnapshotReplayRejectsInvalidExternalRootFrontiers,
	},
	{
		name:    "snapshot replay rejects invalid binding mappings",
		methods: []string{"ImportReplay", "ProjectByUID"},
		run:     checkSnapshotReplayRejectsInvalidBindingMappings,
	},
	{
		name:    "snapshot replay rejects duplicate field mapping identities",
		methods: []string{"ImportReplay", "ProjectByUID"},
		run:     checkSnapshotReplayRejectsDuplicateFieldMappingIdentities,
	},
	{
		name: "snapshot replay preserves submicrosecond field mapping identities",
		methods: []string{
			"ExternalFieldStates", "ExternalRootBindingByIssue", "ImportReplay", "IssueByUID",
			"ListExternalFieldMappings",
		},
		run: checkSnapshotReplayPreservesSubmicrosecondFieldMappingIdentities,
	},
	{
		name: "snapshot replay compatibility options",
		methods: []string{
			"EventsByUIDs", "ImportReplay", "ListPendingClaimRequests", "ProjectByUID",
		},
		run: checkSnapshotReplayCompatibilityOptions,
	},
	{
		name:    "snapshot replay preserves historical project names",
		methods: []string{"EventsAfter", "ImportReplay", "ProjectByUID"},
		run:     checkSnapshotReplayHistoricalProjectName,
	},
	{
		name:    "snapshot replay rejects unsafe historical project names",
		methods: []string{"ImportReplay", "ListProjects"},
		run:     checkSnapshotReplayUnsafeHistoricalProjectName,
	},
	{
		name: "snapshot replay rejects malformed event entries",
		methods: []string{
			"EventsByUIDs", "ImportReplay", "ProjectByUID",
		},
		run: checkSnapshotReplayRejectsMalformedEventEntries,
	},
	{
		name: "snapshot replay atomic rejection",
		methods: []string{
			"CreateProject", "ImportReplay", "ListProjects", "ProjectByUID", "SystemProject",
		},
		run: checkSnapshotReplayAtomicRejection,
	},
	{
		name: "snapshot replay project envelopes",
		methods: []string{
			"CreateIssue", "CreateLink", "CreateProject", "ExportComments", "ExportEvents",
			"ExportFederationBindings", "ExportFederationEnrollments", "ExportFederationQuarantine",
			"ExportFederationSyncStatus", "ExportImportMappings", "ExportIssueClaims", "ExportIssueLabels",
			"ExportIssueSyncBindings", "ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta",
			"ExportPendingClaimRequests", "ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects",
			"ExportPurgeLog", "ExportRecurrences", "ExportSequences", "ImportMappingBySource",
			"ImportReplay", "LinkByEndpoints", "LinkByID", "UpsertImportMapping",
		},
		runWithBackend: checkSnapshotReplayProjectEnvelopes,
	},
	{
		name: "snapshot merge external roots",
		methods: []string{
			"CreateExternalRootBinding", "CreateIssue", "CreateProject", "ExportComments", "ExportEvents", "ExportExternalFieldMappings",
			"ExportExternalFieldStates", "ExportExternalRootBindings", "ExportFederationBindings",
			"ExportFederationEnrollments", "ExportFederationQuarantine", "ExportFederationSyncStatus",
			"ExportImportMappings", "ExportIssueClaims", "ExportIssueLabels", "ExportIssueSyncBindings",
			"ExportIssueSyncStatus", "ExportIssues", "ExportLinks", "ExportMeta", "ExportPendingClaimRequests",
			"ExportProjectAliases", "ExportProjectPurgeLog", "ExportProjects", "ExportPurgeLog",
			"ExportRecurrences", "ExportSequences", "ExternalFieldStates", "ExternalRootBindingByIssue",
			"ImportReplay", "IssueByUID", "ListExternalFieldMappings", "PauseExternalRootBinding", "ProjectByUID",
			"UpsertExternalFieldMapping", "UpsertImportMapping",
		},
		runWithBackend: checkSnapshotMergeExternalRoots,
	},
}

type issueFixture struct {
	Project db.Project
	Issue   db.Issue
}

// CoveredStorageMethods returns every Storage method exercised by shared
// scenarios expected to pass for the supplied backend. The list is checked
// against pgstore's mechanical implementation inventory so replacing a
// sentinel stub requires observable backend-neutral coverage in the same
// change.
func CoveredStorageMethods(expectedFailures map[string]error) map[string]struct{} {
	covered := map[string]struct{}{"Close": {}}
	for _, test := range storageScenarios {
		if _, expectedToFail := expectedFailures[test.name]; expectedToFail {
			continue
		}
		for _, method := range test.methods {
			covered[method] = struct{}{}
		}
	}
	return covered
}

// RunStorageConformance exercises the same observable behaviors against one
// backend. Known gaps remain visible as exact expected failures rather than
// being hidden behind interface satisfaction or schema-presence checks.
func RunStorageConformance(t *testing.T, backend Backend) {
	t.Helper()
	require.NotEmpty(t, backend.Name)
	require.NotNil(t, backend.Open)

	scenarioNames := make(map[string]struct{}, len(storageScenarios))
	for _, test := range storageScenarios {
		scenarioNames[test.name] = struct{}{}
	}
	for name, want := range backend.ExpectedFailures {
		_, ok := scenarioNames[name]
		assert.True(t, ok, "expected failure names unknown scenario %q", name)
		assert.Error(t, want, "expected failure %q must name an error", name)
	}

	var slots chan struct{}
	if backend.Parallel > 1 {
		slots = make(chan struct{}, backend.Parallel)
	}
	for _, test := range storageScenarios {
		t.Run(test.name, func(t *testing.T) {
			if slots != nil {
				t.Parallel()
				slots <- struct{}{}
				// Registered first, so it runs after the store's own cleanups.
				t.Cleanup(func() { <-slots })
			}
			store := backend.Open(t)
			require.NotNil(t, store)
			t.Cleanup(func() {
				require.NoError(t, store.Close())
			})

			var err error
			if test.runWithBackend != nil {
				err = test.runWithBackend(t, store, backend)
			} else {
				err = test.run(t, store)
			}
			want, expected := backend.ExpectedFailures[test.name]
			if expected {
				require.Error(t, err, "%s unexpectedly passed; remove its expected failure", test.name)
				assert.ErrorIs(t, err, want)
				return
			}
			require.NoError(t, err)
		})
	}
}
