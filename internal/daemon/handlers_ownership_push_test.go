package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

type claimPushStore struct {
	db.Storage
	pendingReads         int
	canceledBindingReads int
}

func (s *claimPushStore) PendingFederationPushEvents(ctx context.Context, project int64, origin string, after int64, limit int) ([]db.Event, error) {
	s.pendingReads++
	return s.Storage.PendingFederationPushEvents(ctx, project, origin, after, limit)
}

func (s *claimPushStore) FederationBindingByProject(ctx context.Context, project int64) (db.FederationBinding, error) {
	if ctx.Err() != nil {
		s.canceledBindingReads++
	}
	return s.Storage.FederationBindingByProject(ctx, project)
}

// A timed claim on a newly created spoke issue must first make it available
// to the hub that decides the assignment.
func TestClaim_TimedAssignmentPush(t *testing.T) {
	for _, mode := range []string{"success", "concurrent-delivery", "canceled", "partial-before-target", "partial-before-target-postgres", "failure", "busy", "changed-route", "no-hook", "no-pending", "missing-target", "kept"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			hub := testenv.New(t)
			hubProject, existing := createClaimHubIssue(t, hub)
			hubURL := hub.URL
			partial := mode == "partial-before-target" || mode == "partial-before-target-postgres"
			var claimCalls, ingestCalls atomic.Int32
			if partial || mode == "canceled" || mode == "changed-route" || mode == "no-pending" || mode == "success" {
				target, err := url.Parse(hub.URL)
				require.NoError(t, err)
				proxy := httputil.NewSingleHostReverseProxy(target)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/actions/claim") {
						claimCalls.Add(1)
					}
					if strings.HasSuffix(r.URL.Path, "/federation/events:ingest") && ingestCalls.Add(1) == 2 && partial {
						http.Error(w, "ingest failed", http.StatusServiceUnavailable)
						return
					}
					r.Host = target.Host
					proxy.ServeHTTP(w, r)
				}))
				t.Cleanup(server.Close)
				hubURL = server.URL
			}

			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			var storage db.Storage
			var err error
			if mode == "partial-before-target-postgres" {
				dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
				t.Cleanup(cleanup)
				storage, err = pgstore.Open(ctx, dsn)
			} else {
				storage, err = testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = storage.Close() })

			store := &claimPushStore{Storage: storage}
			cfg := daemon.ServerConfig{DB: store}
			push := federation.DirectSpokePushPending(store, cfg.Publish().Events)
			calls := 0
			var pushBudget time.Duration
			var pushCancellation error
			claimCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			if mode != "no-hook" {
				cfg.FederationPushPending = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
					calls++
					switch mode {
					case "failure":
						deadline, ok := ctx.Deadline()
						if ok {
							pushBudget = time.Until(deadline)
						}
						return errors.New("push failed")
					case "busy":
						return &federation.HubStatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"admission_limited","message":"busy"}}`, RetryAfter: 5 * time.Second}
					}
					if err := push(ctx, binding, cred); err != nil {
						return err
					}
					switch mode {
					case "changed-route":
						// Complete delivery first so pendingPushMayMaterializeIssue is
						// false and only route revalidation causes the 503.
						current, err := store.FederationBindingByProject(ctx, binding.ProjectID)
						if err != nil {
							return err
						}
						current.HubURL = "https://other.example"
						_, err = store.UpsertFederationBinding(ctx, current)
						return err
					case "concurrent-delivery":
						return errors.New("push reported an error after delivery")
					case "canceled":
						// Finish delivery before canceling so the pending target cannot
						// prevent the claim on its own.
						cancel()
						pushCancellation = ctx.Err()
					}
					return nil
				}
			}
			spoke := daemon.NewServer(cfg)
			t.Cleanup(func() { _ = spoke.Close() })
			project, err := store.CreateProjectWithUID(ctx, hubProject.Name, hubProject.UID)
			require.NoError(t, err)
			var issue, settled db.Issue
			if mode == "kept" {
				issue, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "old-actor"})
				require.NoError(t, err)
			}
			binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hubURL, HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
			require.NoError(t, err)
			enrollment := createClaimEnrollment(t, hub, hubProject.ID, store.InstanceUID(), "claim,push")
			credential := config.FederationCredential{HubURL: hubURL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "claim,push"}
			require.NoError(t, config.WriteFederationCredential(project.UID, credential))
			var firstEarlierUID string
			if partial {
				for i := range 35 {
					_, event, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Earlier " + strconv.Itoa(i), Body: strings.Repeat("example issue body\n", 1536), Author: "tester"})
					require.NoError(t, err)
					if i == 0 {
						firstEarlierUID = event.UID
					}
				}
			}
			switch mode {
			case "no-pending":
				// Exercise both a locally acknowledged issue and an imported hub issue.
				settled, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Settled task", Author: "tester"})
				require.NoError(t, err)
				require.NoError(t, push(ctx, binding, credential))
				store.pendingReads = 0
				ingestCalls.Store(0)
				events, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hubProject.ID, IssueUID: existing.UID, Types: []string{"issue.created"}, Limit: 1})
				require.NoError(t, err)
				require.Len(t, events, 1)
				e := events[0]
				_, err = store.InsertRemoteEvent(ctx, project.ID, db.RemoteEvent{EventUID: e.UID, OriginInstanceUID: e.OriginInstanceUID, ProjectUID: e.ProjectUID, ProjectName: e.ProjectName, IssueUID: e.IssueUID, Type: e.Type, Actor: e.Actor, HLCPhysicalMS: e.HLCPhysicalMS, HLCCounter: e.HLCCounter, ContentHash: e.ContentHash, Payload: jsontext.Value(e.Payload), CreatedAt: e.CreatedAt})
				require.NoError(t, err)
				require.NoError(t, store.MaterializeFederatedProject(ctx, project.ID))
				issue, err = store.IssueByUID(ctx, existing.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
			case "kept":
				events, err := store.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, IssueUID: issue.UID, Types: []string{"issue.created"}, Limit: 1})
				require.NoError(t, err)
				require.Len(t, events, 1)
				kept, err := store.KeepFederationEventLocal(ctx, project.ID, events[0].ID)
				require.NoError(t, err)
				require.True(t, kept)
			default:
				var event db.Event
				issue, event, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "New task", Author: "tester"})
				require.NoError(t, err)
				if mode == "missing-target" {
					require.NoError(t, store.AdvanceFederationPushCursor(ctx, project.ID, event.ID))
				}
			}
			if mode == "kept" || mode == "missing-target" || mode == "no-pending" {
				_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Unrelated task", Author: "tester"})
				require.NoError(t, err)
			}

			claim := func(ctx context.Context, target db.Issue) (int, []byte) {
				path := issuePathRef(project.ID, target.ShortID, "actions/claim")
				ctx = context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"actor":"tester","if_unowned":true,"ttl_seconds":120}`))
				req.RemoteAddr = "127.0.0.1:1234"
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				spoke.Handler().ServeHTTP(rec, req)
				return rec.Code, rec.Body.Bytes()
			}
			status, raw := claim(claimCtx, issue)
			if mode == "canceled" {
				require.ErrorIs(t, pushCancellation, context.Canceled)
				require.Zero(t, store.canceledBindingReads, "canceled claims stop before rechecking the route")
				require.Zero(t, claimCalls.Load())
				remote, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, remote.Owner)
				local, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, local.Owner)
				status, raw = claim(ctx, issue)
				require.EqualValues(t, 1, claimCalls.Load())
			}

			switch mode {
			case "failure", "changed-route", "partial-before-target", "partial-before-target-postgres":
				assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")
			case "kept", "no-hook", "missing-target":
				assertAPIError(t, status, raw, http.StatusNotFound, "issue_not_found")
			case "busy":
				assertAPIError(t, status, raw, http.StatusTooManyRequests, "server_busy")
			default:
				require.Equal(t, http.StatusOK, status, string(raw))
				var out api.ClaimResponseBody
				require.NoError(t, json.Unmarshal(raw, &out))
				hubIssue, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				local, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.NotNil(t, out.Issue.Owner)
				require.Equal(t, "tester", *out.Issue.Owner)
				require.Equal(t, out.Issue.Owner, hubIssue.Owner)
				require.Equal(t, out.Issue.Owner, local.Owner)
				require.NotNil(t, out.Issue.AssignmentExpiresOn)
				require.Equal(t, out.Issue.AssignmentExpiresOn, hubIssue.AssignmentExpiresOn)
				require.Equal(t, out.Issue.AssignmentExpiresOn, local.AssignmentExpiresOn)
			}
			switch mode {
			case "no-pending":
				require.EqualValues(t, 1, claimCalls.Load())
				status, raw := claim(ctx, settled)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.EqualValues(t, 2, claimCalls.Load())
				require.Zero(t, ingestCalls.Load())
				require.Zero(t, store.pendingReads)
				require.Zero(t, calls)
			case "success":
				require.EqualValues(t, 1, claimCalls.Load())
				require.EqualValues(t, 1, ingestCalls.Load())
				require.Equal(t, 1, calls)
			case "no-hook", "kept", "missing-target":
				require.Zero(t, calls)
			default:
				require.Equal(t, 1, calls)
			}
			if mode == "failure" {
				require.InDelta(t, 15*time.Second, pushBudget, float64(time.Second))
			}
			if partial {
				require.Zero(t, claimCalls.Load())
				require.EqualValues(t, 2, ingestCalls.Load())
				binding, err := store.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				require.Positive(t, binding.PushCursorEventID)
				acknowledged, err := store.IsFederationEventAcknowledged(ctx, project.ID, firstEarlierUID)
				require.NoError(t, err)
				require.True(t, acknowledged)
				target, err := db.PendingFederationMaterializingEventID(ctx, store, project.ID, binding.PushCursorEventID, issue.UID)
				require.NoError(t, err)
				require.Positive(t, target)
				status, raw := claim(ctx, issue)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.EqualValues(t, 1, claimCalls.Load())
			}
			if mode == "changed-route" {
				require.Zero(t, claimCalls.Load())
				current, err := store.FederationBindingByProject(ctx, project.ID)
				require.NoError(t, err)
				target, err := db.PendingFederationMaterializingEventID(ctx, store, project.ID, current.PushCursorEventID, issue.UID)
				require.NoError(t, err)
				require.Zero(t, target, "delivery finished before route changed")
				hubIssue, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, hubIssue.Owner)
				local, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, local.Owner)
			}
			if mode == "failure" || mode == "busy" || mode == "no-hook" {
				_, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.ErrorIs(t, err, db.ErrNotFound)
				local, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
				require.NoError(t, err)
				require.Nil(t, local.Owner)
			}
		})
	}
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
