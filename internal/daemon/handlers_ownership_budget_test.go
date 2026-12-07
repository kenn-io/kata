package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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

func (f *spokeBudgetFixture) postClaim(ctx context.Context, shortID, body string, timeoutHeader string) (int, []byte) {
	path := issuePathRef(f.project.ID, shortID, "actions/claim")
	ctx = context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7777})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	if timeoutHeader != "" {
		req.Header.Set(api.RequestTimeoutHeader, timeoutHeader)
	}
	rec := httptest.NewRecorder()
	f.spoke.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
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

func TestClaim_TimedAssignmentSingleBudgetSharedAcrossPushAndHubClaim(t *testing.T) {
	var claimCalls atomic.Int32
	var pushDeadline time.Time
	var realPush func(context.Context, db.FederationBinding, config.FederationCredential) error
	stop := make(chan struct{})

	f := newSpokeBudgetFixture(t, func(target *url.URL, proxy *httputil.ReverseProxy) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/actions/claim") {
				_, _ = io.Copy(io.Discard, r.Body)
				claimCalls.Add(1)
				select {
				case <-r.Context().Done():
				case <-stop:
				}
				return
			}
			r.Host = target.Host
			proxy.ServeHTTP(w, r)
		}
	}, func(cfg *daemon.ServerConfig, store db.Storage) {
		realPush = federation.DirectSpokePushPending(store, cfg.Publish().Events)
		cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			pushDeadline, _ = ctx.Deadline()
			return realPush(ctx, b, c)
		}
	})
	t.Cleanup(func() { close(stop) })

	issue, _, err := f.spokeDB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Shared deadline task", Author: "tester",
	})
	require.NoError(t, err)

	status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "800")
	require.False(t, pushDeadline.IsZero())
	require.EqualValues(t, 1, claimCalls.Load())
	assertAPIError(t, status, raw, http.StatusGatewayTimeout, api.CodeClaimPending)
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

	status, _ := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusBadGateway, status)

	// Retrying --if-unowned --ttl recovers the committed claim cleanly.
	status, raw := f.postClaim(t.Context(), issue.ShortID, `{"actor":"tester","if_unowned":true,"ttl_seconds":7200}`, "")
	require.Equal(t, http.StatusOK, status, string(raw))
	var out api.ClaimResponseBody
	require.NoError(t, json.Unmarshal(raw, &out))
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
