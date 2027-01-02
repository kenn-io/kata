package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
)

// federationEventType declares one event type that federation transports:
// the wire version and feature that introduced it, and whether it is a
// baseline snapshot. Wire compatibility, push queries and snapshot checks all
// derive from FederationEventTypes, so a new type is declared once.
type federationEventType struct {
	Name     string
	version  int
	feature  string
	snapshot bool
}

// FederationEventTypes lists the events that federation carries, with the wire
// version or feature that a peer needs for each.
var FederationEventTypes = []federationEventType{
	{Name: "project.metadata_updated", version: 30},
	{Name: "issue.created", version: 30},
	{Name: "issue.moved", version: 30, feature: IssueMoveEventFeature},
	{Name: "issue.snapshot", version: 30, snapshot: true},
	{Name: "issue.updated", version: 30},
	{Name: RepeatedImportEventType, version: 30, feature: RepeatedAdoptionEventFeature},
	{Name: "issue.closed", version: 30},
	{Name: "issue.close_history", version: 30, snapshot: true, feature: AdoptionClosesEventFeature},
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
	{Name: "cron.job.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
	{Name: "cron.workflow.created", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.updated", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.deleted", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.restored", version: 31, feature: CronEventFeature},
	{Name: "cron.workflow.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
	{Name: "cron.run.observed", version: 31, feature: CronEventFeature},
	{Name: "cron.run.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
}

func lookupFederationEventType(kind string) (federationEventType, bool) {
	for _, declared := range FederationEventTypes {
		if declared.Name == kind {
			return declared, true
		}
	}
	return federationEventType{}, false
}

// FederationEventWireVersion is an explicit wire-content compatibility map,
// independent of later storage schema upgrades. New event types must declare
// their required wire version/feature before any client can publish them.
func FederationEventWireVersion(kind string) (int, string, error) {
	declared, ok := lookupFederationEventType(kind)
	if !ok {
		return 0, "", fmt.Errorf("%w: no wire compatibility declared for %s", ErrUnsupportedEventFeatures, kind)
	}
	return declared.version, declared.feature, nil
}

// commentReplyWireVersion is the first wire version whose hubs accept reply
// links on comments. Older hubs treat a reply's target issue as a hard
// reference and would quarantine the push instead of refusing it as skew.
const commentReplyWireVersion = 32

// FederationEventPayloadWireVersion is FederationEventWireVersion raised to
// commentReplyWireVersion when a comment or issue document carries a reply
// link, so hubs that predate replies refuse the push as schema skew. Workflow
// payloads may also require an additional feature without a wire version bump.
func FederationEventPayloadWireVersion(kind string, payload jsontext.Value) (int, string, error) {
	version, feature, err := FederationEventWireVersion(kind)
	if err != nil {
		return 0, "", err
	}
	// Reference formats can widen an existing event type without changing its
	// wire schema version. Senders must negotiate those payload features too.
	required, err := PayloadRequiredFeatures(kind, string(payload))
	if err != nil {
		return 0, "", err
	}
	feature = MergeEventFeatures(feature, required)
	if payloadCarriesCommentReply(kind, payload) {
		version = max(version, commentReplyWireVersion)
	}
	if zoned, err := payloadZonedDateFeature(kind, string(payload)); err != nil {
		return 0, "", err
	} else if zoned != "" {
		feature = MergeEventFeatures(feature, zoned)
	}
	return version, feature, nil
}

func payloadCarriesCommentReply(kind string, payload jsontext.Value) bool {
	var document struct {
		ReplyToUID string `json:"reply_to_uid"`
		Comments   []struct {
			ReplyToUID string `json:"reply_to_uid"`
		} `json:"comments"`
	}
	if json.Unmarshal(payload, &document) != nil {
		return false
	}
	switch kind {
	case "issue.commented":
		return document.ReplyToUID != ""
	case "issue.created", "issue.snapshot":
		for _, comment := range document.Comments {
			if comment.ReplyToUID != "" {
				return true
			}
		}
	}
	return false
}

// IsFederationSnapshotEvent identifies a baseline document, including dormant
// cron history. It does not grant snapshot-author preservation.
func IsFederationSnapshotEvent(kind string) bool {
	declared, ok := lookupFederationEventType(kind)
	return ok && declared.snapshot
}

// IsCronDefinitionEvent reports whether kind changes a job or a workflow.
func IsCronDefinitionEvent(kind string) bool {
	_, ok := lookupFederationEventType(kind)
	return ok && (strings.HasPrefix(kind, "cron.job.") || strings.HasPrefix(kind, "cron.workflow."))
}

// FederationPushEventTypesSQL is the quoted SQL list of every event type a
// spoke pushes, for use inside IN (...).
func FederationPushEventTypesSQL() string {
	names := make([]string, 0, len(FederationEventTypes))
	for _, declared := range FederationEventTypes {
		names = append(names, declared.Name)
	}
	return SQLStringList(names)
}

// FederationSnapshotEventTypesSQL is the quoted SQL list of baseline snapshot
// event types, for use inside IN (...).
func FederationSnapshotEventTypesSQL() string {
	var names []string
	for _, declared := range FederationEventTypes {
		if declared.snapshot {
			names = append(names, declared.Name)
		}
	}
	return SQLStringList(names)
}

func federationSnapshotEventTypesWithoutClosesSQL() string {
	var names []string
	for _, declared := range FederationEventTypes {
		if declared.snapshot && declared.Name != "issue.close_history" {
			names = append(names, declared.Name)
		}
	}
	return SQLStringList(names)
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
