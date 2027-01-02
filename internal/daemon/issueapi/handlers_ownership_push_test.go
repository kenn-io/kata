package issueapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

// A refused creation prevents a later return move of the same issue from
// being sent or used as evidence that the hub can accept a claim.
func TestClaim_TimedAssignmentRefusedDependency(t *testing.T) {
	hub := testenv.New(t)
	hubProject, _ := daemontest.CreateClaimHubIssue(t, hub)
	otherHub, err := hub.DB.CreateProject(t.Context(), "other-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), otherHub.ID, "tester")
	require.NoError(t, err)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var ingests, claims, moves atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claims.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
			var body api.FederationIngestEventsRequestBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, event := range body.Events {
				if event.Type == "issue.moved" {
					moves.Add(1)
				}
			}
			if ingests.Add(1) == 1 {
				first := body.Events[0]
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.FederationIngestEventsBody{Accepted: len(body.Events) - 1, RefusedEvents: []api.FederationIngestRefusedEvent{{EventID: first.EventID, EventUID: first.EventUID, IssueUID: *first.IssueUID, Code: db.FederationProjectNotEnrolledCode, Message: "not enrolled"}}})
				return
			}
			raw, _ := json.Marshal(body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			r.ContentLength = int64(len(raw))
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), "spoke-project", hubProject.UID)
	require.NoError(t, err)
	other, err := spoke.DB.CreateProjectWithUID(t.Context(), "other-project", otherHub.UID)
	require.NoError(t, err)
	for _, pair := range [][2]db.Project{{project, hubProject}, {other, otherHub}} {
		_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: pair[0].ID, Role: db.FederationRoleSpoke, HubURL: front.URL, HubProjectID: pair[1].ID, HubProjectUID: pair[1].UID, Actor: "tester", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		grant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &pair[1].ID, Capabilities: "claim,push", Actor: "tester"})
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(pair[0].UID, config.FederationCredential{HubURL: front.URL, HubProjectID: pair[1].ID, Token: grant.Token, Capabilities: "claim,push"}))
	}
	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target", Author: "tester"})
	require.NoError(t, err)
	for i := range 35 {
		_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
		require.NoError(t, err)
	}
	moved, err := spoke.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: project.ID, ToProjectID: other.ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	back, err := spoke.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: other.ID, ToProjectID: project.ID, IfMatchRev: moved.Issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	response, raw := daemontest.EnvDoRaw(t, spoke, http.MethodPost, daemontest.IssuePathRef(project.ID, back.Issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "ttl_seconds": 120}, nil)
	daemontest.AssertAPIError(t, response.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
	require.GreaterOrEqual(t, ingests.Load(), int32(1))
	require.Zero(t, moves.Load())
	require.Zero(t, claims.Load())
}
