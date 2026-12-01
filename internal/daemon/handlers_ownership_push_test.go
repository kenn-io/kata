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
	clientpkg "go.kenn.io/kata/internal/client"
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
	for _, mode := range []string{"success", "slow-first-miss", "partial-failure", "failure", "busy", "changed-route", "fresh-backlog", "present-backlog", "no-hook", "no-pending", "missing-target", "server-bound", "kept"} {
		t.Run(mode, func(t *testing.T) {
			hub := testenv.New(t)
			hubProject, existing := createClaimHubIssue(t, hub)
			hubURL := hub.URL
			var claimCalls, ingestCalls atomic.Int32
			if mode == "slow-first-miss" || mode == "partial-failure" || mode == "fresh-backlog" || mode == "present-backlog" {
				target, err := url.Parse(hub.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var delay time.Duration
					if strings.HasSuffix(r.URL.Path, "/actions/claim") {
						claimCalls.Add(1)
						if mode == "slow-first-miss" {
							delay = 3600 * time.Millisecond
						}
					} else if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") {
						n := ingestCalls.Add(1)
						if mode == "partial-failure" && n == 2 {
							http.Error(w, "ingest failed", http.StatusServiceUnavailable)
							return
						}
						if mode == "slow-first-miss" {
							delay = 800 * time.Millisecond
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
					case "failure":
						return errors.New("push failed")
					case "server-bound":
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
			if mode == "fresh-backlog" || mode == "present-backlog" {
				for i := range 50 {
					_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated " + strconv.Itoa(i), Author: "tester"})
					require.NoError(t, err)
				}
			}
			if mode != "kept" {
				issue, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
				require.NoError(t, err)
			}
			if mode == "partial-failure" {
				for i := range 35 {
					_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Large " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
					require.NoError(t, err)
				}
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
			if mode == "slow-first-miss" || mode == "fresh-backlog" || mode == "present-backlog" || mode == "server-bound" {
				budget := 5 * time.Second
				if mode == "server-bound" {
					budget = 20 * time.Second
				}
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
			case "failure", "changed-route", "server-bound":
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
			if mode == "no-pending" {
				require.Positive(t, scans.calls.Load())
			}
			if mode == "no-pending" || mode == "present-backlog" || mode == "no-hook" || mode == "kept" || mode == "missing-target" {
				require.Zero(t, calls)
			} else {
				require.Equal(t, 1, calls)
			}
			if mode == "slow-first-miss" || mode == "fresh-backlog" || mode == "present-backlog" || mode == "partial-failure" {
				require.EqualValues(t, 1, claimCalls.Load())
			}
			if mode == "present-backlog" {
				require.Zero(t, ingestCalls.Load())
			}
			if mode == "partial-failure" {
				require.EqualValues(t, 2, ingestCalls.Load())
				binding, err := spoke.DB.FederationBindingByProject(t.Context(), project.ID)
				require.NoError(t, err)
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
	var claims atomic.Int32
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
		if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") && blocked.Load() {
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
	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
	require.NoError(t, err)
	path := issuePathRef(project.ID, issue.ShortID, "actions/claim")
	body := map[string]any{"actor": "tester", "ttl_seconds": 120}
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spoke.URL+path, bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	_, err = http.DefaultClient.Do(req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("ingest did not start")
	}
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

// The two races are distinct: an individually acknowledged event can sit
// beyond a blocked cursor, while a background push can advance the cursor
// after the claim has read its binding.
func TestClaim_TimedAssignmentPushConcurrentDelivery(t *testing.T) {
	for _, mode := range []string{"individually-acknowledged", "acknowledged-after-miss", "background-push-after-binding-read"} {
		t.Run(mode, func(t *testing.T) {
			hub := testenv.New(t)
			hubProject, _ := createClaimHubIssue(t, hub)
			var wrapper *scanHookStore
			var pushes atomic.Int32
			spoke := testenv.New(t, func(cfg *daemon.ServerConfig) {
				base := cfg.DB
				wrapper = &scanHookStore{Storage: base}
				cfg.DB = wrapper
				push := federation.DirectSpokePushPending(base, cfg.Publish().Events)
				cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
					pushes.Add(1)
					return push(ctx, binding, cred)
				}
			})
			project, err := spoke.DB.CreateProjectWithUID(t.Context(), hubProject.Name, hubProject.UID)
			require.NoError(t, err)
			binding, err := spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			enrollment := createClaimEnrollment(t, hub, hubProject.ID, spoke.DB.InstanceUID(), "claim,push")
			cred := config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}
			require.NoError(t, config.WriteFederationCredential(project.UID, cred))
			_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier unrelated task", Author: "tester"})
			require.NoError(t, err)
			issue, event, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Target task", Author: "tester"})
			require.NoError(t, err)
			acceptTarget := func(ctx context.Context) error {
				client, err := federation.NewClient(ctx, hub.URL, enrollment.Token, clientpkg.Opts{})
				if err != nil {
					return err
				}
				_, err = client.IngestProjectEvents(ctx, hubProject.ID, []api.FederationIngestEventEnvelope{{EventID: event.ID, EventUID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, ContentHash: event.ContentHash, Payload: jsontext.Value(event.Payload), CreatedAt: event.CreatedAt}})
				if err != nil {
					return err
				}
				return spoke.DB.AcknowledgeFederationPushEvents(ctx, project.ID, []string{event.UID})
			}
			switch mode {
			case "individually-acknowledged":
				require.NoError(t, acceptTarget(t.Context()))
			case "acknowledged-after-miss":
				target, err := url.Parse(hub.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/actions/claim") {
						_, err := hub.DB.IssueByUID(r.Context(), issue.UID, db.IncludeDeletedNo)
						if errors.Is(err, db.ErrNotFound) {
							if err := acceptTarget(r.Context()); err != nil {
								http.Error(w, err.Error(), http.StatusInternalServerError)
								return
							}
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(w, `{"status":404,"error":{"code":"issue_not_found","message":"issue not found"}}`)
							return
						}
					}
					r.Host = target.Host
					proxy.ServeHTTP(w, r)
				}))
				t.Cleanup(front.Close)
				binding.HubURL = front.URL
				_, err = spoke.DB.UpsertFederationBinding(t.Context(), binding)
				require.NoError(t, err)
				cred.HubURL = front.URL
				require.NoError(t, config.WriteFederationCredential(project.UID, cred))
			case "background-push-after-binding-read":
				wrapper.beforeScan = func(ctx context.Context) error {
					done := make(chan error, 1)
					go func() { done <- federation.DirectSpokePushPending(wrapper.Storage, nil)(ctx, binding, cred) }()
					return <-done
				}
			}
			response, raw := envDoRaw(t, spoke, http.MethodPost, issuePathRef(project.ID, issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "ttl_seconds": 120}, nil)
			require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
			if mode == "individually-acknowledged" {
				require.Zero(t, pushes.Load(), "acknowledged target must not drain unrelated work")
			} else {
				require.LessOrEqual(t, pushes.Load(), int32(1), "a stale cursor may cause a redundant push")
			}
			_, err = hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
		})
	}
}

type scanHookStore struct {
	db.Storage
	once       sync.Once
	beforeScan func(context.Context) error
	err        error
}

func (s *scanHookStore) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, afterID int64, limit int) ([]db.Event, error) {
	s.once.Do(func() {
		if s.beforeScan != nil {
			s.err = s.beforeScan(ctx)
		}
	})
	if s.err != nil {
		return nil, s.err
	}
	return s.Storage.PendingFederationPushEvents(ctx, projectID, origin, afterID, limit)
}

func TestClaim_TimedAssignmentFreshFirstUse(t *testing.T) {
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var claims atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			claims.Add(1)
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
	for _, ttl := range []int{60, 7200} {
		for range 3 {
			issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
			require.NoError(t, err)
			body, err := json.Marshal(map[string]any{"actor": "tester", "ttl_seconds": ttl})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, spoke.URL+issuePathRef(project.ID, issue.ShortID, "actions/claim"), bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			cancel()
			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
			local, err := spoke.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			remote, err := hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.NotNil(t, local.Owner)
			require.Equal(t, "tester", *local.Owner)
			require.NotNil(t, local.AssignmentExpiresOn)
			require.Equal(t, local.Owner, remote.Owner)
			require.Equal(t, local.AssignmentExpiresOn, remote.AssignmentExpiresOn)
		}
	}
	require.EqualValues(t, 6, claims.Load())
}
