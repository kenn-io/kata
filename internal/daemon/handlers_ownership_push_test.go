package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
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

type pendingScanCounter struct {
	db.Storage
	calls atomic.Int32
}

func (s *pendingScanCounter) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, afterID int64, limit int) ([]db.Event, error) {
	s.calls.Add(1)
	return s.Storage.PendingFederationPushEvents(ctx, projectID, origin, afterID, limit)
}

// A timed claim on a newly created spoke issue must first make it available
// to the hub that decides the assignment.
func TestClaim_TimedAssignmentPush(t *testing.T) {
	for _, mode := range []string{"success", "slow-first-miss", "partial-failure", "definitive-error", "failure", "busy", "changed-route", "no-hook", "no-pending", "missing-target", "stalled", "kept"} {
		t.Run(mode, func(t *testing.T) {
			hub := testenv.New(t)
			hubProject, existing := createClaimHubIssue(t, hub)
			hubURL := hub.URL
			if mode == "slow-first-miss" {
				target, err := url.Parse(hub.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				var claims atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var delay time.Duration
					if strings.HasSuffix(r.URL.Path, "/actions/claim") {
						delay = 800 * time.Millisecond
						if claims.Add(1) == 1 {
							delay = 3600 * time.Millisecond
						}
					} else if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
						delay = 800 * time.Millisecond
					}
					if delay > 0 {
						select {
						case <-time.After(delay):
						case <-r.Context().Done():
							return
						}
					}
					r.Host = target.Host
					proxy.ServeHTTP(w, r)
				}))
				t.Cleanup(server.Close)
				hubURL = server.URL
			}
			calls := 0
			var issue db.Issue
			var scans *pendingScanCounter
			spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
				if mode == "no-pending" || mode == "missing-target" {
					scans = &pendingScanCounter{Storage: cfg.DB}
					cfg.DB = scans
				}
				if mode == "no-hook" {
					return
				}
				push := federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
				cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
					calls++
					switch mode {
					case "partial-failure":
						// The target was accepted before an unrelated later batch failed.
						require.NoError(t, push(ctx, binding, cred))
						return errors.New("later batch failed")
					case "definitive-error":
						require.NoError(t, push(ctx, binding, cred))
						response, raw := envDoRaw(t, hub, http.MethodPost, issuePathRef(hubProject.ID, issue.UID, "actions/claim"), map[string]any{"actor": "other", "if_unowned": true, "ttl_seconds": 120}, nil)
						require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
						return errors.New("later batch failed")
					case "failure":
						return errors.New("push failed")
					case "stalled":
						<-ctx.Done()
						return ctx.Err()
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
			if mode == "kept" {
				issue, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "old-actor"})
				require.NoError(t, err)
			}
			_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hubURL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			enrollment := createClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), "claim,push")
			require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hubURL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
			if mode != "kept" {
				issue, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
				require.NoError(t, err)
			}
			if mode == "kept" {
				events, err := spoke.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1})
				require.NoError(t, err)
				require.Len(t, events, 1)
				kept, err := spoke.DB.KeepFederationEventLocal(t.Context(), project.ID, events[0].ID)
				require.NoError(t, err)
				require.True(t, kept)
				// Other pending events must not be pushed for a retained target.
				_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated task", Author: "tester"})
				require.NoError(t, err)
			}
			if mode == "missing-target" {
				events, err := spoke.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1})
				require.NoError(t, err)
				require.Len(t, events, 1)
				require.NoError(t, spoke.DB.AdvanceFederationPushCursor(t.Context(), project.ID, events[0].ID))
				_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated task", Author: "tester"})
				require.NoError(t, err)
			}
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
			var response *http.Response
			var raw []byte
			path := issuePathRef(project.ID, issue.ShortID, "actions/claim")
			body := map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}
			if mode == "slow-first-miss" || mode == "stalled" {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				payload, err := json.Marshal(body)
				require.NoError(t, err)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, spoke.URL+path, bytes.NewReader(payload))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				response, err = (&http.Client{}).Do(req)
				require.NoError(t, err)
				defer func() { _ = response.Body.Close() }()
				raw, err = io.ReadAll(response.Body)
				require.NoError(t, err)
			} else {
				response, raw = envDoRaw(t, spoke, http.MethodPost, path, body, nil)
			}
			switch mode {
			case "failure", "changed-route", "stalled":
				assertAPIError(t, response.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
			case "kept", "no-hook", "missing-target":
				assertAPIError(t, response.StatusCode, raw, http.StatusNotFound, "issue_not_found")
			case "definitive-error":
				assertAPIError(t, response.StatusCode, raw, http.StatusConflict, "already_claimed")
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
			if mode == "failure" {
				status, err := spoke.DB.FederationSyncStatusByProject(t.Context(), project.ID)
				require.NoError(t, err)
				require.NotNil(t, status.LastError)
				require.Contains(t, *status.LastError, "push failed")
			}
			if mode == "no-pending" {
				require.Zero(t, scans.calls.Load())
			}
			if mode == "no-pending" || mode == "no-hook" || mode == "kept" || mode == "missing-target" {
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
