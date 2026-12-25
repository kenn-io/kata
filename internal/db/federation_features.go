package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
)

// CronEventFeature identifies support for all cron definitions, runs and native delivery state.
const CronEventFeature = "cron_v1"

// IssueMoveEventFeature identifies support for moving issues between projects.
const IssueMoveEventFeature = "issue_move_v1"

// RepeatedAdoptionEventFeature identifies a peer that understands a repeated
// adoption. A spoke with it deletes its own adoption snapshot when the hub
// already held the issue, and a hub accepts a repeated adoption snapshot only
// from such a spoke. A reader with it replays the RepeatedImportEventType
// event a hub writes for a winning copy.
const RepeatedAdoptionEventFeature = "repeated_adoption_v1"

// AdoptionClosesEventFeature identifies hubs that restore historical closes during adoption.
const AdoptionClosesEventFeature = "adoption_closes_v1"

// PayloadHasNativeRecurringState identifies hub-owned state independently of
// the wire capability shared with portable cron.
func PayloadHasNativeRecurringState(kind, payload string) (bool, error) {
	issueState := kind == "projection.issue" || strings.HasPrefix(kind, "issue.")
	jobDefinition := kind == "projection.job" || strings.HasPrefix(kind, "cron.job.")
	// Delivery state lives only in issue metadata and native job definitions;
	// other payloads, such as project metadata, may reuse those key names freely.
	if !issueState && !jobDefinition {
		return false, nil
	}
	if payload == "" {
		payload = "{}"
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal([]byte(payload), &body); err != nil {
		return false, err
	}
	var native bool
	var err error
	if issueState {
		native, err = nativeIssueMetadata(body)
	} else {
		native, err = nativeJobDefinition(body["definition"])
	}
	return native, err
}

func nativeIssueMetadata(body map[string]jsontext.Value) (bool, error) {
	for _, field := range []string{"metadata", "diff"} {
		var keys map[string]jsontext.Value
		if raw := body[field]; len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &keys); err != nil {
				return false, err
			}
			for key := range keys {
				if RecurringMetadataKey(key) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func nativeJobDefinition(raw jsontext.Value) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var definition struct {
		Action struct {
			Kind string `json:"kind"`
		} `json:"action"`
		Issue *struct {
			Kind string `json:"kind"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(raw, &definition); err != nil {
		return false, err
	}
	return definition.Action.Kind == "notify" && definition.Issue != nil && definition.Issue.Kind == "per-run", nil
}

// ErrUnsupportedEventFeatures prevents peers from consuming unknown event formats.
var ErrUnsupportedEventFeatures = errors.New("unsupported event features; upgrade the federation peer")

// FederationReadParams captures metadata, required features, purge boundary and event
// page in one backend transaction. Metadata may refresh a purged baseline;
// unsupported readers fail and roll back that write before returning any reset/cursor.
// Features is protocol support, independent of enrollment permissions.
type FederationReadParams struct {
	ProjectID int64
	Features  string
	Metadata  bool
	AfterID   int64
	IssueUID  string
	Limit     int
}

// FederationReadResult captures one consistent metadata or event-page transaction.
type FederationReadResult struct {
	Project                Project
	Binding                FederationBinding
	RequiredFeatures       string
	BaselineThroughEventID int64
	Events                 []Event
	NextAfterID            int64
	ResetAfterID           int64
}
