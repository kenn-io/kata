package claimapi_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// The lease_* names are the current ones. The claim_* names, which the other
// show tests read, are deprecated copies.
func TestShowIssueReportsLeaseFields(t *testing.T) {
	hub := testenv.New(t)
	project, issue := daemontest.CreateClaimHubIssue(t, hub)
	now := time.Now().UTC()
	_, err := hub.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: project.ID, IssueRef: issue.ShortID, ClaimKind: "hard", Now: now,
		Principal: db.ClaimPrincipal{HolderInstanceUID: hub.DB.InstanceUID(), Holder: "alice", ClientKind: "cli"},
	})
	require.NoError(t, err)
	enqueueShowPendingClaim(t, hub.DB, project.ID, issue.ShortID, "bob", now)
	const uids = "ABCD"
	for i := range uids {
		offending := daemontest.ClaimAuditDeliveryRemoteEvent(t, project, daemontest.FederationTestSpokeUID, issue.UID,
			"01HZNQ7VFPK1XGD8R5MABCD4V"+uids[i:i+1], "issue.updated", fmt.Sprintf("agent-%d", i), now.Add(time.Duration(i)*time.Minute).UnixMilli())
		_, err := hub.DB.IngestFederationEvents(t.Context(), db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: daemontest.FederationTestSpokeUID,
			Events: []db.FederationIngestEvent{{SourceEventID: int64(i + 1), Event: offending}},
		})
		require.NoError(t, err)
	}

	resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodGet, daemontest.IssuePathRef(project.ID, issue.ShortID, ""), nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body api.ShowIssueResponseBody
	require.NoError(t, json.Unmarshal(raw, &body))
	require.NotNil(t, body.Lease)
	require.Equal(t, "alice", body.Lease.Holder)
	require.Equal(t, "hard", body.Lease.ClaimKind)
	require.Len(t, body.PendingLeases, 1)
	require.Equal(t, "bob", body.PendingLeases[0].Holder)
	require.NotNil(t, body.LeaseHubNow)
	require.False(t, body.LeaseHubNow.IsZero())

	// The page holds the newest three violations, but the count covers all.
	require.NotNil(t, body.LeaseViolationCount)
	require.Equal(t, int64(4), *body.LeaseViolationCount)
	require.Len(t, body.LeaseViolations, 3)
	for i, violation := range body.LeaseViolations {
		require.Equal(t, fmt.Sprintf("agent-%d", 3-i), violation.Actor)
		require.Equal(t, "issue.updated", violation.OffendingEventType)
		require.Equal(t, daemontest.FederationTestSpokeUID, violation.OffendingOriginInstanceUID)
		require.Equal(t, "uncovered_work", violation.Reason)
	}
}

// A claim follows its issue to another project, so its holder can keep working
// through the old reference and nobody else can.
func TestMovedIssueKeepsItsClaimThroughTheOldReference(t *testing.T) {
	hub := testenv.New(t)
	source, issue := daemontest.CreateClaimHubIssue(t, hub)
	target := daemontest.CreateFederatedHubProject(t, hub, "target-project")
	_, err := hub.DB.AcquireClaim(t.Context(), db.AcquireClaimParams{
		ProjectID: source.ID, IssueRef: issue.UID, ClaimKind: "hard", Now: time.Now().UTC(),
		Principal: db.ClaimPrincipal{HolderInstanceUID: hub.DB.InstanceUID(), Holder: "worker", ClientKind: "cli"},
	})
	require.NoError(t, err)
	oldPath := daemontest.IssuePathRef(source.ID, issue.ShortID, "")
	resp, raw := daemontest.EnvDoRaw(t, hub, http.MethodPost, oldPath+"/actions/move",
		map[string]any{"actor": "worker", "to_project_uid": target.UID}, map[string]string{"If-Match": fmt.Sprintf(`"rev-%d"`, issue.Revision)})
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	resp, raw = daemontest.EnvDoRaw(t, hub, http.MethodPatch, oldPath, map[string]any{"actor": "other", "title": "taken over"}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusConflict, "claim_denied")
	resp, raw = daemontest.EnvDoRaw(t, hub, http.MethodPatch, oldPath, map[string]any{"actor": "worker", "title": "continued work"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	stored, err := hub.DB.IssueByID(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, stored.ProjectID)
	require.Equal(t, "continued work", stored.Title)
}
