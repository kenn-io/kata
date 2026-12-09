package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/testfix"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type spokeBudgetFixture struct {
	hub        *testenv.Env
	hubProject db.Project
	spoke      *daemon.Server
	spokeDB    db.Storage
	project    db.Project
	binding    db.FederationBinding
	credential config.FederationCredential
	logs       *syncBuffer
}

func newSpokeBudgetFixture(
	t *testing.T,
	proxyHandler func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc,
	customize func(cfg *daemon.ServerConfig, store db.Storage),
) *spokeBudgetFixture {
	t.Helper()
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject, _ := createClaimHubIssue(t, hub)
	hubURL := hub.URL
	if proxyHandler != nil {
		target, err := url.Parse(hub.URL)
		require.NoError(t, err)
		proxy := httputil.NewSingleHostReverseProxy(target)
		front := httptest.NewServer(proxyHandler(target, proxy))
		t.Cleanup(front.Close)
		hubURL = front.URL
	}

	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	store, err := testfix.OpenSQLite(ctx, filepath.Join(home, "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	logs := &syncBuffer{}
	cfg := daemon.ServerConfig{
		DB:     store,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}
	cfg.FederationPushPending = federation.DirectSpokePushPending(store, cfg.Publish().Events)
	if customize != nil {
		customize(&cfg, store)
	}
	spoke := daemon.NewServer(cfg)
	t.Cleanup(func() { _ = spoke.Close() })

	project, err := store.CreateProjectWithUID(ctx, "spoke-project", hubProject.UID)
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hubURL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	enrollment := createClaimEnrollment(t, hub, hubProject.ID, store.InstanceUID(), "claim,push")
	credential := config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: hubProject.ID,
		Token:        enrollment.Token,
		Capabilities: "claim,push",
	}
	require.NoError(t, config.WriteFederationCredential(project.UID, credential))

	return &spokeBudgetFixture{
		hub:        hub,
		hubProject: hubProject,
		spoke:      spoke,
		spokeDB:    store,
		project:    project,
		binding:    binding,
		credential: credential,
		logs:       logs,
	}
}

func (f *spokeBudgetFixture) postClaimWithHeaders(ctx context.Context, shortID, body string, headers map[string]string) (int, []byte) {
	path := issuePathRef(f.project.ID, shortID, "actions/claim")
	ctx = context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	f.spoke.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (f *spokeBudgetFixture) postClaim(ctx context.Context, shortID, body string, timeoutHeader string) (int, []byte) {
	return f.postClaimWithHeaders(ctx, shortID, body, map[string]string{
		api.RequestTimeoutHeader: timeoutHeader,
	})
}

func TestClaim_TimedAssignmentPushTimeoutReturnsOfflineBeforeClientBudgetAndLogs(t *testing.T) {
	var claimCalls atomic.Int32
	var observedPushBudget time.Duration

	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				claimCalls.Add(1)
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, _ db.Storage) {
		cfg.FederationPushPending = func(ctx context.Context, _ db.FederationBinding, _ config.FederationCredential) error {
			if deadline, ok := ctx.Deadline(); ok {
				observedPushBudget = time.Until(deadline)
			}
			<-ctx.Done()
			return ctx.Err()
		}
	})

	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Slow ingest task", Author: "tester",
	})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "5000")
		elapsed := time.Since(start)

		require.Equal(t, 4*time.Second, elapsed, "push timeout must fit inside the 5s client budget")
		require.Equal(t, 4*time.Second, observedPushBudget)
		require.Zero(t, claimCalls.Load(), "claim must not be sent to hub when push times out")
		assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")

		var env api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &env))
		assert.Contains(t, env.Error.Message, "waiting on hub")
		assert.Contains(t, env.Error.Message, "spoke-project")
		assert.Contains(t, env.Error.Message, "claim was not sent")
		assert.Equal(t, "push_pending", env.Error.Data["leg"])
		assert.Equal(t, "spoke-project", env.Error.Data["project"])
		assert.Equal(t, false, env.Error.Data["sent"])

		logText := f.logs.String()
		assert.Contains(t, logText, "handler=claimIssue")
		assert.Contains(t, logText, "leg=push_pending")
		assert.Contains(t, logText, "project=spoke-project")
		assert.Contains(t, logText, "sent=false")
	})
}

func TestClaim_TimedAssignmentClientTimeoutHeaderControlsPushBudget(t *testing.T) {
	var observedPushBudget time.Duration
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, _ db.Storage) {
		cfg.FederationPushPending = func(ctx context.Context, _ db.FederationBinding, _ config.FederationCredential) error {
			if deadline, ok := ctx.Deadline(); ok {
				observedPushBudget = time.Until(deadline)
			}
			<-ctx.Done()
			return ctx.Err()
		}
	})
	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Extended budget task", Author: "tester",
	})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "40000")
		elapsed := time.Since(start)

		require.Equal(t, 39*time.Second, elapsed, "40s client budget must leave 1s headroom")
		require.Equal(t, 39*time.Second, observedPushBudget)
		assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")
	})
}

func TestClaim_TimedAssignmentUpstreamClaimPendingRetainsAttemptAndRecovers(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				// Simulate an upstream relay returning a coded 504 claim_pending
				// after the root hub already committed the claim.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = w.Write([]byte(`{"status":504,"error":{"code":"claim_pending","message":"timed out waiting on root hub; claim result is pending","data":{"leg":"hub_claim","sent":true,"pending":true}}}`))
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Upstream claim_pending task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

	// Retrying --if-unowned --ttl MUST retain the pending attempt ID across an
	// upstream coded 504 claim_pending and recover instead of returning 409.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)

	// Once delivered, a subsequent --if-unowned claim must still conflict.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
}

func TestClaim_TimedAssignmentForwardsRemainingBudgetHeaderToHub(t *testing.T) {
	var forwardedMS atomic.Int64
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				if rawMS := r.Header.Get(api.RequestTimeoutHeader); rawMS != "" {
					if parsed, err := strconv.ParseInt(rawMS, 10, 64); err == nil {
						forwardedMS.Store(parsed)
					}
				}
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Propagated budget task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// A 40s client budget must forward >30s (39s minus local overhead) to the
	// next hop instead of letting an upstream relay fall back to its 15s default.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "40000")
	require.Equal(t, http.StatusOK, status, string(raw))
	gotMS := forwardedMS.Load()
	require.Greater(t, gotMS, int64(30000), "upstream hop must receive the extended remaining budget, not fall back to 15s")
	require.LessOrEqual(t, gotMS, int64(39000), "forwarded budget must respect the 1s headroom reserved by this hop")
}

type blockingInsertRemoteEventStore struct {
	db.Storage
	blockFirst atomic.Bool
}

func (s *blockingInsertRemoteEventStore) InsertRemoteEvent(ctx context.Context, projectID int64, event db.RemoteEvent) (bool, error) {
	if s.blockFirst.Swap(false) {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return s.Storage.InsertRemoteEvent(ctx, projectID, event)
}

func TestClaim_TimedAssignmentLocalApplyTimeoutReturnsPendingAndRetainsAttempt(t *testing.T) {
	var wrapped *blockingInsertRemoteEventStore
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, store db.Storage) {
		wrapped = &blockingInsertRemoteEventStore{Storage: store}
		wrapped.blockFirst.Store(true)
		cfg.DB = wrapped
	})

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Local apply timeout task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Attempt 1 commits on the hub, then stalls in local InsertRemoteEvent until
	// claimCtx expires. The daemon must return 504 claim_pending inside the
	// client budget and retain the pending attempt ID.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "800")
	assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)
	var env api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &env))
	assert.Equal(t, "apply_local", env.Error.Data["leg"])
	assert.Equal(t, true, env.Error.Data["sent"])
	assert.Equal(t, true, env.Error.Data["pending"])

	// Attempt 2 recovers the committed claim and applies it locally.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)

	localAfter, err := f.spokeDB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, localAfter.Owner)
	assert.Equal(t, "tester", *localAfter.Owner)
}

func TestClaim_TimedAssignmentUpstreamRelayPullFailedRetainsAttemptAndRecovers(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				// Simulate an upstream relay returning a coded 502
				// federation_pull_failed after the root hub already committed.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"status":502,"error":{"code":"federation_pull_failed","message":"could not synchronize the moved issue's destination project"}}`))
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Upstream relay pull failed task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusBadGateway, "federation_pull_failed")

	// Retrying --if-unowned --ttl MUST retain the pending attempt ID across an
	// upstream post-commit 502 federation_pull_failed and recover cleanly.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
}

type blockingBindingLookupStore struct {
	db.Storage
	blockBinding          atomic.Bool
	bindingTimedOut       atomic.Bool
	projectByIDAfterBlock atomic.Int32
}

func (s *blockingBindingLookupStore) FederationBindingByProject(ctx context.Context, projectID int64) (db.FederationBinding, error) {
	if s.blockBinding.Load() {
		<-ctx.Done()
		s.bindingTimedOut.Store(true)
		return db.FederationBinding{}, ctx.Err()
	}
	return s.Storage.FederationBindingByProject(ctx, projectID)
}

func (s *blockingBindingLookupStore) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	if s.bindingTimedOut.Load() {
		s.projectByIDAfterBlock.Add(1)
	}
	return s.Storage.ProjectByID(ctx, id)
}

func TestClaim_TimedAssignmentBindingTimeoutDoesNotQueryProjectLabelAfterExpiry(t *testing.T) {
	var wrapped *blockingBindingLookupStore
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, store db.Storage) {
		wrapped = &blockingBindingLookupStore{Storage: store}
		cfg.DB = wrapped
	})

	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Pool exhaustion task", Author: "tester",
	})
	require.NoError(t, err)
	wrapped.blockBinding.Store(true)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "5000")
		elapsed := time.Since(start)

		require.Equal(t, 4*time.Second, elapsed)
		require.True(t, wrapped.bindingTimedOut.Load())
		require.Zero(t, wrapped.projectByIDAfterBlock.Load(), "timeout response must not issue a fresh DB lookup on unbounded ctx")
		assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")
		var env api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &env))
		assert.Equal(t, "federation_transport", env.Error.Data["leg"])
		assert.Equal(t, false, env.Error.Data["sent"])
	})
}

type blockingEventsByUIDsStore struct {
	db.Storage
	blockFirst atomic.Bool
}

func (s *blockingEventsByUIDsStore) EventsByUIDs(ctx context.Context, projectID int64, uids []string) ([]db.Event, error) {
	if s.blockFirst.Swap(false) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Storage.EventsByUIDs(ctx, projectID, uids)
}

func TestClaim_TimedAssignmentLocalApplyMaterializeTimeoutPublishesOnRetry(t *testing.T) {
	bcast := daemon.NewEventBroadcaster()
	var wrapped *blockingEventsByUIDsStore
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, store db.Storage) {
		cfg.Broadcaster = bcast
		wrapped = &blockingEventsByUIDsStore{Storage: store}
		cfg.DB = wrapped
	})

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Unpublished local apply task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	sub := bcast.Subscribe(daemon.SubFilter{ProjectID: f.project.ID})
	defer sub.Unsub()

	// Enable blocking right before Attempt 1 so InsertRemoteEvent commits the
	// assignment event, then EventsByUIDs stalls until claimCtx expires before
	// broadcast publication runs.
	wrapped.blockFirst.Store(true)
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "800")
	assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

	// Nothing was published during the interrupted Attempt 1.
	select {
	case msg := <-sub.Ch:
		t.Fatalf("unexpected broadcast before recovery: %+v", msg)
	default:
	}

	// Attempt 2 sees duplicate InsertRemoteEvent (inserted=false) but MUST still
	// publish the previously unpublished assignment event once.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))

	var published []string
	for {
		select {
		case msg := <-sub.Ch:
			if msg.Event != nil {
				published = append(published, msg.Event.Type)
			}
		default:
			goto drained
		}
	}
drained:
	require.Equal(t, []string{"issue.assigned"}, published, "retry after interrupted local apply must publish the committed assignment event")
}

func TestClaim_TimedAssignmentExpiredTakeoverRetryReplaysBothEvents(t *testing.T) {
	bcast := daemon.NewEventBroadcaster()
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, _ db.Storage) {
		cfg.Broadcaster = bcast
	})

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Expired takeover retry task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Create an already-expired assignment on the hub for another actor so the
	// takeover generates both issue.assignment_expired and issue.assigned.
	hubIssue, err := f.hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = f.hub.DB.ClaimOwner(ctx, db.ClaimOwnerParams{
		IssueID: hubIssue.ID, Actor: "alice", TTL: time.Minute,
		Now: time.Now().UTC().Add(-10 * time.Minute),
	})
	require.NoError(t, err)

	sub := bcast.Subscribe(daemon.SubFilter{ProjectID: f.project.ID})
	defer sub.Unsub()

	// Attempt 1 commits takeover on hub (2 events), then proxy drops response.
	status, _ := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusBadGateway, status)

	// Attempt 2 recovers BOTH events in order and publishes both locally.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.Len(t, out.Events, 2)
	assert.Equal(t, "issue.assignment_expired", out.Events[0].Type)
	assert.Equal(t, "issue.assigned", out.Events[1].Type)

	var published []string
	for {
		select {
		case msg := <-sub.Ch:
			if msg.Event != nil {
				published = append(published, msg.Event.Type)
			}
		default:
			goto drainedTakeover
		}
	}
drainedTakeover:
	require.Equal(t, []string{"issue.assignment_expired", "issue.assigned"}, published)
}

func TestClaim_TimedAssignmentTransientOfflineDuringRetryPreservesAttempt(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				switch claimCalls.Add(1) {
				case 1:
					bodyBytes, readErr := io.ReadAll(r.Body)
					if readErr == nil {
						fwd := r.Clone(r.Context())
						fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
						fwd.ContentLength = int64(len(bodyBytes))
						fwd.Host = target.Host
						proxy.ServeHTTP(httptest.NewRecorder(), fwd)
					}
					http.Error(w, "Bad Gateway", http.StatusBadGateway)
					return
				case 2:
					// Simulate an intermediate relay temporarily returning 503
					// federation_offline while the caller is retrying a pending
					// claim. The spoke must preserve its saved attempt ID.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"status":503,"error":{"code":"federation_offline","message":"hub temporarily offline","data":{"sent":false}}}`))
					return
				}
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Transient offline retry task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Attempt 1 commits on hub, proxy drops with 502.
	status, _ := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusBadGateway, status)

	// Attempt 2 hits transient 503 federation_offline.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")

	// Attempt 3 still holds the original attempt ID and recovers cleanly.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
}

func TestClaim_TimedAssignmentSingleBudgetExhaustedInPushNeverStartsHubClaim(t *testing.T) {
	var claimCalls atomic.Int32
	var createdEventID atomic.Int64
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				claimCalls.Add(1)
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, store db.Storage) {
		cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, _ config.FederationCredential) error {
			// Acknowledge the target event first so pendingPushMayMaterializeIssue
			// would return false, then exhaust the shared budget and return nil at
			// the deadline boundary. Only the shared claimCtx check can stop
			// hub_claim from starting.
			if err := store.AdvanceFederationPushCursor(ctx, b.ProjectID, createdEventID.Load()); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		}
	})

	issue, createdEvt, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Budget exhausted in push", Author: "tester",
	})
	require.NoError(t, err)
	createdEventID.Store(createdEvt.ID)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "5000")
		elapsed := time.Since(start)

		require.Equal(t, 4*time.Second, elapsed, "shared budget must expire at 4s inside a 5s client budget")
		require.Zero(t, claimCalls.Load(), "hub_claim must not start once push_pending consumed the shared budget")
		assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")
		var env api.ErrorEnvelope
		require.NoError(t, json.Unmarshal(raw, &env))
		assert.Equal(t, "push_pending", env.Error.Data["leg"])
		assert.Equal(t, false, env.Error.Data["sent"])
	})
}

type pauseAfterClaimCommitStore struct {
	db.Storage
	committed chan struct{}
	release   chan struct{}
	paused    atomic.Bool
}

func (s *pauseAfterClaimCommitStore) ClaimOwner(ctx context.Context, params db.ClaimOwnerParams) (db.ClaimResult, error) {
	res, err := s.Storage.ClaimOwner(ctx, params)
	if err == nil && res.Changed && s.paused.CompareAndSwap(false, true) {
		close(s.committed)
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	}
	return res, err
}

func TestClaim_TimedAssignmentConcurrentHubRetriesWaitForRegistration(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	baseStore, err := testfix.OpenSQLite(ctx, filepath.Join(home, "hub.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = baseStore.Close() })

	wrapped := &pauseAfterClaimCommitStore{
		Storage: baseStore,
	}
	hub := daemon.NewServer(daemon.ServerConfig{DB: wrapped})
	t.Cleanup(func() { _ = hub.Close() })

	project, err := baseStore.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	issue, _, err := baseStore.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "Concurrent retry registration task", Author: "tester",
	})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		wrapped.committed = make(chan struct{})
		wrapped.release = make(chan struct{})
		postAttempt := func(attemptID string) (int, []byte) {
			path := issuePathRef(project.ID, issue.ShortID, "actions/claim")
			reqCtx := context.WithValue(t.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, path, strings.NewReader(`{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(api.ClaimAttemptHeader, attemptID)
			rec := httptest.NewRecorder()
			hub.Handler().ServeHTTP(rec, req)
			return rec.Code, rec.Body.Bytes()
		}

		const attemptID = "attempt-concurrent-1"
		type claimOutcome struct {
			status int
			body   []byte
		}
		firstDone := make(chan claimOutcome, 1)
		go func() {
			status, body := postAttempt(attemptID)
			firstDone <- claimOutcome{status: status, body: body}
		}()
		// Wait until Attempt 1 has committed in the DB but has NOT yet returned to
		// register recordCommitted.
		<-wrapped.committed

		// Start overlapping Retry 2 with the same attempt ID and wait until it
		// is durably blocked on the per-(issue, actor) lock before releasing
		// Attempt 1.
		secondDone := make(chan claimOutcome, 1)
		go func() {
			status, body := postAttempt(attemptID)
			secondDone <- claimOutcome{status: status, body: body}
		}()
		synctest.Wait()

		close(wrapped.release)
		first := <-firstDone
		second := <-secondDone
		require.Equal(t, http.StatusOK, first.status, string(first.body))
		require.Equal(t, http.StatusOK, second.status, string(second.body))

		var firstBody, secondBody api.ClaimResponseBody
		require.NoError(t, json.Unmarshal(first.body, &firstBody))
		require.NoError(t, json.Unmarshal(second.body, &secondBody))
		assert.True(t, firstBody.Changed)
		assert.False(t, secondBody.Changed)

		// A competing different attempt ID must still conflict with 409.
		status, raw := postAttempt("attempt-different-2")
		assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
	})
}

func TestClaim_TimedAssignmentPostCommit404AnnotatesPendingAndDownstreamRecovers(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				// Simulate an intermediate relay returning 404 not_found with
				// sent=true, pending=true because the root hub committed a
				// moved issue whose destination is not yet joined on the relay.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":404,"error":{"code":"not_found","message":"resource not found","data":{"sent":true,"pending":true}}}`))
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Post-commit 404 task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Attempt 1 receives the relay's post-commit 404 with sent=true, pending=true.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusNotFound, "not_found")

	// Attempt 2 retains the saved attempt ID and recovers cleanly instead of
	// returning 409 already_claimed.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
}

func TestClaim_TimedAssignmentOverlappingOutgoingClaimsSerializeAttemptID(t *testing.T) {
	var claimCalls atomic.Int32
	firstClaimEntered := make(chan struct{})
	firstClaimRelease := make(chan struct{})

	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				close(firstClaimEntered)
				<-firstClaimRelease
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Overlapping outgoing claims task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	type claimOutcome struct {
		status int
		body   []byte
	}
	firstDone := make(chan claimOutcome, 1)
	go func() {
		status, body := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		firstDone <- claimOutcome{status: status, body: body}
	}()
	<-firstClaimEntered

	// Launch a second overlapping --if-unowned --ttl claim with a short budget
	// while Attempt 1 is still blocked in flight. lockForward must serialize it
	// behind Attempt 1 so it times out without being sent (claimCalls stays 1)
	// instead of issuing a competing second upstream claim.
	status2, raw2 := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "400")
	assertAPIError(t, status2, raw2, http.StatusServiceUnavailable, "federation_offline")
	var env2 api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw2, &env2))
	assert.Equal(t, false, env2.Error.Data["sent"])
	require.EqualValues(t, 1, claimCalls.Load(), "overlapping claim must wait on lockForward instead of sending a second upstream claim")

	// Release Attempt 1 so it finishes committing on the hub and gets 502,
	// recording its pending attempt ID.
	close(firstClaimRelease)
	first := <-firstDone
	require.Equal(t, http.StatusBadGateway, first.status)

	// Retrying now recovers Attempt 1's committed claim cleanly.
	status3, raw3 := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status3, string(raw3))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw3, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)

	// After recovery delivered, a fresh --if-unowned claim must still conflict.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
}

func setupMovedDestinationProject(t *testing.T, f *spokeBudgetFixture) (db.Project, db.Project) {
	t.Helper()
	ctx := t.Context()
	hubDest, err := f.hub.DB.CreateProject(ctx, "moved-destination")
	require.NoError(t, err)
	_, err = f.hub.DB.EnableProjectFederation(ctx, hubDest.ID, "tester")
	require.NoError(t, err)

	// Upgrade the spoke's enrollment to a global grant covering source and
	// destination projects so cross-project claim authorization and pull succeed.
	grant, err := f.hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            f.spokeDB.InstanceUID() + "-global-move-token",
		SpokeInstanceUID: f.spokeDB.InstanceUID(),
		Capabilities:     "claim,push,pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	sourceCred := config.FederationCredential{
		HubURL:       f.binding.HubURL,
		HubProjectID: f.hubProject.ID,
		Token:        grant.Token,
		Capabilities: "claim,push,pull",
	}
	require.NoError(t, config.WriteFederationCredential(f.project.UID, sourceCred))
	f.credential = sourceCred

	localDest, err := f.spokeDB.CreateProjectWithUID(ctx, hubDest.Name, hubDest.UID)
	require.NoError(t, err)
	_, err = f.spokeDB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            localDest.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               f.binding.HubURL,
		HubProjectID:         hubDest.ID,
		HubProjectUID:        hubDest.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
		PushEnabled:          true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(localDest.UID, config.FederationCredential{
		HubURL:       f.binding.HubURL,
		HubProjectID: hubDest.ID,
		Token:        grant.Token,
		Capabilities: "claim,push,pull",
	}))
	return hubDest, localDest
}

func TestClaim_TimedAssignmentPostCommitMoveSyncFailureRetainsAttemptAndRecovers(t *testing.T) {
	var pullCalls atomic.Int32
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, store db.Storage) {
		cfg.FederationPullOnce = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
			if pullCalls.Add(1) == 1 {
				return errors.New("transient destination pull failure")
			}
			return federation.SyncFederationPullOnlyOnce(ctx, store, binding, cred, config.DefaultFederationCredentialStore())
		}
	})
	hubDest, localDest := setupMovedDestinationProject(t, f)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Move sync failure task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Move the issue on the hub while the spoke still holds it in source.
	hubIssue, err := f.hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = f.hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: hubIssue.ID, FromProjectID: f.hubProject.ID, ToProjectID: hubDest.ID,
		IfMatchRev: hubIssue.Revision, Actor: "tester",
	})
	require.NoError(t, err)

	// Attempt 1 commits on the hub, then fails in syncForwardedAssignmentDestination
	// with a non-timeout 502 federation_pull_failed.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusBadGateway, "federation_pull_failed")
	require.EqualValues(t, 1, pullCalls.Load())

	// Attempt 2 MUST retain the pending attempt ID and recover cleanly instead
	// of returning 409 already_claimed.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	assert.Equal(t, hubDest.UID, out.Issue.ProjectUID)

	localAfter, err := f.spokeDB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, localDest.ID, localAfter.ProjectID)
	require.NotNil(t, localAfter.Owner)
	assert.Equal(t, "tester", *localAfter.Owner)

	// Once delivered, pending attempt state is cleared so another --if-unowned
	// claim conflicts as expected.
	status, raw = f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
}

func TestClaim_TimedAssignmentHubReplayAfterCrossProjectMoveSucceeds(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, store db.Storage) {
		cfg.FederationPullOnce = func(ctx context.Context, binding db.FederationBinding, cred config.FederationCredential) error {
			return federation.SyncFederationPullOnlyOnce(ctx, store, binding, cred, config.DefaultFederationCredentialStore())
		}
	})
	hubDest, localDest := setupMovedDestinationProject(t, f)

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Replay after move task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Attempt 1 commits on the hub in source project, then proxy drops the response.
	status, _ := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusBadGateway, status)

	// Move the claimed issue on the hub from source to destination before Attempt 2.
	hubIssue, err := f.hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, hubIssue.Owner)
	require.Equal(t, "tester", *hubIssue.Owner)
	_, err = f.hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: hubIssue.ID, FromProjectID: f.hubProject.ID, ToProjectID: hubDest.ID,
		IfMatchRev: hubIssue.Revision, Actor: "tester",
	})
	require.NoError(t, err)

	// Attempt 2 retries against the hub; replay must succeed with 200 OK instead
	// of failing with 500 looking up the original event in the new project.
	status, raw := f.postClaim(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	assert.Equal(t, hubDest.UID, out.Issue.ProjectUID)

	localAfter, err := f.spokeDB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, localDest.ID, localAfter.ProjectID)
	require.NotNil(t, localAfter.Owner)
	assert.Equal(t, "tester", *localAfter.Owner)
}

func TestClaim_TimedAssignmentRelayNamespacesAttemptsPerDownstreamSpoke(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, _ db.Storage) {
		// Require auth on the relay so enrollment tokens cannot silently fall
		// back to keyless local principal resolution.
		cfg.Auth.Token = "relay-admin-test-token"
	})

	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Relay shared actor task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))

	// Configure f.spoke as a downstream-serving relay and enroll two downstream
	// spokes that share actor "tester".
	configureClaimRelayBinding(t, f.spokeDB, f.project, f.hub.DB.InstanceUID(), "tester", "tester")
	//nolint:gosec // G101: synthetic fixture credential for isolated relay test.
	parent, _, err := f.spokeDB.CreateAPIToken(ctx, db.CreateAPITokenParams{
		PlaintextToken: "relay-claim-parent-test-token",
		Actor:          "tester",
		AdminActor:     "operator",
	})
	require.NoError(t, err)
	//nolint:gosec // G101: synthetic fixture credential for isolated relay test.
	spokeA, err := f.spokeDB.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID:        f.project.ID,
		ParentTokenID:    parent.ID,
		SpokeInstanceUID: ulid.Make().String(),
		ProtocolVersion:  db.RelayProtocolVersion,
		Token:            "downstream-spoke-a-token",
	})
	require.NoError(t, err)
	//nolint:gosec // G101: synthetic fixture credential for isolated relay test.
	spokeB, err := f.spokeDB.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{
		ProjectID:        f.project.ID,
		ParentTokenID:    parent.ID,
		SpokeInstanceUID: ulid.Make().String(),
		ProtocolVersion:  db.RelayProtocolVersion,
		Token:            "downstream-spoke-b-token",
	})
	require.NoError(t, err)

	// Spoke A sends a claim with an explicit attempt ID; hub commits it, then the
	// upstream proxy drops the response with 502.
	status, _ := f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{
		"Authorization":        "Bearer " + spokeA.Token,
		api.ClaimAttemptHeader: "attempt-from-spoke-a",
	})
	require.Equal(t, http.StatusBadGateway, status)

	// Spoke B (same actor "tester") tries with the exact same raw attempt ID AND
	// without an attempt header: both MUST conflict with 409 already_claimed.
	status, raw := f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{
		"Authorization":        "Bearer " + spokeB.Token,
		api.ClaimAttemptHeader: "attempt-from-spoke-a",
	})
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")

	status, raw = f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{
		"Authorization": "Bearer " + spokeB.Token,
	})
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")

	// Spoke A retries with its own attempt ID and recovers cleanly.
	status, raw = f.postClaimWithHeaders(ctx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{
		"Authorization":        "Bearer " + spokeA.Token,
		api.ClaimAttemptHeader: "attempt-from-spoke-a",
	})
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
}

func TestClaim_TimedAssignmentHubTimeoutReturnsPendingAndSafeIfUnownedRetryRecovers(t *testing.T) {
	var claimCalls atomic.Int32
	firstClaimEntered := make(chan struct{})
	firstClaimProceed := make(chan struct{})
	firstClaimDone := make(chan error, 1)

	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				if claimCalls.Add(1) == 1 {
					bodyBytes, readErr := io.ReadAll(r.Body)
					close(firstClaimEntered)
					<-firstClaimProceed
					if readErr != nil {
						firstClaimDone <- readErr
						return
					}
					fwd := r.Clone(context.WithoutCancel(r.Context()))
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
					firstClaimDone <- nil
					return
				}
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Pending claim task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(t.Context(), f.binding, f.credential))

	// Attempt 1 times out in hub_claim after the request is written.
	status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "500")
	<-firstClaimEntered
	assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

	var env api.ErrorEnvelope
	require.NoError(t, json.Unmarshal(raw, &env))
	assert.Contains(t, env.Error.Message, "confirm timed claim")
	assert.Contains(t, env.Error.Message, "spoke-project")
	assert.Equal(t, "hub_claim", env.Error.Data["leg"])
	assert.Equal(t, true, env.Error.Data["sent"])
	assert.Equal(t, true, env.Error.Data["pending"])

	logText := f.logs.String()
	assert.Contains(t, logText, "handler=claimIssue")
	assert.Contains(t, logText, "leg=hub_claim")
	assert.Contains(t, logText, "sent=true")

	// Let Attempt 1 finish committing on the hub.
	close(firstClaimProceed)
	require.NoError(t, <-firstClaimDone)
	hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, hubIssue.Owner)
	require.Equal(t, "tester", *hubIssue.Owner)

	// Attempt 2 recovers the exact committed attempt in one round-trip with
	// Changed=false (no spurious extra renewal event).
	status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	require.EqualValues(t, 2, claimCalls.Load(), "attempt-ID replay must succeed in one hub round-trip")
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	assert.False(t, out.Changed)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
	require.NotNil(t, out.Issue.AssignmentExpiresOn)

	localIssue, err := f.spokeDB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NotNil(t, localIssue.Owner)
	assert.Equal(t, "tester", *localIssue.Owner)
	require.NotNil(t, localIssue.AssignmentExpiresOn)

	// Attempt 3: once delivered, the spoke clears its pending attempt ID, so a
	// later --if-unowned claim by the same actor MUST still conflict.
	status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
}

func TestClaim_TimedAssignmentGateway502AfterHubCommitRecoversOnRetry(t *testing.T) {
	var claimCalls atomic.Int32
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
				bodyBytes, readErr := io.ReadAll(r.Body)
				if readErr == nil {
					fwd := r.Clone(r.Context())
					fwd.Body = io.NopCloser(bytes.NewReader(bodyBytes))
					fwd.ContentLength = int64(len(bodyBytes))
					fwd.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), fwd)
				}
				// Reverse proxy returns a plain 502 after the hub already committed.
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)

	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Proxy 502 claim task", Author: "tester",
	})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(t.Context(), f.binding, f.credential))

	status, _ := f.postClaimWithHeaders(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{"X-Kata-Teammate": "worker-1"})
	require.Equal(t, http.StatusBadGateway, status)

	// Retrying --if-unowned --ttl recovers the committed claim cleanly.
	status, raw := f.postClaimWithHeaders(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, map[string]string{"X-Kata-Teammate": "worker-2"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Event)
	assert.Contains(t, out.Event.Payload, `"attributed_teammate":"worker-1"`)
	require.NotNil(t, out.Issue.Owner)
	assert.Equal(t, "tester", *out.Issue.Owner)
}

func TestClaim_TimedAssignmentIfUnownedRetryRejectsCompetingSessions(t *testing.T) {
	t.Run("same-actor-different-session-won-during-timeout", func(t *testing.T) {
		var claimCalls atomic.Int32
		stop := make(chan struct{})
		f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-stop:
					}
					return
				}
				r.Host = target.Host
				proxy.ServeHTTP(w, r)
			}
		}, nil)
		t.Cleanup(func() { close(stop) })

		issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.project.ID, Title: "Same actor competing session", Author: "tester",
		})
		require.NoError(t, err)
		require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(t.Context(), f.binding, f.credential))

		// Attempt 1 from spoke S1 times out and never commits on the hub.
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "500")
		assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

		// Another session with the SAME actor "tester" claims the issue on the hub
		// (different instance / different attempt ID).
		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		otherClaim, err := f.hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
			IssueID: hubIssue.ID, Actor: "tester", TTL: 2 * time.Hour, Now: time.Now().UTC(),
		})
		require.NoError(t, err)
		require.NotNil(t, otherClaim.Issue.AssignmentExpiresOn)

		// Retrying on spoke S1 MUST fail with 409 already_claimed and MUST NOT
		// take over the other session's claim.
		status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
		hubAfter, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, otherClaim.Issue.Revision, hubAfter.Revision)
	})

	t.Run("other-actor-won-during-timeout", func(t *testing.T) {
		var claimCalls atomic.Int32
		stop := make(chan struct{})
		f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 1 {
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-stop:
					}
					return
				}
				r.Host = target.Host
				proxy.ServeHTTP(w, r)
			}
		}, nil)
		t.Cleanup(func() { close(stop) })

		issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.project.ID, Title: "Contested task", Author: "tester",
		})
		require.NoError(t, err)
		require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(t.Context(), f.binding, f.credential))

		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "500")
		assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = f.hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
			IssueID: hubIssue.ID, Actor: "bob", TTL: time.Hour, Now: time.Now().UTC(),
		})
		require.NoError(t, err)

		status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
		assert.Contains(t, string(raw), `"current_owner":"bob"`)
		hubAfter, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.NotNil(t, hubAfter.Owner)
		assert.Equal(t, "bob", *hubAfter.Owner)
	})

	t.Run("preexisting-same-actor-claim-still-conflicts", func(t *testing.T) {
		var claimCalls atomic.Int32
		stop := make(chan struct{})
		f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/actions/claim") && claimCalls.Add(1) == 2 {
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-stop:
					}
					return
				}
				r.Host = target.Host
				proxy.ServeHTTP(w, r)
			}
		}, nil)
		t.Cleanup(func() { close(stop) })

		issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.project.ID, Title: "Already owned task", Author: "tester",
		})
		require.NoError(t, err)
		require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(t.Context(), f.binding, f.credential))

		// First claim succeeds with attempt A1.
		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		require.Equal(t, http.StatusOK, status, string(raw))

		// Second claim generates fresh attempt A2 and times out.
		status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "500")
		assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)

		// Retrying attempt A2 MUST conflict because the hub holds attempt A1, not A2.
		status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
	})

	t.Run("timeout-during-push-does-not-bypass-if-unowned", func(t *testing.T) {
		var blockPush atomic.Bool
		blockPush.Store(true)
		var realPush func(context.Context, db.FederationBinding, config.FederationCredential) error
		f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, store db.Storage) {
			realPush = federation.DirectSpokePushPending(store, cfg.Publish().Events)
			cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
				if blockPush.Load() {
					<-ctx.Done()
					return ctx.Err()
				}
				return realPush(ctx, b, c)
			}
		})

		issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
			ProjectID: f.project.ID, Title: "Not sent task", Author: "tester",
		})
		require.NoError(t, err)

		status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "500")
		assertAPIError(t, status, raw, http.StatusServiceUnavailable, "federation_offline")

		blockPush.Store(false)
		require.NoError(t, realPush(t.Context(), f.binding, f.credential))
		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, err = f.hub.DB.ClaimOwner(t.Context(), db.ClaimOwnerParams{
			IssueID: hubIssue.ID, Actor: "tester", TTL: time.Hour, Now: time.Now().UTC(),
		})
		require.NoError(t, err)

		status, raw = f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
		assertAPIError(t, status, raw, http.StatusConflict, "already_claimed")
	})
}

func TestRequestBudgetMiddlewareLogsCanceledTrackedClaim(t *testing.T) {
	logs := &syncBuffer{}
	f := newSpokeBudgetFixture(t, nil, func(cfg *daemon.ServerConfig, _ db.Storage) {
		cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		cfg.FederationPushPending = func(ctx context.Context, _ db.FederationBinding, _ config.FederationCredential) error {
			<-ctx.Done()
			return ctx.Err()
		}
	})
	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Canceled tracked claim", Author: "tester",
	})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		reqCtx, cancel := context.WithCancel(t.Context())
		go func() {
			timer := time.NewTimer(100 * time.Millisecond)
			defer timer.Stop()
			<-timer.C
			cancel()
		}()

		_, _ = f.postClaim(reqCtx, issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "5000")
		logText := logs.String()
		assert.Contains(t, logText, "request canceled before response")
		assert.Contains(t, logText, "handler=claimIssue")
		assert.Contains(t, logText, "leg=push_pending")
		assert.Contains(t, logText, "project=spoke-project")
		assert.Contains(t, logText, "client_budget=5s")
	})
}

func TestClaimTimedRetryReusesAttemptAcrossTeammates(t *testing.T) {
	var attempts []string
	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				attempts = append(attempts, r.Header.Get(api.ClaimAttemptHeader))
				if len(attempts) == 1 {
					r.Host = target.Host
					proxy.ServeHTTP(httptest.NewRecorder(), r)
					http.Error(w, "Bad Gateway", http.StatusBadGateway)
					return
				}
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, nil)
	ctx := t.Context()
	issue, _, err := f.spokeDB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.project.ID, Title: "Separate teammate attempts", Author: "tester"})
	require.NoError(t, err)
	require.NoError(t, federation.DirectSpokePushPending(f.spokeDB, nil)(ctx, f.binding, f.credential))
	body := `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`
	status, _ := f.postClaimWithHeaders(ctx, issue.ShortID, body, map[string]string{"X-Kata-Teammate": "worker-1"})
	require.Equal(t, http.StatusBadGateway, status)
	status, raw := f.postClaimWithHeaders(ctx, issue.ShortID, body, map[string]string{"X-Kata-Teammate": "worker-2"})
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Len(t, attempts, 2)
	require.NotEmpty(t, attempts[0])
	require.Equal(t, attempts[0], attempts[1])
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
	require.NotNil(t, out.Event)
	require.Contains(t, out.Event.Payload, `"attributed_teammate":"worker-1"`)
}
