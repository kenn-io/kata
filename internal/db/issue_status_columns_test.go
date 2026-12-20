package db_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestImportedIssueUpdatedPayloadStatusAuthority(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	existing := db.Issue{Title: "Old", Status: "open", CreatedAt: now}
	for _, tc := range []struct {
		name, status string
		wantDelivery bool
	}{
		{"content only", "open", false},
		{"status change", "closed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := db.ImportItem{Title: "New", Status: tc.status, CreatedAt: now, UpdatedAt: now}
			payload, err := db.ImportedIssueUpdatedPayload("github:example", "123", existing, item, "")
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal([]byte(payload), &fields))
			require.Equal(t, "github:example", fields["source"])
			status, ok := db.IssueStatusEventDesiredForSource("issue.updated", []byte(payload), "todoist:example")
			require.Equal(t, tc.wantDelivery, ok)
			if tc.wantDelivery {
				require.Equal(t, "closed", status)
				_, originOK := db.IssueStatusEventDesiredForSource("issue.updated", []byte(payload), "github:example")
				require.False(t, originOK)
			}
		})
	}
}

func TestIssueStatusColumnsPreserveNullObservation(t *testing.T) {
	stamp := "2026-09-29T14:00:00+02:00"
	pending := "01HZZZZZZZZZZZZZZZZZZZZZ13"
	locator := "7"
	absent, err := db.DecodeIssueStatusColumns(nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, absent.Observed)
	observed, err := db.DecodeIssueStatusColumns(nil, &stamp, &pending, &locator, nil)
	require.NoError(t, err)
	require.NotNil(t, observed.Observed)
	require.Nil(t, observed.Observed.Raw)
	require.Equal(t, time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC), observed.Observed.Version)
	require.Equal(t, pending, observed.PendingEventUID)
	require.Equal(t, locator, observed.RemoteLocator)
	converted, err := db.NormalizeIssueStatusExport(db.ImportMappingExport{ObservedStatusAt: &stamp, PendingEventUID: &pending, RemoteLocator: &locator})
	require.NoError(t, err)
	require.Nil(t, converted.ObservedStatus)
	require.Equal(t, "2026-09-29T12:00:00Z", *converted.ObservedStatusAt)
}

func TestIssueStatusColumnsRejectIncompleteOrMalformedValues(t *testing.T) {
	raw, empty, badStamp, badUID := "open", "", "invalid", "bad-event"
	for _, input := range []struct{ raw, at, pending, locator *string }{
		{raw: &raw}, {at: &empty}, {at: &badStamp}, {pending: &badUID}, {pending: &empty}, {locator: &empty},
	} {
		_, err := db.DecodeIssueStatusColumns(input.raw, input.at, input.pending, input.locator, nil)
		require.Error(t, err)
	}
}

func TestReplayPendingStatusRequiresExactMappedMutation(t *testing.T) {
	issueID := int64(1)
	issueUID := "01HZZZZZZZZZZZZZZZZZZZZZ11"
	pendingUID := "01HZZZZZZZZZZZZZZZZZZZZZ13"
	issue := &db.IssueExport{ID: issueID, UID: issueUID, ProjectID: 2}
	mapping := db.ImportMappingExport{ProjectID: 2, IssueID: &issueID, ObjectType: "issue", Source: "notion:example", PendingEventUID: &pendingUID}
	event := db.EventExport{UID: pendingUID, ProjectID: 2, IssueID: &issueID, IssueUID: &issueUID, Type: "issue.closed"}
	require.NoError(t, db.ValidateImportRecords([]db.ImportRecord{issue, &mapping, &event}))
	t.Run("header without local ID", func(t *testing.T) {
		portable := event
		portable.IssueID = nil
		for _, kind := range []string{"issue.closed", "issue.reopened"} {
			portable.Type = kind
			require.NoError(t, db.ValidateImportRecords([]db.ImportRecord{issue, &mapping, &portable}))
		}
	})
	t.Run("status arriving from another source", func(t *testing.T) {
		inbound := event
		inbound.Type = "issue.updated"
		inbound.Payload = []byte(`{"status_sync_version":1,"source":"github:example","external_id":"1","status":"closed"}`)
		require.NoError(t, db.ValidateImportRecords([]db.ImportRecord{issue, &mapping, &inbound}))
		origin := mapping
		origin.Source = "github:example"
		require.Error(t, db.ValidateImportRecords([]db.ImportRecord{issue, &origin, &inbound}), "a change never becomes pending on the source it came from")
		for _, tc := range []struct{ name, payload string }{
			{"unmarked", `{"source":"github:example","status":"closed"}`},
			{"future version", `{"status_sync_version":2,"source":"github:example","status":"closed"}`},
			{"malformed", `{"status_sync_version":1`},
			{"no source", `{"status_sync_version":1,"status":"closed"}`},
			{"no status", `{"status_sync_version":1,"source":"github:example"}`},
			{"unknown status", `{"status_sync_version":1,"source":"github:example","status":"done"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inbound.Payload = []byte(tc.payload)
				require.Error(t, db.ValidateImportRecords([]db.ImportRecord{issue, &mapping, &inbound}))
			})
		}
	})
	for _, name := range []string{"missing", "wrong issue", "wrong local ID", "payload-only issue identity", "missing issue identity", "wrong project", "wrong mutation", "non-issue mapping"} {
		t.Run(name, func(t *testing.T) {
			invalidEvent, invalidMapping := event, mapping
			records := []db.ImportRecord{issue, &invalidMapping, &invalidEvent}
			switch name {
			case "missing":
				records = records[:2]
			case "wrong issue":
				other := "01HZZZZZZZZZZZZZZZZZZZZZ12"
				invalidEvent.IssueUID = &other
			case "wrong local ID":
				invalidEvent.IssueID = new(int64(99))
			case "payload-only issue identity":
				invalidEvent.IssueID = nil
				invalidEvent.IssueUID = nil
				invalidEvent.Payload = []byte(`{"issue_uid":"01HZZZZZZZZZZZZZZZZZZZZZ11"}`)
			case "missing issue identity":
				invalidEvent.IssueUID = nil
			case "wrong project":
				invalidEvent.ProjectID = 3
			case "wrong mutation":
				invalidEvent.Type = "issue.updated"
			case "non-issue mapping":
				invalidMapping.ObjectType = "comment"
			}
			require.Error(t, db.ValidateImportRecords(records))
		})
	}
}

func TestIssueStatusEventDesired(t *testing.T) {
	for _, tc := range []struct {
		name, eventType, payload, want string
		ok                             bool
	}{
		{"close", "issue.closed", `{}`, "closed", true},
		{"reopen", "issue.reopened", `{}`, "open", true},
		{"close from another source", "issue.updated", `{"status_sync_version":1,"source":"github:example","status":"closed"}`, "closed", true},
		{"reopen from another source", "issue.updated", `{"status_sync_version":1,"source":"github:example","status":"open"}`, "open", true},
		{"delivery only", "issue.updated", `{"status_sync_version":1,"source":"github:example","status_sync_target":"closed"}`, "closed", true},
		{"ambiguous delivery", "issue.updated", `{"status_sync_version":1,"source":"github:example","status":"closed","status_sync_target":"closed"}`, "", false},
		{"null sibling", "issue.updated", `{"status_sync_version":1,"source":"github:example","status":null,"status_sync_target":"closed"}`, "", false},
		{"invalid delivery target", "issue.updated", `{"status_sync_version":1,"source":"github:example","status_sync_target":"done"}`, "", false},
		{"unmarked", "issue.updated", `{"source":"github:example","status":"closed"}`, "", false},
		{"future version", "issue.updated", `{"status_sync_version":2,"source":"github:example","status":"closed"}`, "", false},
		{"malformed", "issue.updated", `{"status_sync_version":1`, "", false},
		{"no source", "issue.updated", `{"status_sync_version":1,"status":"closed"}`, "", false},
		{"no status", "issue.updated", `{"status_sync_version":1,"source":"github:example","title":"Retitled"}`, "", false},
		{"unknown status", "issue.updated", `{"status_sync_version":1,"source":"github:example","status":"done"}`, "", false},
		{"other event", "issue.commented", `{"status_sync_version":1,"source":"github:example","status":"closed"}`, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := db.IssueStatusEventDesired(tc.eventType, []byte(tc.payload))
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}
