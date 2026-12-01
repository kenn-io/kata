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
	"strconv"
	"strings"
	"sync"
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

// A timed claim on a newly created spoke issue must first make it available
// to the hub that decides the assignment.
func TestClaim_TimedAssignmentPush(t *testing.T) {
	for _, mode := range []string{"success", "partial-before-target", "failure", "busy", "changed-route", "server-bound", "fresh-backlog", "present-backlog", "no-hook", "no-pending", "missing-target", "kept"} {
		t.Run(mode, func(t *testing.T) {
			hub := testenv.New(t)
			hubProject, existing := createClaimHubIssue(t, hub)
			hubURL := hub.URL
			var claimCalls, ingestCalls atomic.Int32
			var pushBudget atomic.Int64
			if mode == "partial-before-target" || mode == "fresh-backlog" || mode == "present-backlog" {
				target, err := url.Parse(hub.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var delay time.Duration
					if strings.HasSuffix(r.URL.Path, "/actions/claim") {
						claimCalls.Add(1)
					} else if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
						n := ingestCalls.Add(1)
						if mode == "partial-before-target" && n == 2 {
							http.Error(w, "ingest failed", http.StatusServiceUnavailable)
							return
						}
						if mode == "fresh-backlog" || mode == "present-backlog" {
							delay = 200 * time.Millisecond
						}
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
			var firstEarlierUID string
			spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
				if mode == "no-hook" {
					return
				}
				push := federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
				cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
					calls++
					switch mode {
					case "failure":
						return errors.New("push failed")
					case "server-bound":
						deadline, ok := ctx.Deadline()
						if ok {
							pushBudget.Store(int64(time.Until(deadline)))
						}
						return errors.New("push stopped")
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
			if mode == "fresh-backlog" || mode == "present-backlog" {
				for i := range 50 {
					_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated " + strconv.Itoa(i), Author: "tester"})
					require.NoError(t, err)
				}
			}
			if mode == "partial-before-target" {
				for i := range 35 {
					_, event, createErr := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
					require.NoError(t, createErr)
					if i == 0 {
						firstEarlierUID = event.UID
					}
				}
			}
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
			if mode == "no-pending" || mode == "present-backlog" {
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
			if mode == "fresh-backlog" || mode == "present-backlog" {
				budget := 5 * time.Second
				ctx, cancel := context.WithTimeout(t.Context(), budget)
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
			case "failure", "changed-route", "partial-before-target", "server-bound":
				assertAPIError(t, response.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
			case "kept", "no-hook", "missing-target":
				assertAPIError(t, response.StatusCode, raw, http.StatusNotFound, "issue_not_found")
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
			if mode == "no-pending" || mode == "present-backlog" || mode == "no-hook" || mode == "kept" || mode == "missing-target" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if mode == "server-bound" {
				require.InDelta(t, 15*time.Second, time.Duration(pushBudget.Load()), float64(time.Second))
			}
			if mode == "fresh-backlog" || mode == "present-backlog" {
				require.EqualValues(t, 1, claimCalls.Load())
			}
			if mode == "present-backlog" {
				require.Zero(t, ingestCalls.Load())
			}
			if mode == "partial-before-target" {
				require.Zero(t, claimCalls.Load())
				require.EqualValues(t, 2, ingestCalls.Load())
				binding, err := spoke.DB.FederationBindingByProject(t.Context(), project.ID)
				require.NoError(t, err)
				require.Positive(t, binding.PushCursorEventID)
				acknowledged, err := spoke.DB.IsFederationEventAcknowledged(t.Context(), project.ID, firstEarlierUID)
				require.NoError(t, err)
				require.True(t, acknowledged)
				pending, err := spoke.DB.PendingFederationPushEvents(t.Context(), project.ID, spoke.DB.InstanceUID(), binding.PushCursorEventID, 1000)
				require.NoError(t, err)
				require.NotEmpty(t, pending)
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

// Cancellation belongs to the caller: a timed-out push must not send a claim,
// and a later request can resume the same delivery.
func TestClaim_TimedAssignmentPushClientCancellation(t *testing.T) {
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var claims, ingests atomic.Int32
	var blocked atomic.Bool
	blocked.Store(true)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	finished := make(chan struct{}, 1)
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claims.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") && ingests.Add(1) == 2 && blocked.Load() {
			started <- struct{}{}
			<-release
			finished <- struct{}{}
			return
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: server.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), "claim,push")
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: server.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
	var firstUID string
	for i := range 35 {
		_, event, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
		require.NoError(t, err)
		if i == 0 {
			firstUID = event.UID
		}
	}
	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
	require.NoError(t, err)
	path := issuePathRef(project.ID, issue.ShortID, "actions/claim")
	body := map[string]any{"actor": "tester", "ttl_seconds": 120}
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spoke.URL+path, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	result := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("second ingest did not start")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("claim did not cancel")
	}
	acknowledged, err := spoke.DB.IsFederationEventAcknowledged(t.Context(), project.ID, firstUID)
	require.NoError(t, err)
	require.True(t, acknowledged)
	releaseOnce.Do(func() { close(release) })
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("ingest did not unblock")
	}
	require.Zero(t, claims.Load())
	local, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Nil(t, local.Owner)
	blocked.Store(false)
	response, raw := envDoRaw(t, spoke, http.MethodPost, path, body, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	require.EqualValues(t, 1, claims.Load())
}

// A push error must not hide delivery completed by the same or another sync.
func TestClaim_TimedAssignmentPushConcurrentDelivery(t *testing.T) {
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
	spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
		push := federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events)
		cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
			if err := push(ctx, binding, cred); err != nil {
				return err
			}
			return errors.New("push reported an error after delivery")
		}
	})
	project, err := spoke.DB.CreateProjectWithUID(t.Context(), hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), "claim,push")
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}))
	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target task", Author: "tester"})
	require.NoError(t, err)
	response, raw := envDoRaw(t, spoke, http.MethodPost, issuePathRef(project.ID, issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "ttl_seconds": 120}, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	remote, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, remote.Owner)
	require.Equal(t, "tester", *remote.Owner)
}

// A refused creation prevents a later return move of the same issue from
// being sent or used as evidence that the hub can accept a claim.
func TestClaim_TimedAssignmentRefusedDependency(t *testing.T) {
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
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
	spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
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
	response, raw := envDoRaw(t, spoke, http.MethodPost, issuePathRef(project.ID, back.Issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "ttl_seconds": 120}, nil)
	assertAPIError(t, response.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
	require.GreaterOrEqual(t, ingests.Load(), int32(1))
	require.Zero(t, moves.Load())
	require.Zero(t, claims.Load())
}
