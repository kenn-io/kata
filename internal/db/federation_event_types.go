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
// derive from federationEventTypes, so a new type is declared once.
type federationEventType struct {
	name     string
	version  int
	feature  string
	snapshot bool
}

var federationEventTypes = []federationEventType{
	{name: "project.metadata_updated", version: 30},
	{name: "issue.created", version: 30},
	{name: "issue.moved", version: 30, feature: IssueMoveEventFeature},
	{name: "issue.snapshot", version: 30, snapshot: true},
	{name: "issue.updated", version: 30},
	{name: RepeatedImportEventType, version: 30, feature: RepeatedAdoptionEventFeature},
	{name: "issue.closed", version: 30},
	{name: "issue.close_history", version: 30, snapshot: true, feature: AdoptionClosesEventFeature},
	{name: "issue.reopened", version: 30},
	{name: "issue.soft_deleted", version: 30},
	{name: "issue.restored", version: 30},
	{name: "issue.commented", version: 30},
	{name: "issue.comment_edited", version: 30},
	{name: "issue.assigned", version: 30},
	{name: "issue.unassigned", version: 30},
	{name: "issue.assignment_renewed", version: 30},
	{name: "issue.assignment_expired", version: 30},
	{name: "issue.priority_set", version: 30},
	{name: "issue.priority_cleared", version: 30},
	{name: "issue.labeled", version: 30},
	{name: "issue.unlabeled", version: 30},
	{name: "issue.linked", version: 30},
	{name: "issue.unlinked", version: 30},
	{name: "issue.links_changed", version: 30},
	{name: "issue.metadata_updated", version: 30},
	{name: "issue.external_root_bound", version: 30},
	{name: "issue.external_root_paused", version: 30},
	{name: "issue.external_root_resumed", version: 30},
	{name: "issue.external_root_unbound", version: 30},
	{name: "issue.external_comment_resolved", version: 30},
	{name: "issue.external_field_conflicted", version: 30},
	{name: "issue.external_field_resolved", version: 30},
	{name: "cron.job.created", version: 31, feature: CronEventFeature},
	{name: "cron.job.updated", version: 31, feature: CronEventFeature},
	{name: "cron.job.deleted", version: 31, feature: CronEventFeature},
	{name: "cron.job.restored", version: 31, feature: CronEventFeature},
	{name: "cron.job.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
	{name: "cron.workflow.created", version: 31, feature: CronEventFeature},
	{name: "cron.workflow.updated", version: 31, feature: CronEventFeature},
	{name: "cron.workflow.deleted", version: 31, feature: CronEventFeature},
	{name: "cron.workflow.restored", version: 31, feature: CronEventFeature},
	{name: "cron.workflow.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
	{name: "cron.run.observed", version: 31, feature: CronEventFeature},
	{name: "cron.run.snapshot", version: 31, feature: CronEventFeature, snapshot: true},
}

func lookupFederationEventType(kind string) (federationEventType, bool) {
	for _, declared := range federationEventTypes {
		if declared.name == kind {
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

func isCronDefinitionEvent(kind string) bool {
	_, ok := lookupFederationEventType(kind)
	return ok && (strings.HasPrefix(kind, "cron.job.") || strings.HasPrefix(kind, "cron.workflow."))
}

// CronDefinitionEventTypesSQL is the quoted SQL list of cron definition types.
func CronDefinitionEventTypesSQL() string {
	var names []string
	for _, declared := range federationEventTypes {
		if isCronDefinitionEvent(declared.name) {
			names = append(names, declared.name)
		}
	}
	return sqlStringList(names)
}

// FederationPushEventTypesSQL is the quoted SQL list of every event type a
// spoke pushes, for use inside IN (...).
func FederationPushEventTypesSQL() string {
	names := make([]string, 0, len(federationEventTypes))
	for _, declared := range federationEventTypes {
		names = append(names, declared.name)
	}
	return sqlStringList(names)
}

// FederationSnapshotEventTypesSQL is the quoted SQL list of baseline snapshot
// event types, for use inside IN (...).
func FederationSnapshotEventTypesSQL() string {
	var names []string
	for _, declared := range federationEventTypes {
		if declared.snapshot {
			names = append(names, declared.name)
		}
	}
	return sqlStringList(names)
}

// FederationLinkAffectingEventTypesSQL quotes the link event types for use inside IN (...).
func FederationLinkAffectingEventTypesSQL() string {
	return sqlStringList(FederationLinkAffectingEventTypes())
}

// sqlStringList quotes fixed identifiers declared in this package. It is not
// for caller input.
func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = "'" + value + "'"
	}
	return strings.Join(quoted, ",")
}
