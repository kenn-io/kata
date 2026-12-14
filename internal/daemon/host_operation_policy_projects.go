package daemon

func registerProjectOperationPolicies(policies map[string]HostOperationPolicy) {
	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationProjectRead, Capability: hostCapabilityRead,
	}, "listProjects", "showProject", "readProjectByName", "getProjectNotificationActor")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationProjectAdministration, Capability: hostCapabilityManage,
		Mutation: true, restricted: true,
	}, "resolveProject", "initProject", "mergeProject", "removeProject", "purgeProject",
		"restoreProject", "detachProjectAlias", "renameProject", "patchProjectMetadata")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTokenAdministration, Capability: hostCapabilityManage,
		restricted: true,
	}, "listTokens", "listTeams", "showTeam", "getProjectAccess", "getCronAccess")
	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationTokenAdministration, Capability: hostCapabilityManage,
		Mutation: true, restricted: true,
	}, "createToken", "revokeToken", "createTeam", "deleteTeam", "addTeamMember", "removeTeamMember", "setProjectAccess", "setCronAccess")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationIntegrationAdministration, Capability: hostCapabilityManage,
		restricted: true,
	}, "getIssueSyncStatus", "doctor")
	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationIntegrationAdministration, Capability: hostCapabilityManage,
		Mutation: true, restricted: true,
	}, "enableIssueSync", "disableIssueSync", "runIssueSyncOnce", "importGitHubProject", "publishIssue", "linkIssueStatus", "unlinkIssueStatus")

	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationIntegrationAdministration, Capability: hostCapabilityManage,
		restricted: true,
	}, "listConnectors", "getConnectorStatus", "listConnectorFields", "getExternalRootBridge")
	registerHostOperations(policies, HostOperationPolicy{
		Kind: hostOperationIntegrationAdministration, Capability: hostCapabilityManage,
		Mutation: true, restricted: true,
	}, "mapConnectorField", "unmapConnectorField", "bindExternalRoot", "reconcileExternalRootBridge",
		"reconcileExternalRootByKey", "pauseExternalRootBridge", "resumeExternalRootBridge",
		"resolveExternalField", "resolveExternalComment", "unbindExternalRoot")
}
