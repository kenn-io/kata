package feddb

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/kata/internal/db"
)

// commentReplyWireVersion is the first wire version whose hubs accept reply
// links on comments. Older hubs treat a reply's target issue as a hard
// reference and would quarantine the push instead of refusing it as skew.
const commentReplyWireVersion = 32

// FederationEventPayloadWireVersion is FederationEventWireVersion raised to
// commentReplyWireVersion when a comment or issue document carries a reply
// link, so hubs that predate replies refuse the push as schema skew. Workflow
// payloads may also require an additional feature without a wire version bump.
func FederationEventPayloadWireVersion(kind string, payload jsontext.Value) (int, string, error) {
	version, feature, err := db.FederationEventWireVersion(kind)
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

// CronDefinitionEventTypesSQL is the quoted SQL list of cron definition types.
func CronDefinitionEventTypesSQL() string {
	var names []string
	for _, declared := range db.FederationEventTypes {
		if db.IsCronDefinitionEvent(declared.Name) {
			names = append(names, declared.Name)
		}
	}
	return db.SQLStringList(names)
}

// FederationPushEventTypesSQL is the quoted SQL list of every event type a
// spoke pushes, for use inside IN (...).
func FederationPushEventTypesSQL() string {
	names := make([]string, 0, len(db.FederationEventTypes))
	for _, declared := range db.FederationEventTypes {
		names = append(names, declared.Name)
	}
	return db.SQLStringList(names)
}

// FederationSnapshotEventTypesSQL is the quoted SQL list of baseline snapshot
// event types, for use inside IN (...).
func FederationSnapshotEventTypesSQL() string {
	var names []string
	for _, declared := range db.FederationEventTypes {
		if declared.Snapshot {
			names = append(names, declared.Name)
		}
	}
	return db.SQLStringList(names)
}

// FederationLinkAffectingEventTypesSQL quotes the link event types for use inside IN (...).
func FederationLinkAffectingEventTypesSQL() string {
	return db.SQLStringList(FederationLinkAffectingEventTypes())
}
