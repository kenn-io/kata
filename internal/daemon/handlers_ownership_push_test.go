package daemon_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

// A timed claim on a newly created spoke issue must first make it available
// to the hub that decides the assignment.
func TestClaim_TimedAssignmentPush(t *testing.T) {
	for _, mode := range []string{"success", "failure", "busy", "changed-route", "no-hook", "no-pending"} {
		t.Run(mode, func(t *testing.T) {
			hub := testenv.New(t)
			hubProject, existing := createClaimHubIssue(t, hub)
			calls := 0
			spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
				if mode == "no-hook" {
					return
				}
				push := federation.DirectSpokePushPending(cfg.DB)
				cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
					calls++
					switch mode {
					case "failure":
						return errors.New("push failed")
					case "busy":
						return &federation.HubStatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"admission_limited","message":"busy"}}`, RetryAfter: 5 * time.Second}
					case "changed-route":
						binding.HubURL = "https://other.example"
						_, err := cfg.DB.UpsertFederationBinding(ctx, binding)
						return err
					default:
						return push(ctx, binding, cred)
					}
				}
			})
			project, err := spoke.DB.CreateProjectWithUID(t.Context(), hubProject.Name, hubProject.UID)
			require.NoError(t, err)
			_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			enrollment := createClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), "claim,push")
			require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
			issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
			require.NoError(t, err)
			if mode == "no-pending" {
				// The target is already on the hub; the unrelated new issue remains pending.
				events, err := hub.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: hubProject.ID, IssueUID: existing.UID, Types: []string{"issue.created"}, Limit: 1})
				require.NoError(t, err)
				require.Len(t, events, 1)
				e := events[0]
				_, err = spoke.DB.InsertRemoteEvent(t.Context(), project.ID, db.RemoteEvent{EventUID: e.UID, OriginInstanceUID: e.OriginInstanceUID, ProjectUID: e.ProjectUID, ProjectName: e.ProjectName, IssueUID: e.IssueUID, Type: e.Type, Actor: e.Actor, HLCPhysicalMS: e.HLCPhysicalMS, HLCCounter: e.HLCCounter, ContentHash: e.ContentHash, Payload: jsontext.Value(e.Payload), CreatedAt: e.CreatedAt})
				require.NoError(t, err)
				require.NoError(t, spoke.DB.MaterializeFederatedProject(t.Context(), project.ID))
				issue, err = spoke.DB.IssueByUID(t.Context(), existing.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			}
			response, raw := envDoRaw(t, spoke, http.MethodPost, issuePathRef(project.ID, issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
			switch mode {
			case "failure", "changed-route", "no-hook":
				assertAPIError(t, response.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
			case "busy":
				assertAPIError(t, response.StatusCode, raw, http.StatusTooManyRequests, "server_busy")
			default:
				require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
				var out api.ClaimResponseBody
				require.NoError(t, json.Unmarshal(raw, &out))
				hubIssue, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				local, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.NotNil(t, out.Issue.Owner)
				require.Equal(t, "tester", *out.Issue.Owner)
				require.Equal(t, out.Issue.Owner, hubIssue.Owner)
				require.Equal(t, out.Issue.Owner, local.Owner)
				require.NotNil(t, out.Issue.AssignmentExpiresOn)
				require.Equal(t, out.Issue.AssignmentExpiresOn, hubIssue.AssignmentExpiresOn)
				require.Equal(t, out.Issue.AssignmentExpiresOn, local.AssignmentExpiresOn)
			}
			if mode == "no-pending" || mode == "no-hook" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if mode == "failure" || mode == "busy" || mode == "changed-route" || mode == "no-hook" {
				_, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.ErrorIs(t, err, db.ErrNotFound)
				local, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, local.Owner)
			}
		})
	}
}
