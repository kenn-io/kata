package attachmentapi_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/docbank/docbanktest"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

type rejectingDocbankFence struct{}

func (rejectingDocbankFence) AuthorizeFederation(context.Context, httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
	return httpd.HostFederationAccessDecision{TransactionFence: func(context.Context, db.Transaction) error { return httpd.ErrHostAccessDenied }}, nil
}

func TestFederatedDocbankContentRejectsRelayLocalOrigin(t *testing.T) {
	vault := docbanktest.New(t)
	version := uuid.MustParse(daemontest.LinkVersion)
	vault.Seed("/kata/relay-local.pdf", docbank.Node{ID: 42, Name: "relay-local.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("relay-local bytes")})
	credentials := daemontest.NewReplicaCredentialStore()
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
		cfg.DocbankFolder = "/kata"
		cfg.FederationCredentials = credentials
	})
	project, _ := daemontest.SeedProjectAndIssue(t, env)
	rootUID, err := uid.New()
	require.NoError(t, err)
	bindingUID, err := uid.New()
	require.NoError(t, err)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"version":1,"project_uid":%q,"origin":%q}`, project.UID, rootUID); err != nil {
			t.Errorf("write upstream capabilities: %v", err)
		}
	}))
	t.Cleanup(upstream.Close)
	_, err = env.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: upstream.URL,
		HubProjectID: 42, HubProjectUID: project.UID, Enabled: true, PushEnabled: true,
		Actor: "upstream-member", AllowInsecure: true,
	})
	require.NoError(t, err)
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, env.DB.PinRootAuthority(t.Context(), db.RootKeyPin{
		ProjectUID: project.UID, AuthorityUID: rootUID, KeyID: db.RootPublicKeyID(public), PublicKey: public,
	}))
	_, err = env.DB.SetRelayBindingConfig(t.Context(), project.ID, db.RelayBindingConfig{
		ProtocolVersion: db.RelayProtocolVersion, BindingUID: bindingUID,
		UpstreamInstanceUID: rootUID, AuthorityUID: rootUID,
		HubPath: []string{rootUID, env.DB.InstanceUID()}, LocalActor: "tester",
		ServeDownstream: true, ResetEpoch: 1,
	})
	require.NoError(t, err)
	require.NoError(t, credentials.StoreFederationCredential(t.Context(), project.UID, config.FederationCredential{
		HubURL: upstream.URL, HubProjectID: 42, Token: "upstream-docbank-test-token",
		Actor: "upstream-member", Capabilities: "pull,push", AllowInsecure: true,
	}))
	//nolint:gosec // G101: synthetic fixture credential for this isolated daemon test.
	parent, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "relay-docbank-parent-test-token", Actor: "tester", AdminActor: "operator",
	})
	require.NoError(t, err)
	downstreamUID, err := uid.New()
	require.NoError(t, err)
	//nolint:gosec // G101: synthetic fixture credential for this isolated daemon test.
	grant, err := env.DB.CreateRelayEnrollment(t.Context(), db.CreateRelayEnrollmentParams{
		ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: downstreamUID,
		ProtocolVersion: db.RelayProtocolVersion, Token: "relay-docbank-content-test-token",
	})
	require.NoError(t, err)

	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/federation/docbank/versions/%s/content?project_uid=%s&origin=%s",
		env.URL, project.ID, version, project.UID, env.DB.InstanceUID())
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+grant.Token)
	request.Header.Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
	response, err := env.HTTP.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, response.StatusCode, string(body))
	require.Zero(t, upstreamCalls.Load(), "the pinned authority rejects a different origin")
	require.Empty(t, vault.Requests(), "a downstream request cannot select the relay-local vault")
}

func TestDocbankOriginServiceRejectsBeforeIO(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wrongOrigin bool
		access      httpd.HostFederationAccessController
	}{
		{name: "host fence"},
		{name: "wrong origin", wrongOrigin: true},
		{name: "finalization failure", access: unavailableDocbankFinalization{}},
	} {
		for _, operation := range []string{"uploads", "links"} {
			t.Run(tc.name+"/"+operation, func(t *testing.T) {
				if tc.access != nil {
					testDocbankServiceDenial(t, operation, tc.wrongOrigin, tc.access)
				} else {
					testDocbankServiceDenial(t, operation, tc.wrongOrigin)
				}
			})
		}
	}
}

func testDocbankServiceDenial(t *testing.T, operation string, wrongOrigin bool, access ...httpd.HostFederationAccessController) {
	t.Helper()
	vault := docbanktest.New(t)
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
		cfg.DocbankFolder = "/kata"
		if !wrongOrigin {
			cfg.HostFederationAccess = rejectingDocbankFence{}
			if len(access) != 0 {
				cfg.HostFederationAccess = access[0]
			}
		}
	})
	project, issue := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.EnableProjectFederation(t.Context(), project.ID, "operator")
	require.NoError(t, err)
	grant, err := env.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{ProjectID: &project.ID, SpokeInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Token: "service-fixture-token", Capabilities: "pull,push", Actor: "operator"})
	require.NoError(t, err)
	version := uuid.MustParse(daemontest.LinkVersion)
	vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})
	origin := env.DB.InstanceUID()
	want := http.StatusForbidden
	if len(access) != 0 {
		want = http.StatusServiceUnavailable
	}
	if wrongOrigin {
		origin, err = uid.New()
		require.NoError(t, err)
		want = http.StatusConflict
	}
	query := url.Values{"project_uid": {project.UID}, "origin": {origin}, "name": {"file.pdf"}}
	body, mediaType := "fixture", "application/octet-stream"
	if operation == "links" {
		body, mediaType = `{"path":"/kata/file.pdf"}`, "application/json"
	}
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/federation/docbank/issues/%s/%s?%s", env.URL, project.ID, issue.UID, operation, query.Encode())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+grant.Token)
	req.Header.Set("Content-Type", mediaType)
	resp, err := env.HTTP.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, string(raw))
	require.Empty(t, vault.Requests(), "denied authority or wrong origin must stop before Docbank I/O")
}

// Failed host recording must remain unavailable, even when the original
// transaction also denied authority. It is not a completed denial decision.
type unavailableDocbankFinalization struct{}

func (unavailableDocbankFinalization) AuthorizeFederation(context.Context, httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
	return httpd.HostFederationAccessDecision{TransactionFence: func(context.Context, db.Transaction) error {
		return db.AfterTransactionRollback(httpd.ErrHostAccessDenied, func(context.Context) error { return errors.New("fixture recording unavailable") })
	}}, nil
}

type perProjectDocbankHost struct {
	mu          sync.Mutex
	denyAuth    map[string]bool
	denyFence   map[string]bool
	checkedUIDs []string
	fenceUIDs   []string
	requests    []httpd.HostFederationAccessRequest
}

func (h *perProjectDocbankHost) AuthorizeFederation(_ context.Context, req httpd.HostFederationAccessRequest) (httpd.HostFederationAccessDecision, error) {
	h.mu.Lock()
	h.checkedUIDs = append(h.checkedUIDs, req.Project.UID)
	h.requests = append(h.requests, req)
	denied := h.denyAuth[req.Project.UID]
	h.mu.Unlock()
	if denied {
		return httpd.HostFederationAccessDecision{}, httpd.ErrHostAccessDenied
	}
	projectUID := req.Project.UID
	return httpd.HostFederationAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error {
			h.mu.Lock()
			h.fenceUIDs = append(h.fenceUIDs, projectUID)
			fenceDenied := h.denyFence[projectUID]
			h.mu.Unlock()
			if fenceDenied {
				return httpd.ErrHostAccessDenied
			}
			return nil
		},
	}, nil
}

func (h *perProjectDocbankHost) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checkedUIDs = nil
	h.fenceUIDs = nil
	h.requests = nil
}

func (h *perProjectDocbankHost) setDenied(uid string, auth, fence bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.denyAuth == nil {
		h.denyAuth = make(map[string]bool)
	}
	if h.denyFence == nil {
		h.denyFence = make(map[string]bool)
	}
	h.denyAuth[uid] = auth
	h.denyFence[uid] = fence
}

func (h *perProjectDocbankHost) snapshot() ([]string, []string, []httpd.HostFederationAccessRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.checkedUIDs...),
		append([]string(nil), h.fenceUIDs...),
		append([]httpd.HostFederationAccessRequest(nil), h.requests...)
}

func TestFederatedDocbankLinkRequiresHostApprovalForAllProjects(t *testing.T) {
	ctx := t.Context()
	vault := docbanktest.New(t)
	version := uuid.MustParse(daemontest.LinkVersion)
	vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})

	host := &perProjectDocbankHost{}
	env := testenv.New(t, func(cfg *httpd.Config) {
		cfg.Docbank = docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil })
		cfg.DocbankFolder = "/kata"
		cfg.HostFederationAccess = host
	})

	openProj, issue := daemontest.SeedProjectAndIssue(t, env)
	otherProj, err := env.DB.CreateProject(ctx, "other-host-guarded")
	require.NoError(t, err)
	archivedProj, err := env.DB.CreateProject(ctx, "archived-host-guarded")
	require.NoError(t, err)
	_, _, err = env.DB.RemoveProject(ctx, db.RemoveProjectParams{ProjectID: archivedProj.ID, Actor: "operator", Force: true})
	require.NoError(t, err)

	_, err = env.DB.EnableProjectFederation(ctx, openProj.ID, "operator")
	require.NoError(t, err)
	//nolint:gosec // G101: synthetic fixture credential for isolated test.
	grant, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		ProjectID: &openProj.ID, SpokeInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Token: "host-all-projects-token", Capabilities: "pull,push", Actor: "operator",
	})
	require.NoError(t, err)

	query := url.Values{"project_uid": {openProj.UID}, "origin": {env.DB.InstanceUID()}}
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/federation/docbank/issues/%s/links?%s",
		env.URL, openProj.ID, issue.UID, query.Encode())

	doLink := func() (int, []byte) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"path":"/kata/file.pdf"}`))
		require.NoError(t, reqErr)
		req.Header.Set("Authorization", "Bearer "+grant.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := env.HTTP.Do(req)
		require.NoError(t, doErr)
		defer func() { _ = resp.Body.Close() }()
		raw, readErr := io.ReadAll(resp.Body)
		require.NoError(t, readErr)
		return resp.StatusCode, raw
	}

	// Host allows openProj, denies otherProj in AuthorizeFederation: must refuse before Docbank I/O.
	host.setDenied(otherProj.UID, true, false)
	code, raw := doLink()
	daemontest.AssertAPIError(t, code, raw, http.StatusForbidden, "auth_invalid")
	require.Empty(t, vault.Requests(), "host denial on another project must stop before Docbank I/O")

	// Host allows AuthorizeFederation for otherProj, denies in its TransactionFence: must also refuse before Docbank I/O.
	host.setDenied(otherProj.UID, false, true)
	code, raw = doLink()
	daemontest.AssertAPIError(t, code, raw, http.StatusForbidden, "auth_invalid")
	require.Empty(t, vault.Requests(), "host fence denial on another project must stop before Docbank I/O")

	// Host denies archived project: must refuse before Docbank I/O.
	host.setDenied(otherProj.UID, false, false)
	host.setDenied(archivedProj.UID, true, false)
	code, raw = doLink()
	daemontest.AssertAPIError(t, code, raw, http.StatusForbidden, "auth_invalid")
	require.Empty(t, vault.Requests(), "host denial on an archived project must stop before Docbank I/O")

	// Host approves every project (active and archived): link succeeds and every project was checked and fenced.
	host.setDenied(archivedProj.UID, false, false)
	host.reset()
	code, raw = doLink()
	require.Equal(t, http.StatusOK, code, string(raw))
	checked, fenced, reqs := host.snapshot()
	require.Contains(t, checked, openProj.UID)
	require.Contains(t, checked, otherProj.UID)
	require.Contains(t, checked, archivedProj.UID)
	require.Contains(t, fenced, openProj.UID)
	require.Contains(t, fenced, otherProj.UID)
	require.Contains(t, fenced, archivedProj.UID)
	for _, r := range reqs {
		require.Equal(t, openProj.UID, r.EnrollmentProjectUID)
		require.Equal(t, "push", r.Capability)
		require.Equal(t, "linkFederatedDocbank", r.Operation.ID)
		require.True(t, r.Operation.Mutation)
	}

	// Concurrent revocation of another project's host fence during Docbank lookup
	// must be caught inside the final transaction.
	runPausedLink := func(duringLookup func()) (int, []byte) {
		lookupStarted := make(chan struct{})
		release := make(chan struct{})
		var startedOnce, releaseOnce sync.Once
		vault.BeforeResponse = func(method, path string) {
			if method == http.MethodGet && path == "/api/v1/path" {
				startedOnce.Do(func() { close(lookupStarted) })
				<-release
			}
		}
		defer func() {
			releaseOnce.Do(func() { close(release) })
			vault.BeforeResponse = nil
		}()

		type result struct {
			status int
			body   []byte
			err    error
		}
		done := make(chan result, 1)
		go func() {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"path":"/kata/file.pdf"}`))
			if reqErr != nil {
				done <- result{err: reqErr}
				return
			}
			req.Header.Set("Authorization", "Bearer "+grant.Token)
			req.Header.Set("Content-Type", "application/json")
			resp, doErr := env.HTTP.Do(req)
			if doErr != nil {
				done <- result{err: doErr}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			body, readErr := io.ReadAll(resp.Body)
			done <- result{status: resp.StatusCode, body: body, err: readErr}
		}()

		select {
		case <-lookupStarted:
		case early := <-done:
			t.Fatalf("request finished before Docbank lookup: status=%d body=%s err=%v", early.status, string(early.body), early.err)
		}
		duringLookup()
		releaseOnce.Do(func() { close(release) })
		got := <-done
		require.NoError(t, got.err)
		return got.status, got.body
	}

	code, raw = runPausedLink(func() {
		host.setDenied(otherProj.UID, false, true)
	})
	daemontest.AssertAPIError(t, code, raw, http.StatusForbidden, "auth_invalid")

	// A new project created concurrently during Docbank lookup that the host
	// denies must also be caught inside the final transaction.
	host.setDenied(otherProj.UID, false, false)
	code, raw = runPausedLink(func() {
		created, createErr := env.DB.CreateProject(ctx, "concurrent-host-guarded")
		require.NoError(t, createErr)
		host.setDenied(created.UID, true, false)
	})
	daemontest.AssertAPIError(t, code, raw, http.StatusForbidden, "auth_invalid")
}

type recordingDocbankHostAccess struct {
	mu          sync.Mutex
	requests    []httpd.HostAccessRequest
	allowAll    bool
	fenceDenied bool
	fenceCalls  int
}

func (a *recordingDocbankHostAccess) Authorize(_ context.Context, req httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	allowed := !req.Operation.AllProjects || a.allowAll
	a.mu.Unlock()
	if !allowed {
		return httpd.HostAccessDecision{}, httpd.ErrHostAccessDenied
	}
	return httpd.HostAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error {
			a.mu.Lock()
			a.fenceCalls++
			denied := a.fenceDenied
			a.mu.Unlock()
			if denied {
				return httpd.ErrHostAccessDenied
			}
			return nil
		},
	}, nil
}

func TestFederatedDocbankLinkRequiresHostAccessAllProjects(t *testing.T) {
	ctx := t.Context()
	vault := docbanktest.New(t)
	version := uuid.MustParse(daemontest.LinkVersion)
	vault.Seed("/kata/file.pdf", docbank.Node{ID: 42, Name: "file.pdf", Kind: "file", CurrentVersionID: version}, map[uuid.UUID][]byte{version: []byte("fixture")})

	hostAccess := &recordingDocbankHostAccess{allowAll: false}
	env := testenv.New(t)
	srv := testenv.NewServer(httpd.Config{
		DB:            env.DB,
		Docbank:       docbank.NewClient(vault.Server.URL, func() (string, error) { return "test-key", nil }),
		DocbankFolder: "/kata",
		HostAccess:    hostAccess,
	})
	t.Cleanup(func() { require.NoError(t, srv.Close()) })

	project, issue := daemontest.SeedProjectAndIssue(t, env)
	_, err := env.DB.EnableProjectFederation(ctx, project.ID, "operator")
	require.NoError(t, err)
	//nolint:gosec // G101: synthetic fixture credential for isolated test.
	grant, err := env.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		ProjectID: &project.ID, SpokeInstanceUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Token: "host-access-link-token", Capabilities: "pull,push", Actor: "operator",
	})
	require.NoError(t, err)

	query := url.Values{"project_uid": {project.UID}, "origin": {env.DB.InstanceUID()}}
	path := fmt.Sprintf("/api/v1/projects/%d/federation/docbank/issues/%s/links?%s",
		project.ID, issue.UID, query.Encode())

	serveWithPrincipal := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"path":"/kata/file.pdf"}`))
		req = req.WithContext(httpd.WithPrincipal(req.Context(), httpd.Principal{
			Kind: httpd.PrincipalHost, Subject: "sub-1", Actor: "operator",
		}))
		req.Header.Set("Authorization", "Bearer "+grant.Token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Host only approves single-project scope: linkFederatedDocbank must request AllProjects and be refused before Docbank I/O.
	rec := serveWithPrincipal()
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Empty(t, vault.Requests())
	hostAccess.mu.Lock()
	require.Len(t, hostAccess.requests, 1)
	require.True(t, hostAccess.requests[0].Operation.AllProjects)
	hostAccess.mu.Unlock()

	// Host approves AllProjects: link succeeds and the transaction fence runs in both pre-IO and final transactions.
	hostAccess.mu.Lock()
	hostAccess.allowAll = true
	hostAccess.fenceCalls = 0
	hostAccess.mu.Unlock()
	rec = serveWithPrincipal()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	hostAccess.mu.Lock()
	require.GreaterOrEqual(t, hostAccess.fenceCalls, 2)
	hostAccess.mu.Unlock()
}
