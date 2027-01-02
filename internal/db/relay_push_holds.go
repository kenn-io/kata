package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
	"sync/atomic"
)

// DefaultRelayMaxAcceptEnvelopes is the protocol envelope cap accepted in one
// relay delivery batch.
const DefaultRelayMaxAcceptEnvelopes = 1024

var relayMaxAcceptEnvelopes atomic.Int64

func init() {
	relayMaxAcceptEnvelopes.Store(DefaultRelayMaxAcceptEnvelopes)
}

// RelayMaxAcceptEnvelopes returns the active maximum envelope count allowed in
// one relay accept batch.
func RelayMaxAcceptEnvelopes() int {
	return int(relayMaxAcceptEnvelopes.Load())
}

// SetRelayMaxAcceptEnvelopes overrides the active maximum relay accept batch
// size (clamped to [1, DefaultRelayMaxAcceptEnvelopes]) and returns the
// previous limit. Intended for tests exercising cross-page batch limits.
func SetRelayMaxAcceptEnvelopes(limit int) int {
	if limit <= 0 || limit > DefaultRelayMaxAcceptEnvelopes {
		limit = DefaultRelayMaxAcceptEnvelopes
	}
	return int(relayMaxAcceptEnvelopes.Swap(int64(limit)))
}

// Non-issue subjects used to group federated push events.
const (
	FederationCronSubject    = "cron"
	FederationProjectSubject = "project"
)

// FederationLinkListKeys are the issue lists that a links_changed event carries.
var FederationLinkListKeys = []string{
	"blocks_added_uids", "blocks_removed_uids",
	"blocked_by_added_uids", "blocked_by_removed_uids",
	"related_added_uids", "related_removed_uids",
}

// FederationPushSubjects names what an event is about, and the other subjects
// it joins to that one. Events that share a subject are sent, held, and
// released together because the hub can interpret one without the other as a
// different change (for example, a close without its reopen triggers the next
// occurrence of a repeating task).
//
// Links inside a creation, snapshot, or move do not join their peers because
// the hub accepts those while the peer is missing.
func FederationPushSubjects(ev Event) (subject string, joined []string) {
	if strings.HasPrefix(ev.Type, "cron.") {
		return FederationCronSubject, nil
	}
	payload := PayloadMap([]byte(ev.Payload))
	if ev.IssueUID == nil || *ev.IssueUID == "" {
		var diff map[string]jsontext.Value
		if json.Unmarshal(payload["diff"], &diff) == nil {
			for key := range diff {
				if CronControlKey(key) {
					return FederationCronSubject, nil
				}
			}
		}
		return FederationProjectSubject, nil
	}
	subject = *ev.IssueUID
	if recurring, err := PayloadHasNativeRecurringState(ev.Type, string(ev.Payload)); err == nil && recurring {
		joined = append(joined, FederationCronSubject)
	}
	switch ev.Type {
	case "issue.created", "issue.snapshot", "issue.moved":
		return subject, joined
	}
	if ev.RelatedIssueUID != nil && *ev.RelatedIssueUID != "" {
		joined = append(joined, *ev.RelatedIssueUID)
	}
	for _, key := range []string{"from_uid", "from_issue_uid", "to_uid", "to_issue_uid", "parent_set_uid", "parent_removed_uid"} {
		if uid, ok := StringValue(payload[key]); ok && uid != "" {
			joined = append(joined, uid)
		}
	}
	for _, key := range FederationLinkListKeys {
		var uids []string
		if json.Unmarshal(payload[key], &uids) == nil {
			joined = append(joined, uids...)
		}
	}
	return subject, joined
}

// RelayPushHoldMetadataPrefix stores per-task relay push holds in meta so
// healthy tasks continue syncing while a refused task group waits for retry.
const RelayPushHoldMetadataPrefix = "federation_relay_push_hold."

// RelayPushHoldPrefixForBinding returns the meta key prefix for one relay
// binding's active push holds.
func RelayPushHoldPrefixForBinding(bindingUID string) string {
	return RelayPushHoldMetadataPrefix + bindingUID + "."
}

// RelayPushHoldKey returns the meta key for one push hold backed by
// quarantineID on bindingUID.
func RelayPushHoldKey(bindingUID string, quarantineID int64) string {
	return RelayPushHoldPrefixForBinding(bindingUID) + strconv.FormatInt(quarantineID, 10)
}

// RelayPushHold records a quarantined relay push task group and its immutable
// outbox envelopes so healthy tasks can advance past it and operator retry can
// re-queue it even after acknowledged_through or reset_epoch advances.
type RelayPushHold struct {
	QuarantineID int64           `json:"quarantine_id"`
	BindingUID   string          `json:"binding_uid"`
	ProjectUID   string          `json:"project_uid"`
	ResetEpoch   int64           `json:"reset_epoch"`
	Subjects     []string        `json:"subjects"`
	Envelopes    []RelayEnvelope `json:"envelopes"`
}

// HoldRelayPushQuarantineParams describes one task group to hold aside on a
// relay binding after the hub refuses its event(s).
type HoldRelayPushQuarantineParams struct {
	ProjectID         int64
	BindingUID        string
	ResetEpoch        int64
	SeedSubjects      []string
	ExplicitSequences []int64
	Error             string
	Now               string
}

// RelayTrailingReopenSpan describes any unmatched issue.closed event whose
// matching issue.reopened sits after the current page endpoint.
type RelayTrailingReopenSpan struct {
	LastSequence  int64
	LastSourceUID string
	ExtraCount    int
	IssueUIDs     []string
}

type relaySkipActiveHoldsKey struct{}

// WithRelaySkipActiveHolds instructs PendingRelayDeliveries to skip event rows
// protected by an active RelayPushHold on the binding so healthy tasks can
// continue syncing while held task groups wait for operator retry.
func WithRelaySkipActiveHolds(ctx context.Context) context.Context {
	return context.WithValue(ctx, relaySkipActiveHoldsKey{}, true)
}

// RelaySkipActiveHolds reports whether PendingRelayDeliveries should skip rows
// protected by active push holds.
func RelaySkipActiveHolds(ctx context.Context) bool {
	skip, _ := ctx.Value(relaySkipActiveHoldsKey{}).(bool)
	return skip
}
