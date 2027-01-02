package httpd

func registerTaskOperationPolicies(policies map[string]HostOperationPolicy) {
	registerHostOperations(policies, HostOperationPolicy{Kind: hostOperationTaskRead, Capability: hostCapabilityRead}, "listCronRequests", "getCronCapabilities", "showCronRun", "listCronRuns", "listAllCronJobs", "listAllCronRuns", "getCronRunStats", "getCronRunUsage", "listCronRuntimes")
	registerHostOperations(policies, HostOperationPolicy{Kind: hostOperationTaskMutation, Capability: hostCapabilityWrite, Mutation: true}, "requestCronJobRun", "requestCronRunCancel", "observeCronRun", "reapCronRun", "pauseCronProject", "resumeCronProject", "beatCronRuntime")
	registerHostOperations(policies, HostOperationPolicy{Kind: hostOperationTaskRead, Capability: hostCapabilityRead}, "showCronJob", "explainCronJobDispatch", "getCronJobInputs", "listCronJobs", "showCronWorkflow", "listCronWorkflows", "listCronJobVersions", "listCronWorkflowVersions", "validateCronJob", "validateCronWorkflow")
	registerHostOperations(policies, HostOperationPolicy{Kind: hostOperationTaskMutation, Capability: hostCapabilityWrite, Mutation: true}, "createCronJob", "replaceCronJob", "archiveCronJob", "restoreCronJob", "pauseCronJob", "resumeCronJob", "createCronWorkflow", "replaceCronWorkflow", "archiveCronWorkflow", "restoreCronWorkflow")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTaskRead, Capability: hostCapabilityRead,
	}, "readFileEvidence", "attachmentContent", "listAllIssues", "searchAllIssues", "listIssues", "showIssue", "issuePlanningDates", "showIssueByUID", "getIssueMetadata", "reachableIssueGraph",
		"listLabels", "listRecurrences", "showRecurrence", "readyIssues", "readyIssuesGlobal",
		"searchIssues", "pollEvents", "pollProjectEvents", "auditCloses", "digestGlobal",
		"digestProject", "getIssueLeaseStatus", "readUISnapshot", "readUIReferences",
		"resolveUIIssueReference", "readUILaunchTarget")

	// MCP Events subscriptions are daemon-owned delivery state, not project
	// data. Delivery re-authorizes with the read policy of pollEvents.
	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTaskRead, Capability: hostCapabilityRead,
	}, "mcpEventsList", "mcpEventsSubscribe", "mcpEventsUnsubscribe", "mcpEventSubscriptions")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTaskRead, Capability: hostCapabilityRead, LongLived: true,
	}, "streamEvents")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTaskMutation, Capability: hostCapabilityWrite, Mutation: true,
	}, "notifyIssue", "createIssue", "editIssue", "createComment", "editComment", "addLabel", "removeLabel", "updateLabels",
		"createLink", "deleteLink", "assignIssue", "unassignIssue", "claimIssue", "claimNextReadyIssue",
		"setIssuePriority", "closeIssue", "reopenIssue", "deleteIssue", "restoreIssue",
		"createRecurrence", "patchRecurrence", "deleteRecurrence", "patchIssueMetadata", "addAttachment", "linkAttachment",
		"moveIssue", "importIssues", "acquireIssueLease", "renewIssueLease", "releaseIssueLease")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTaskAdministration, Capability: hostCapabilityManage, Mutation: true,
	}, "purgeIssue", "pruneCronRuns", "forceReleaseIssueLease", "rewriteAuthorIdentity")
}
