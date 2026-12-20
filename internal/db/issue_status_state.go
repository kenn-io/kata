package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/uid"
)

// IssueStatusProviderPredicate selects providers that support status sync.
// Queries using it must alias issue_sync_bindings as b.
const IssueStatusProviderPredicate = "b.provider IN ('notion','github','plane','linear','twenty','todoist','ticktick','gitlab')"

// IssueStatusState is private to an import identity. Desired status and order
// are obtained from the referenced event, never copied into this checkpoint.
type IssueStatusState struct {
	Observed *IssueStatusObservation
	// ObservedEffectiveStatus is the last accepted source classification; an
	// empty value means that the source has not established a baseline.
	ObservedEffectiveStatus string
	PendingEventUID         string
	RemoteLocator           string
}

// IssueStatusObservation distinguishes no observation from an observed null
// Notion status. Version is the provider's timestamp, independent of content.
type IssueStatusObservation struct {
	Raw     *string   `json:"raw"`
	Version time.Time `json:"version"`
}

func invalidIssueStatusState() error {
	return fmt.Errorf("%w: invalid private issue status checkpoint", ErrImportValidation)
}

// DecodeIssueStatusColumns validates nullable persisted values. An observation
// exists only when its provider timestamp is present, including a null raw status.
func DecodeIssueStatusColumns(raw, observedAt, pending, locator, effective *string) (IssueStatusState, error) {
	var state IssueStatusState
	if effective != nil {
		if *effective != "open" && *effective != "closed" {
			return state, invalidIssueStatusState()
		}
		state.ObservedEffectiveStatus = *effective
	}
	if observedAt == nil {
		if raw != nil {
			return state, invalidIssueStatusState()
		}
	} else {
		version, err := time.Parse(time.RFC3339Nano, *observedAt)
		if err != nil || version.IsZero() {
			return state, invalidIssueStatusState()
		}
		state.Observed = &IssueStatusObservation{Raw: raw, Version: version.UTC()}
	}
	if pending != nil {
		if !uid.Valid(*pending) {
			return IssueStatusState{}, invalidIssueStatusState()
		}
		state.PendingEventUID = *pending
	}
	if locator != nil {
		if *locator == "" {
			return IssueStatusState{}, invalidIssueStatusState()
		}
		state.RemoteLocator = *locator
	}
	return state, nil
}

// NormalizeIssueStatusExport validates the nullable status columns and
// canonicalizes the observation timestamp to UTC.
func NormalizeIssueStatusExport(record ImportMappingExport) (ImportMappingExport, error) {
	state, err := DecodeIssueStatusColumns(record.ObservedStatus, record.ObservedStatusAt, record.PendingEventUID, record.RemoteLocator, record.ObservedEffectiveStatus)
	if err != nil {
		return record, err
	}
	if state.Observed != nil {
		stamp := state.Observed.Version.Format(time.RFC3339Nano)
		record.ObservedStatusAt = &stamp
	}
	return record, nil
}

// IssueStatusMapping joins an existing identity to private delivery authority.
// It is an internal worker value, not a public import response.
type IssueStatusMapping struct {
	Mapping      ImportMapping
	State        IssueStatusState
	PendingEvent *Event
	// LoadError reports invalid private state for this mapping only. Page
	// reads return it in place so a scan can record it and move on.
	LoadError error
}

// IssueStatusQuery bounds one scan lap independently of the content cursor.
type IssueStatusQuery struct {
	Guard       IssueSyncImportGuard
	AfterID     int64
	ThroughID   int64
	Limit       int
	PendingOnly bool
}

// IssueStatusPage contains one bounded mapping page and its lap high-watermark.
type IssueStatusPage struct {
	Mappings    []IssueStatusMapping
	HighWaterID int64
}

// IssueStatusReader uses the existing binding claim for consistent private reads.
type IssueStatusReader interface {
	IssueStatusMappingByID(context.Context, IssueSyncImportGuard, int64) (IssueStatusMapping, error)
	ListIssueStatusMappings(context.Context, IssueStatusQuery) (IssueStatusPage, error)
}

// IssueStatusObservationParams carries a verified status-only read and, for
// delivery, the exact event serviced. Identity is rechecked in the transaction.
type IssueStatusObservationParams struct {
	Guard            IssueSyncImportGuard
	MappingID        int64
	ExternalID       string
	IssueUID         string
	Observation      IssueStatusObservation
	Status           string
	ClosedReason     string
	ClosedAt         *time.Time
	RemoteLocator    *string
	ServicedEventUID string
}

// IssueStatusWriter atomically records a provider observation and its exact
// pending-event acknowledgement.
type IssueStatusWriter interface {
	ObserveIssueStatus(context.Context, IssueStatusObservationParams) (bool, []Event, error)
}

// MarkInboundIssueStatus adds the versioned delivery instruction to an issue update.
// The payload must already identify the source for event folding and delivery.
func MarkInboundIssueStatus(payload map[string]any, status string) {
	payload["status_sync_version"] = 1
	payload["status"] = status
}

// IssueStatusEventDesired returns the provider status a pending status event
// asks for. A local close or reopen asks for its own state. An issue.updated
// event asks for one when its payload names the source the change arrived from
// and the open or closed status it set there, which is how a status change from
// one binding reaches the issue's other bindings.
func IssueStatusEventDesired(eventType string, payload []byte) (string, bool) {
	return IssueStatusEventDesiredForSource(eventType, payload, "")
}

// IssueStatusEventDesiredForSource also rejects an inbound event at its origin.
func IssueStatusEventDesiredForSource(eventType string, payload []byte, source string) (string, bool) {
	switch eventType {
	case "issue.closed":
		return "closed", true
	case "issue.reopened":
		return "open", true
	case "issue.updated":
		var change struct {
			Version int            `json:"status_sync_version"`
			Source  string         `json:"source"`
			Status  jsontext.Value `json:"status"`
			Target  jsontext.Value `json:"status_sync_target"`
		}
		if json.Unmarshal(payload, &change) != nil || change.Version != 1 || change.Source == "" || change.Source == source {
			return "", false
		}
		hasStatus, hasTarget := len(change.Status) != 0, len(change.Target) != 0
		if hasStatus == hasTarget {
			return "", false
		}
		value := change.Status
		if hasTarget {
			value = change.Target
		}
		var desired string
		if json.Unmarshal(value, &desired) != nil {
			return "", false
		}
		if desired != "open" && desired != "closed" {
			return "", false
		}
		return desired, true
	}
	return "", false
}

// PlanIssueStatusObservation separates provider timestamp authority from local
// content clocks. Only an exact pending event can be acknowledged; older
// acknowledgements never become inward status writes after cancellation.
func PlanIssueStatusObservation(current IssueStatusMapping, p IssueStatusObservationParams, localStatus string) (accept, apply, deliver bool, err error) {
	if (p.ClosedReason != "" && p.ClosedReason != "done" && p.ClosedReason != "wontfix") || p.MappingID <= 0 || p.ExternalID == "" || !uid.Valid(p.IssueUID) || p.Observation.Version.IsZero() || (p.Status != "open" && p.Status != "closed") || (p.ServicedEventUID != "" && !uid.Valid(p.ServicedEventUID)) || (p.RemoteLocator != nil && *p.RemoteLocator == "") {
		return false, false, false, invalidIssueStatusState()
	}
	if prior := current.State.Observed; prior != nil && p.Observation.Version.Before(prior.Version) {
		return false, false, false, nil
	}
	if current.State.PendingEventUID != "" && p.ServicedEventUID == "" || p.ServicedEventUID != "" && p.ServicedEventUID != current.State.PendingEventUID {
		return false, false, false, nil
	}
	if p.ServicedEventUID != "" && p.ServicedEventUID == current.State.PendingEventUID {
		if current.PendingEvent == nil {
			return false, false, false, invalidIssueStatusState()
		}
		if desired, ok := IssueStatusEventDesiredForSource(current.PendingEvent.Type, []byte(current.PendingEvent.Payload), current.Mapping.Source); !ok || desired != p.Status {
			return false, false, false, invalidIssueStatusState()
		}
		return true, false, false, nil
	}
	previous := current.State.ObservedEffectiveStatus
	apply = localStatus != p.Status && (previous == "" || previous != p.Status)
	deliver = previous != "" && previous != p.Status || previous == "" && apply
	return true, apply, deliver, nil
}

// IssueStatusSummaryReader exposes only a count to operator status output.
// The private observation and event authority remain internal to the worker.
type IssueStatusSummaryReader interface {
	CountPendingIssueStatuses(context.Context, int64) (int, error)
}

// IssueStatusLocator comes only from a verified API identity row. Aliases allow
// existing mappings to adopt the canonical foreign identity without duplicates.
type IssueStatusLocator struct {
	ExternalID        string
	LegacyExternalIDs []string
	Locator           string
}

// IssueStatusLocatorStore saves provider-verified remote object locators.
type IssueStatusLocatorStore interface {
	SaveIssueStatusLocator(context.Context, IssueSyncImportGuard, IssueStatusLocator) (bool, error)
}
