package db

import (
	"fmt"
	"strings"
)

// FederationEventType declares one event type that federation transports:
// the wire version and feature that introduced it, and whether it is a
// baseline snapshot. Wire compatibility, push queries and snapshot checks all
// derive from FederationEventTypes, so a new type is declared once.
type FederationEventType struct {
	Name     string
	version  int
	feature  string
	Snapshot bool
}

// FederationEventTypes lists the events that federation carries, with the wire
// version or feature that a peer needs for each.
var FederationEventTypes = []FederationEventType{
	{Name: "project.metadata_updated", version: 30},
	{Name: "issue.created", version: 30},
	{Name: "issue.moved", version: 30, feature: IssueMoveEventFeature},
	{Name: "issue.snapshot", version: 30, Snapshot: true},
	{Name: "issue.updated", version: 30},
	{Name: RepeatedImportEventType, version: 30, feature: RepeatedAdoptionEventFeature},
	{Name: "issue.closed", version: 30},
	{Name: "issue.close_history", version: 30, Snapshot: true, feature: AdoptionClosesEventFeature},
	{Name: "issue.reopened", version: 30},
	{Name: "issue.soft_deleted", version: 30},
	{Name: "issue.restored", version: 30},
	{Name: "issue.commented", version: 30},
	{Name: "issue.comment_edited", version: 30},
	{Name: "issue.assigned", version: 30},
	{Name: "issue.unassigned", version: 30},
	{Name: "issue.assignment_renewed", version: 30},
	{Name: "issue.assignment_expired", version: 30},
	{Name: "issue.priority_set", version: 30},
	{Name: "issue.priority_cleared", version: 30},
	{Name: "issue.labeled", version: 30},
	{Name: "issue.unlabeled", version: 30},
	{Name: "issue.linked", version: 30},
	{Name: "issue.unlinked", version: 30},
	{Name: "issue.links_changed", version: 30},
	{Name: "issue.metadata_updated", version: 30},
	{Name: "issue.external_root_bound", version: 30},
	{Name: "issue.external_root_paused", version: 30},
	{Name: "issue.external_root_resumed", version: 30},
	{Name: "issue.external_root_unbound", version: 30},
	{Name: "issue.external_comment_resolved", version: 30},
	{Name: "issue.external_field_conflicted", version: 30},
	{Name: "issue.external_field_resolved", version: 30},
	{Name: "cron.job.created", version: 31, feature: CronEventFeature},
	{Name: "cron.job.updated", version: 31, feature: CronEventFeature},
	{Name: "cron.job.deleted", version: 31, feature: CronEventFeature},
	{Name: "cron.job.restored", version: 31, feature: CronEventFeature},
	{Name: "cron.job.snapshot", version: 31, feature: CronEventFeature, Snapshot: true},
	{Name: "cron.workflow.created", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.updated", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.deleted", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.restored", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.snapshot", version: 31, feature: CronEventFeature, Snapshot: true},
	{Name: "cron.run.observed", version: 31, feature: CronEventFeature},
	{Name: "cron.run.snapshot", version: 31, feature: CronEventFeature, Snapshot: true},
}

// LookupFederationEventType returns the declared event of this kind, if any.
func LookupFederationEventType(kind string) (FederationEventType, bool) {
	for _, declared := range FederationEventTypes {
		if declared.Name == kind {
			return declared, true
		}
	}
	return FederationEventType{}, false
}

// FederationEventWireVersion is an explicit wire-content compatibility map,
// independent of later storage schema upgrades. New event types must declare
// their required wire version/feature before any client can publish them.
func FederationEventWireVersion(kind string) (int, string, error) {
	declared, ok := LookupFederationEventType(kind)
	if !ok {
		return 0, "", fmt.Errorf("%w: no wire compatibility declared for %s", ErrUnsupportedEventFeatures, kind)
	}
	return declared.version, declared.feature, nil
}

// IsFederationSnapshotEvent identifies a baseline document, including dormant
// cron history. It does not grant snapshot-author preservation.
func IsFederationSnapshotEvent(kind string) bool {
	declared, ok := LookupFederationEventType(kind)
	return ok && declared.Snapshot
}

// IsCronDefinitionEvent reports whether kind changes a job or a workflow.
func IsCronDefinitionEvent(kind string) bool {
	_, ok := LookupFederationEventType(kind)
	return ok && (strings.HasPrefix(kind, "cron.job.") || strings.HasPrefix(kind, "cron.workflow."))
}

// SQLStringList quotes fixed identifiers declared in this package. It is not
// for caller input.
func SQLStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = "'" + value + "'"
	}
	return strings.Join(quoted, ",")
}
