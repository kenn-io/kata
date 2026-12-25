package tui

import (
	"context"
	"encoding/json/jsontext"
	"time"

	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

// KataAPI is the daemon surface the TUI consumes. It is owned by this
// package (the consumer) and covers exactly the methods the TUI calls
// today — no speculative future-proofing for a remote engine. When that
// engine lands it will satisfy this interface structurally and the
// surface can grow alongside concrete need.
//
// The narrower listAPI / detailAPI / labelLister interfaces continue to
// type the call sites that only need a slice of the surface. KataAPI is
// the union held by Model.api so a single value can be passed to those
// narrower seams.
type KataAPI interface {
	cronAPI
	listAPI
	detailAPI
	federationSpokeAPI
	federationHubSpokesAPI
	readIssue(ctx context.Context, projectID int64, ref string) (*IssueDetail, error)

	Reopen(ctx context.Context, projectID int64, ref, actor string) (*MutationResp, error)
	ListProjectsWithStats(ctx context.Context) ([]ProjectSummaryWithStats, error)
	ListLabels(ctx context.Context, projectID int64) ([]LabelCount, error)
	ResolveProject(ctx context.Context, startPath string) (*ResolveResp, error)
}

type federationHubSpokesAPI interface {
	ListFederationEnrollments(ctx context.Context) ([]FederationEnrollment, error)
	NameFederationSpoke(ctx context.Context, instanceUID, name string) (string, error)
}

type federationSpokeAPI interface {
	GetInstance(ctx context.Context) (InstanceInfo, error)
	ListProjects(ctx context.Context) ([]ProjectSummary, error)
	FederationStatus(ctx context.Context) (FederationStatusBody, error)
	CreateFederationReplica(ctx context.Context, body CreateFederationReplicaInput) (FederationReplicaResult, error)
	LeaveFederationReplica(ctx context.Context, projectID int64, body LeaveFederationReplicaInput) (LeaveFederationReplicaResult, error)
}

type federationHubAdminAPI interface {
	GetInstance(ctx context.Context) (InstanceInfo, error)
	ListProjects(ctx context.Context) ([]ProjectSummary, error)
	EnsureProject(ctx context.Context, name, actor string) (ProjectSummary, error)
	EnableFederation(ctx context.Context, projectID int64, actor string) (ProjectFederationMetadata, error)
	CreateFederationEnrollment(ctx context.Context, body CreateFederationEnrollmentInput) (FederationEnrollment, error)
	ListFederationEnrollments(ctx context.Context) ([]FederationEnrollment, error)
	RevokeFederationEnrollment(ctx context.Context, enrollmentID int64) error
}

type federationEnrollmentAPI interface {
	ProjectFederation(ctx context.Context, hubProjectID int64) (ProjectFederationMetadata, error)
}

type credentialAuditAPI interface {
	ListTokens(ctx context.Context) ([]TokenInfo, time.Time, error)
}

// appOpenedAPI reports that the TUI opened. It is optional so test doubles
// that do not implement it simply send nothing.
type appOpenedAPI interface {
	ReportAppOpened(ctx context.Context) error
}

// screenViewedAPI is optional for clients without telemetry support.
type screenViewedAPI interface {
	ReportScreenViewed(ctx context.Context, screen string) error
}

// outcomeAPI reports search and action outcomes without user content.
type outcomeAPI interface {
	ReportOutcome(context.Context, string, string) error
}

// attachmentAPI is the optional client surface behind the Attachments section.
// Paths are local filesystem paths: the transfer streams between the file and
// the daemon without holding the content in memory.
type attachmentAPI interface {
	// UploadAttachment sends the file at path as an attachment named after its
	// base name.
	UploadAttachment(ctx context.Context, projectID int64, ref, actor, path string) (*MutationResp, error)
	// SaveAttachment writes the attachment's content to dest, which must not
	// exist. size is the byte count the issue's reference records.
	SaveAttachment(ctx context.Context, projectID int64, ref, attachmentID string, size int64, dest string) error
	// UnlinkAttachment clears the issue's reference to the attachment, guarded
	// by If-Match on the revision the caller read.
	UnlinkAttachment(ctx context.Context, projectID int64, ref, attachmentID, actor string, ifMatchRevision int64) (*MutationResp, error)
}

type attentionAPI interface {
	ListAttentionRequests(context.Context, *int64, string) ([]attentionRequest, int, error)
	ClearAttentionRequest(context.Context, int64, string, string, jsontext.Value, string) error
}

type cronAPI interface {
	ListCronJobs(ctx context.Context, projectID int64, includeDeleted bool) (CronJobsRead, error)
	ShowCronJob(ctx context.Context, projectID int64, uid string) (CronJobRead, error)
	PutCronJob(ctx context.Context, projectID int64, uid string, write kataapi.PutCronJobBody) error
	CronJobEnabled(ctx context.Context, projectID int64, uid, expected, actor string, enabled, discard bool) (db.CronJob, error)
	ListCronWorkflows(ctx context.Context, projectID int64, includeDeleted bool) ([]generated.CronWorkflow, error)
	ArchiveCronDefinition(ctx context.Context, projectID int64, change CronArchiveChange) error
	ShowCronWorkflow(ctx context.Context, projectID int64, uid string) (db.CronWorkflow, error)
	PutCronWorkflow(ctx context.Context, projectID int64, uid string, write kataapi.PutCronWorkflowBody) error
	ListCronRuns(context.Context, int64) (CronRunPage, error)
	ListCronJobRuns(ctx context.Context, projectID int64, jobUID, beforeUID string, limit int64) ([]generated.CronRun, string, error)
	CronRunStats(ctx context.Context, projectID int64, jobUID string) (*generated.CronRunStatsResponseBody, error)
	ShowCronRun(context.Context, int64, string) (db.CronRunView, error)
	ListCronRequests(context.Context, int64) ([]db.CronRequest, error)
	RequestCron(ctx context.Context, projectID int64, uid, kind, target, actor string) error
	readCronProjectState(context.Context, int64) (cronProjectState, error)
	readCronParent(ctx context.Context, projectID int64, parentUID string) (cronParent, error)
}

type cronRuntimeAPI interface {
	ListCronRuntimes(context.Context, int64) (*generated.RuntimeInventory, error)
}

// cronTranscriptAPI reads the transcript link recorded when an issue closed.
type cronTranscriptAPI interface {
	CronIssueTranscript(ctx context.Context, projectID int64, issueUID string) (string, error)
}

type recurrenceAPI interface {
	SaveRecurrence(ctx context.Context, projectID int64, ref string, in RecurrenceInput) (*MutationResp, error)
}

// reopenBacklogAPI reports how many recurring children reopening an issue
// would deliver. Clients that cannot answer simply reopen without a prompt.
type reopenBacklogAPI interface {
	ReopenBacklog(ctx context.Context, projectID int64, ref string) (int, error)
}

var _ cronRuntimeAPI = (*Client)(nil)

var _ cronRuntimeAPI = (*undoClient)(nil)

var _ cronTranscriptAPI = (*Client)(nil)

// deleteAPI soft-deletes and restores issues through the
// same daemon calls as `kata delete` and `kata restore`.
type deleteAPI interface {
	DeleteIssue(ctx context.Context, projectID int64, ref, qualifiedID, actor string) (*MutationResp, error)
	RestoreIssue(ctx context.Context, projectID int64, ref, actor string) (*MutationResp, error)
}
