// Package eventtest checks how a store keeps MCP event subscriptions and their
// deliveries, and the teammate that an event names. Its tests run the checks
// against SQLite and PostgreSQL.
package eventtest

import "go.kenn.io/kata/internal/db/dbtest"

// Scenarios are the checks that every backend must pass.
var Scenarios = []dbtest.Scenario{
	dbtest.CheckWithBackend("event teammate", checkEventTeammate),
	dbtest.Check("mcp events activate", checkMCPEventsActivate, "ActivateMCPEventSubscription", "GetMCPEventSubscription", "ListMCPEventSubscriptions", "ImportMCPEventSubscription"),
	dbtest.Check("mcp events consent", checkMCPEventsConsent, "ImportMCPEventSubscription", "MCPEventConsentExists", "CountActiveMCPEventSubscriptions"),
	dbtest.Check("mcp events nullable round trip", checkMCPEventsNullableRoundTrip, "ImportMCPEventSubscription", "GetMCPEventSubscription", "ListDueMCPEventSubscriptions"),
	dbtest.Check("mcp events import", checkMCPEventsImport, "ImportMCPEventSubscription", "GetMCPEventSubscription"),
	dbtest.Check("mcp events quota race", checkMCPEventsQuotaRace, "ActivateMCPEventSubscription", "ImportMCPEventSubscription", "EndMCPEventSubscription"),
	dbtest.Check("mcp events daemon quota", checkMCPEventsDaemonQuota, "ActivateMCPEventSubscription"),
	dbtest.Check("mcp events refresh", checkMCPEventsRefresh, "RefreshMCPEventSubscription", "ImportMCPEventSubscription"),
	dbtest.Check("mcp events refresh settle interleave", checkMCPEventsRefreshSettleInterleave, "RefreshMCPEventSubscription", "UpdateMCPEventDelivery", "GetMCPEventSubscription"),
	dbtest.Check("mcp events claims", checkMCPEventsClaims, "ClaimMCPEventSubscription", "RenewMCPEventClaim", "UpdateMCPEventDelivery"),
	dbtest.Check("mcp events incarnation", checkMCPEventsIncarnation, "EndMCPEventSubscription", "ClaimMCPEventSubscription", "RenewMCPEventClaim", "UpdateMCPEventDelivery", "RefreshMCPEventSubscription"),
	dbtest.Check("mcp events delivery transitions", checkMCPEventsDeliveryTransitions, "UpdateMCPEventDelivery", "ClaimMCPEventSubscription"),
	dbtest.Check("mcp events end", checkMCPEventsEnd, "EndMCPEventSubscription"),
	dbtest.Check("mcp events list due", checkMCPEventsListDue, "ListDueMCPEventSubscriptions"),
	dbtest.Check("mcp events expiry maintenance", checkMCPEventsExpiryMaintenance, "ExpireMCPEventSubscriptions"),
	dbtest.Check("mcp events prune age", checkMCPEventsPruneAge, "PruneEndedMCPEventSubscriptions"),
	dbtest.Check("mcp events prune caps", checkMCPEventsPruneCaps, "PruneEndedMCPEventSubscriptions"),
	dbtest.Check("mcp events activate fenced by end", checkMCPEventsActivateRaceWithEnd, "ActivateMCPEventSubscription", "EndMCPEventSubscription", "GetMCPEventSubscription"),
	dbtest.Check("mcp events refresh after expiry", checkMCPEventsRefreshAfterExpiry, "RefreshMCPEventSubscription"),
	dbtest.Check("mcp events mark dirty", checkMCPEventsMarkDirty, "MarkMCPEventSubscriptionsDirty", "ImportMCPEventSubscription"),
	dbtest.Check("mcp events access changes", checkMCPEventsAccessChanges, "MCPEventsAccessChangesAfter", "CreateTeam", "SetTeamMembership", "SetProjectAccessPolicy"),
	dbtest.Check("mcp events update catalogs", checkMCPEventsUpdateCatalogs, "UpdateMCPEventCatalogs", "ForgetMCPEventCatalogs", "ImportMCPEventSubscription"),
	dbtest.Check("mcp events rematch", checkMCPEventsRematch, "MCPEventsRematch", "AcknowledgeMCPEventsRematch", "InitializeMCPEventsScanPosition"),
	dbtest.Check("mcp events scan position", checkMCPEventsScanPosition, "MCPEventsScanPosition", "InitializeMCPEventsScanPosition", "AdvanceMCPEventsScanPosition"),
	dbtest.Check("mcp events list due fairness", checkMCPEventsListDueFairness, "ListDueMCPEventSubscriptions", "ClaimMCPEventSubscription"),
	dbtest.Check("mcp events end releases claim", checkMCPEventsEndReleasesClaim, "EndMCPEventSubscription", "RenewMCPEventClaim"),
	dbtest.Check("mcp events end survives generation bump", checkMCPEventsEndSurvivesGenerationBump, "EndMCPEventSubscription", "ImportMCPEventSubscription", "GetMCPEventSubscription", "ClaimMCPEventSubscription", "UpdateMCPEventDelivery"),
	dbtest.Check("mcp events export", checkMCPEventsExport, "ImportMCPEventSubscription", "ExportMCPEventSubscriptions"),
	dbtest.Check("mcp events key check", checkMCPEventsKeyCheck, "MCPEventsKeyCheck", "PutMCPEventsKeyCheckIfAbsent"),
}
