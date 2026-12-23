package daemon_test

import "go.kenn.io/kata/internal/daemon/daemontest"

// These names keep the fixtures shared with storetest short in this package.
const (
	attachmentCloseTestMessage = daemontest.AttachmentCloseTestMessage
	closeAttachmentID          = daemontest.CloseAttachmentID
	federationTestSpokeUID     = daemontest.FederationTestSpokeUID
	linkVersion                = daemontest.LinkVersion
	mcpEventsSecret            = daemontest.MCPEventsSecret
	mcpEventsURL               = daemontest.MCPEventsURL
	replicaHubProjectUID       = daemontest.ReplicaHubProjectUID
	replicaLocalProjectUID     = daemontest.ReplicaLocalProjectUID
	requestProjectScopeHeader  = daemontest.RequestProjectScopeHeader
)

type (
	StorageWithTx            = daemontest.StorageWithTx
	beforeCronJobStore       = daemontest.BeforeCronJobStore
	claimResponseBody        = daemontest.ClaimResponseBody
	claimStatusBody          = daemontest.ClaimStatusBody
	commentProjectHostAccess = daemontest.CommentProjectHostAccess
	doctorSink               = daemontest.DoctorSink
	federationReadProbe      = daemontest.FederationReadProbe
	leaseRecoveryEmbedder    = daemontest.LeaseRecoveryEmbedder
	longPollResult           = daemontest.LongPollResult
	pollBodyForTest          = daemontest.PollBodyForTest
	pollWakeSecretBus        = daemontest.PollWakeSecretBus
	postRecorder             = daemontest.PostRecorder
	projectAccessFixture     = daemontest.ProjectAccessFixture
	publisherSink            = daemontest.PublisherSink
	recordedWakes            = daemontest.RecordedWakes
	relayLinkCheckStore      = daemontest.RelayLinkCheckStore
	replicaCredentialStore   = daemontest.ReplicaCredentialStore
	sseFrame                 = daemontest.SSEFrame
	sseFramer                = daemontest.SSEFramer
)

var (
	adoptionParams                    = daemontest.AdoptionParams
	adoptionRun                       = daemontest.AdoptionRun
	adoptionRunAs                     = daemontest.AdoptionRunAs
	assertAPIError                    = daemontest.AssertAPIError
	attachmentEnv                     = daemontest.AttachmentEnv
	attachmentUpload                  = daemontest.AttachmentUpload
	attachmentUploadWithQuery         = daemontest.AttachmentUploadWithQuery
	bearer                            = daemontest.Bearer
	bridgeErrorCode                   = daemontest.BridgeErrorCode
	closeAttachmentEntry              = daemontest.CloseAttachmentEntry
	createClaimEnrollment             = daemontest.CreateClaimEnrollment
	createClaimHubIssue               = daemontest.CreateClaimHubIssue
	createClaimHubIssueNamed          = daemontest.CreateClaimHubIssueNamed
	createFederatedHubProject         = daemontest.CreateFederatedHubProject
	createImportTestProject           = daemontest.CreateImportTestProject
	cronHTTPDefinition                = daemontest.CronHTTPDefinition
	cronHTTPUID                       = daemontest.CronHTTPUID
	doRawWithExplicitHeader           = daemontest.DoRawWithExplicitHeader
	envDoRaw                          = daemontest.EnvDoRaw
	federationRemoteIssueCreatedEvent = daemontest.FederationRemoteIssueCreatedEvent
	forwardingTestConfig              = daemontest.ForwardingTestConfig
	getBody                           = daemontest.GetBody
	importEndpointItem                = daemontest.ImportEndpointItem
	importEndpointPath                = daemontest.ImportEndpointPath
	issuePathRef                      = daemontest.IssuePathRef
	issueRoute                        = daemontest.IssueRoute
	issueURLRef                       = daemontest.IssueURLRef
	issuesURL                         = daemontest.IssuesURL
	mcpEventsWebhookRecording         = daemontest.MCPEventsWebhookRecording
	newFederationReadProbe            = daemontest.NewFederationReadProbe
	newFederationSearchHub            = daemontest.NewFederationSearchHub
	newProjectAccessFixture           = daemontest.NewProjectAccessFixture
	newReplicaCredentialStore         = daemontest.NewReplicaCredentialStore
	newSSEFramer                      = daemontest.NewSSEFramer
	notificationMetadataValue         = daemontest.NotificationMetadataValue
	openReplicaServiceStore           = daemontest.OpenReplicaServiceStore
	postJSON                          = daemontest.PostJSON
	projectPath                       = daemontest.ProjectPath
	readIssueRevision                 = daemontest.ReadIssueRevision
	readNotifySlot                    = daemontest.ReadNotifySlot
	rebindCredential                  = daemontest.RebindCredential
	receiveMsg                        = daemontest.ReceiveMsg
	rejoinParams                      = daemontest.RejoinParams
	relayReplicaParams                = daemontest.RelayReplicaParams
	replicaServiceParams              = daemontest.ReplicaServiceParams
	requestScopeValue                 = daemontest.RequestScopeValue
	revETag                           = daemontest.RevETag
	scopedProjectPath                 = daemontest.ScopedProjectPath
	seedProject                       = daemontest.SeedProject
	seedProjectAndIssue               = daemontest.SeedProjectAndIssue
	startTestServer                   = daemontest.StartTestServer
)
