package daemon_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationpublication"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kit/safefileio"
)

type adoptionFixture struct {
	hub     bridgeHubFixture
	store   db.Storage
	project db.Project
	home    string
	local   projectAccessFixture
	signer  db.RootAttributionSigner
}

func newAdoptionFixture(t *testing.T, intercept func(http.ResponseWriter, *http.Request, http.Handler)) adoptionFixture {
	t.Helper()
	home, err := os.MkdirTemp("", "kra-adoption-workflow-*")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(home)) })
	t.Setenv("KATA_HOME", home)
	rootStore := openReplicaServiceStore(t)
	root := newProjectAccessFixture(t, rootStore)
	_, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer := db.RootAttributionSigner{AuthorityUID: rootStore.InstanceUID(), PrivateKey: key}
	server := daemon.NewServer(daemon.ServerConfig{DB: rootStore, RootSigning: daemon.NewRootSigning(signer), Broadcaster: root.broadcaster, Auth: config.AuthConfig{Token: "bootstrap-test-token", RequireTokenIdentity: true}})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	root.server = httptest.NewServer(server.Handler())
	t.Cleanup(root.server.Close)
	f := adoptionFixture{hub: bridgeHubFixture{store: rootStore, root: root}, store: openReplicaServiceStore(t), home: home, signer: signer}
	f.project, _, err = f.store.CreateProjectAndEvent(t.Context(), "shared-replica", "original-author")
	require.NoError(t, err)
	_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Retained source issue", Author: "original-author"})
	require.NoError(t, err)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forward := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, err := http.NewRequestWithContext(r.Context(), r.Method, f.hub.root.server.URL+r.URL.RequestURI(), r.Body) //nolint:gosec // The URL is the fixture's loopback-only httptest server.
			if err != nil {
				t.Error(err)
				return
			}
			req.Header = r.Header.Clone()
			response, err := f.hub.root.server.Client().Do(req) //nolint:gosec // The request targets the fixture's loopback-only httptest server.
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = response.Body.Close() }()
			for key, values := range response.Header {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(response.StatusCode)
			_, _ = io.Copy(w, response.Body)
		})
		if intercept != nil {
			intercept(w, r, forward)
			return
		}
		forward.ServeHTTP(w, r)
	})
	remote := httptest.NewServer(upstream)
	t.Cleanup(remote.Close)
	f.local = newAdoptionLocalDaemon(t, f.store, f.hub.catalog(remote.URL))
	return f
}

func newAdoptionLocalDaemon(t *testing.T, store db.Storage, catalog []config.CatalogDaemonConfig) projectAccessFixture {
	return newAdoptionLocalDaemonUsing(t, store, catalog, config.DefaultFederationCredentialStore())
}

func newAdoptionLocalDaemonUsing(t *testing.T, store db.Storage, catalog []config.CatalogDaemonConfig, credentials config.FederationCredentialStore, configure ...func(*daemon.ServerConfig)) projectAccessFixture {
	t.Helper()
	adoptionCallbacks := federation.NewAdoptionCallbacks(store, credentials)
	cfg := daemon.ServerConfig{DB: store, Auth: config.AuthConfig{Token: "local-owner-test-token"}, FederationCredentials: credentials, FederationCatalog: catalog,
		FederationAdoptionPublish: adoptionCallbacks.Publish,
		FederationAdoptionSync:    adoptionCallbacks.Sync,
	}
	for _, apply := range configure {
		apply(&cfg)
	}
	server := daemon.NewServer(cfg)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	endpoint := httptest.NewServer(server.Handler())
	t.Cleanup(endpoint.Close)
	return projectAccessFixture{store: store, server: endpoint}
}

// Exact attached retries must keep the old operation epoch until authenticated
// reset sync drains and the native finalizer proves the activated credential.
func TestAdoptionAttachedSignedResetRetry(t *testing.T) {
	enrollments := 0
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == "/api/v1/federation/enrollments" {
			enrollments++
		}
		next.ServeHTTP(w, r)
	})
	catalog := f.hub.catalog(f.localOrigin(t))
	credentials := config.DefaultFederationCredentialStore()
	drained := 0
	retain := func(context.Context, db.FederationBinding) error {
		drained++
		return errors.New("injected crash before fence release")
	}
	f.local = newAdoptionLocalDaemonUsing(t, f.store, catalog, credentials, func(cfg *daemon.ServerConfig) {
		cfg.FederationAdoptionSync = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential, pulled func(int64, []db.Event), _ func(context.Context, db.FederationBinding) error) error {
			return federation.SyncFederationOnceWithCallbacks(ctx, f.store, b, c, client.Opts{}, pulled, retain)
		}
	})
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		require.Contains(t, string(raw), `"status":"pending"`)
		if drained > 0 {
			break
		}
	}
	require.Positive(t, drained)
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "attached", op.Phase)
	binding, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	checkpoint, err := f.hub.store.(interface {
		CreateRelayReset(context.Context, string, db.RootAttributionSigner) (db.RelayResetCheckpoint, error)
	}).CreateRelayReset(t.Context(), binding.RelayConfig.BindingUID, f.signer)
	require.NoError(t, err)
	_, err = f.hub.store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(t.Context(), "DELETE FROM events WHERE project_id=?", op.HubProjectID)
	require.NoError(t, err)
	credential, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	for range 4 {
		_ = federation.SyncFederationOnceWithCallbacks(t.Context(), f.store, binding, credential, client.Opts{}, nil, retain)
		binding, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
		require.NoError(t, err)
		if binding.RelayConfig.ResetEpoch == checkpoint.Translation.Authority.Epoch {
			break
		}
	}
	require.Greater(t, binding.RelayConfig.ResetEpoch, op.ResetEpoch)
	retained, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, op, retained, "sync alone cannot advance the operation epoch")
	_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Author: "local-member", Title: "Still fenced after reset"})
	require.ErrorIs(t, err, db.ErrFederationAdoptionPaused)
	before := enrollments
	f.local = newAdoptionLocalDaemon(t, f.store, catalog)
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		if bytes.Contains(raw, []byte(`"status":"connected"`)) {
			break
		}
	}
	_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Equal(t, before, enrollments, "attached reset retry must reuse its activated hop")
}

func adoptionConnect(t *testing.T, f adoptionFixture, preview bool) (int, []byte) {
	t.Helper()
	body := bridgeConnectBody(f.project.Name, preview)
	body["adopt_existing"] = true
	status, _, raw := f.local.request(t, http.MethodPost, "/api/v1/federation/bridges", "", body, bridgeOwnerHeaders)
	return status, raw
}

func TestAdoptionReadsUseCachedClaimStatusWhilePending(t *testing.T) {
	var hubLeaseReads atomic.Int64
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/lease") {
			hubLeaseReads.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: f.project.ID, Title: "Pending adoption read", Author: "local-member",
	})
	require.NoError(t, err)
	f.local = newAdoptionLocalDaemonUsing(t, f.store, f.hub.catalog(f.localOrigin(t)), config.DefaultFederationCredentialStore(), func(cfg *daemon.ServerConfig) {
		cfg.FederationAdoptionSync = func(context.Context, db.FederationBinding, config.FederationCredential, func(int64, []db.Event), func(context.Context, db.FederationBinding) error) error {
			return errors.New("hold adoption sync for read coverage")
		}
	})
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, http.StatusOK, status, string(raw))
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "attached", op.Phase)
	hubLeaseReads.Store(0)

	issuePath := issuePathRef(f.project.ID, issue.ShortID, "")
	status, _, raw = f.local.request(t, http.MethodGet, issuePath, "", nil, bridgeOwnerHeaders)
	assert.Equal(t, http.StatusOK, status, string(raw))
	leasePath := issuePathRef(f.project.ID, issue.ShortID, "lease")
	status, _, raw = f.local.request(t, http.MethodGet, leasePath, "", nil, bridgeOwnerHeaders)
	assert.Equal(t, http.StatusOK, status, string(raw))
	assert.Zero(t, hubLeaseReads.Load(), "pending adoption reads must use the local cached claim state")
}

func TestAdoptionPreflightRequiresSelectedActorProjectAccess(t *testing.T) {
	var publicationRequests atomic.Int64
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/federation/publications" {
			publicationRequests.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	setAdoptionProjectTeamAccess(t, f.store, f.project.UID, "other-member")

	status, raw := adoptionConnect(t, f, true)
	assert.Equal(t, http.StatusNotFound, status, string(raw))
	assert.Equal(t, "not_found", bridgeErrorCode(t, raw))
	assert.Zero(t, publicationRequests.Load(), "preflight must reject the actor before hub publication preview")
	_, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestAdoptionActorAccessIsRecheckedBeforeInstallingPause(t *testing.T) {
	var publicationRequests atomic.Int64
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/federation/publications" {
			publicationRequests.Add(1)
		}
		next.ServeHTTP(w, r)
	})
	teamUID := setAdoptionProjectTeamAccess(t, f.store, f.project.UID, "local-member")
	_, _, err := f.store.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: f.project.UID, Visibility: "all"}, "admin")
	require.NoError(t, err)
	origin := f.localOrigin(t)
	publicationRequests.Store(0)
	probe := &adoptionActorAccessRevoker{
		Storage:                 f.store,
		FederationAdoptionStore: f.store.(db.FederationAdoptionStore),
		teamUID:                 teamUID,
	}
	f.local = newAdoptionLocalDaemonUsing(t, probe, f.hub.catalog(origin), config.DefaultFederationCredentialStore())

	status, raw := adoptionConnect(t, f, false)
	assert.Equal(t, http.StatusNotFound, status, string(raw))
	assert.Equal(t, "not_found", bridgeErrorCode(t, raw))
	assert.True(t, probe.revoked.Load(), "the test revokes access after the precheck")
	assert.Zero(t, publicationRequests.Load(), "a failed transactional check must precede hub publication")
	_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	assert.ErrorIs(t, err, db.ErrNotFound, "a failed transactional check must not pause the source")
	_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
	assert.ErrorIs(t, err, db.ErrNotFound, "a failed transactional check must not publish the hub project")
}

func setAdoptionProjectTeamAccess(t *testing.T, store db.Storage, projectUID, member string) string {
	t.Helper()
	team, _, err := store.CreateTeam(t.Context(), "adoption-team", "admin")
	require.NoError(t, err)
	if member != "" {
		_, err = store.SetTeamMembership(t.Context(), team.UID, member, true, "admin")
		require.NoError(t, err)
	}
	_, _, err = store.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{
		ProjectUID: projectUID,
		Visibility: "teams",
		TeamUIDs:   []string{team.UID},
	}, "admin")
	require.NoError(t, err)
	return team.UID
}

func TestAdoptionAdmissionBeforePause(t *testing.T) {
	for _, tc := range []struct {
		name, field, code string
		value             any
	}{
		{"old hub", "relay_publication_version", "federation_publication_unsupported", 0},
		{"signing required", "federation_signing_required", "hub_signing_required", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if r.URL.Path != "/api/v1/instance" {
					next.ServeHTTP(w, r)
					return
				}
				response := httptest.NewRecorder()
				next.ServeHTTP(response, r)
				var body map[string]any
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				body[tc.field] = tc.value
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
			})
			for _, preview := range []bool{true, false} {
				status, raw := adoptionConnect(t, f, preview)
				require.Equal(t, 409, status, string(raw))
				require.Equal(t, tc.code, bridgeErrorCode(t, raw))
				_, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
				_, err = os.Stat(filepath.Join(f.home, "federation", "adoptions"))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestAdoptionDoesNotFollowCredentialRedirect(t *testing.T) {
	requests := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(target.Close)
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // The target is another test-owned loopback server.
	})
	status, raw := adoptionConnect(t, f, false)
	require.NotEqual(t, 200, status, string(raw))
	require.Zero(t, requests, "selected account credentials must never follow redirects")
	_, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestAdoptionFrozenResume(t *testing.T) {
	for _, remove := range []bool{false, true} {
		t.Run(fmt.Sprintf("published binding missing envelope=%t", remove), func(t *testing.T) {
			var envelopes [][]byte
			var replays []bool
			f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if r.Method == http.MethodPost && r.URL.Path == publicationPath {
					raw, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					r.Body = io.NopCloser(bytes.NewReader(raw))
					var request struct {
						Preflight bool           `json:"preflight"`
						Envelope  jsontext.Value `json:"envelope"`
					}
					require.NoError(t, json.Unmarshal(raw, &request))
					if !request.Preflight {
						envelopes = append(envelopes, bytes.Clone(request.Envelope))
						recorder := httptest.NewRecorder()
						next.ServeHTTP(recorder, r)
						var response api.FederationPublicationBody
						require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
						replays = append(replays, response.Replayed)
						for key, values := range recorder.Header() {
							w.Header()[key] = values
						}
						w.WriteHeader(recorder.Code)
						_, _ = w.Write(recorder.Body.Bytes())
						return
					}
				}
				next.ServeHTTP(w, r)
			})
			initialProjects, err := f.hub.store.ListProjects(t.Context())
			require.NoError(t, err)
			credentials := &adoptionAttachedReadFailure{FederationManagedCredentialStore: config.DefaultFederationCredentialStore()}
			attached := false
			f.local = newAdoptionLocalDaemonUsing(t, f.store, f.hub.catalog(f.localOrigin(t)), credentials, func(cfg *daemon.ServerConfig) {
				sync := cfg.FederationAdoptionSync
				cfg.FederationAdoptionSync = func(ctx context.Context, binding db.FederationBinding, credential config.FederationCredential, pulled func(int64, []db.Event), drained func(context.Context, db.FederationBinding) error) error {
					op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(ctx, f.project.ID)
					require.NoError(t, err)
					require.Equal(t, "attached", op.Phase)
					attached = true
					return sync(ctx, binding, credential, pulled, drained)
				}
			})
			status, raw := adoptionConnect(t, f, false)
			require.GreaterOrEqual(t, status, 500, string(raw))
			op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
			require.NoError(t, err)
			require.Equal(t, "published", op.Phase)
			_, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
			require.NoError(t, err)
			_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Author: "writer", Title: "Paused"})
			require.ErrorIs(t, err, db.ErrFederationAdoptionPaused)
			if remove {
				require.NoError(t, os.Remove(op.EnvelopePath))
				status, raw = adoptionConnect(t, f, false)
				require.Equal(t, 409, status, string(raw))
				require.Equal(t, "federation_adoption_recovery_required", bridgeErrorCode(t, raw))
				_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Author: "writer", Title: "Still paused"})
				require.ErrorIs(t, err, db.ErrFederationAdoptionPaused)
				return
			}
			for range 4 {
				status, raw = adoptionConnect(t, f, false)
				require.Equal(t, 200, status, string(raw))
				if bytes.Contains(raw, []byte(`"status":"connected"`)) {
					break
				}
			}
			_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
			require.ErrorIs(t, err, db.ErrNotFound)
			require.Len(t, envelopes, 2)
			require.Equal(t, envelopes[0], envelopes[1])
			require.Equal(t, []bool{false, true}, replays)
			require.True(t, attached)
			projects, err := f.hub.store.ListProjects(t.Context())
			require.NoError(t, err)
			require.Len(t, projects, len(initialProjects)+1)
		})
	}
	t.Run("preflight", func(t *testing.T) {
		f := newAdoptionFixture(t, nil)
		before, err := f.store.MaxEventID(t.Context())
		require.NoError(t, err)
		status, raw := adoptionConnect(t, f, true)
		require.Equal(t, 200, status, string(raw))
		var body api.FederationBridgeBody
		require.NoError(t, json.Unmarshal(raw, &body))
		require.Equal(t, "ready", body.Status)
		require.Contains(t, string(raw), `"visibility":"all"`)
		require.Contains(t, string(raw), `"issues":1`)
		require.Contains(t, string(raw), "pause")
		_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
		_, err = os.Stat(filepath.Join(f.home, "federation", "adoptions"))
		require.ErrorIs(t, err, os.ErrNotExist)
		after, err := f.store.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Equal(t, before, after)
		_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
		require.ErrorIs(t, err, db.ErrNotFound)
	})
	t.Run("lost response rename and uncertain refusal", func(t *testing.T) {
		var f adoptionFixture
		var envelopes [][]byte
		refuse := false
		f = newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if r.Method == "POST" && r.URL.Path == publicationPath {
				raw, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var request struct {
					Preflight bool           `json:"preflight"`
					Envelope  jsontext.Value `json:"envelope"`
				}
				require.NoError(t, json.Unmarshal(raw, &request))
				if !request.Preflight {
					op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(r.Context(), f.project.ID)
					require.NoError(t, err)
					require.Equal(t, "transmitting", op.Phase)
					saved, err := config.ReadFederationAdoptionEnvelope(f.home, op.OperationUID, op.Digest)
					require.NoError(t, err)
					require.Equal(t, bytes.TrimSpace(saved), bytes.TrimSpace(request.Envelope))
					envelopes = append(envelopes, saved)
					if refuse {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(403)
						_, _ = w.Write([]byte(`{"error":{"code":"token_invalid","message":"refused"}}`))
						return
					}
					if len(envelopes) == 1 {
						recorder := httptest.NewRecorder()
						next.ServeHTTP(recorder, r)
						require.Equal(t, 200, recorder.Code, recorder.Body.String())
						w.WriteHeader(503)
						return
					}
				}
			}
			if r.URL.Path == "/api/v1/projects/resolve" || r.URL.Path == "/api/v1/projects/init" {
				t.Error("known publication must never resolve or create by name")
			}
			next.ServeHTTP(w, r)
		})
		status, raw := adoptionConnect(t, f, false)
		require.GreaterOrEqual(t, status, 500, string(raw))
		op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
		require.NoError(t, err)
		require.Equal(t, "transmitting", op.Phase)
		status, _, raw = f.local.request(t, "GET", "/api/v1/federation/bridges/"+f.project.Name, "", nil, bridgeOwnerHeaders)
		require.Equal(t, 200, status, string(raw))
		require.Contains(t, string(raw), "adoption_pending")
		var pending api.FederationBridgeStatusBody
		require.NoError(t, json.Unmarshal(raw, &pending))
		require.Equal(t, "local-member", pending.LocalAccount)
		changedActor := bridgeConnectBody(f.project.Name, false)
		changedActor["adopt_existing"] = true
		changedActor["actor"] = "other-member"
		status, _, raw = f.local.request(t, http.MethodPost, "/api/v1/federation/bridges", "", changedActor, bridgeOwnerHeaders)
		require.Equal(t, 409, status, string(raw), "an exact retry cannot change the selected local account")
		still, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
		require.NoError(t, err)
		require.Equal(t, op, still)
		status, _, raw = f.local.request(t, "POST", "/api/v1/federation/bridges/"+f.project.Name+"/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
		require.Equal(t, 409, status, string(raw))
		refuse = true
		status, raw = adoptionConnect(t, f, false)
		require.GreaterOrEqual(t, status, 400, string(raw))
		still, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
		require.NoError(t, err)
		require.Equal(t, op, still)
		refuse = false
		published, err := f.hub.store.ProjectByUID(t.Context(), f.project.UID)
		require.NoError(t, err)
		_, err = f.hub.store.RenameProject(t.Context(), published.ID, "renamed-project")
		require.NoError(t, err)
		_, _, err = f.hub.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: published.ID, Title: "Later hub edit", Author: "member"})
		require.NoError(t, err)
		status, raw = adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		var result api.FederationBridgeBody
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Equal(t, published.ID, result.HubProjectID)
		require.Equal(t, f.project.UID, result.HubProjectUID)
		require.NotEmpty(t, envelopes)
		for _, envelope := range envelopes {
			require.Equal(t, envelopes[0], envelope)
		}
		p, err := f.hub.store.ProjectByUID(t.Context(), f.project.UID)
		require.NoError(t, err)
		require.Equal(t, "renamed-project", p.Name)
		_, err = f.hub.store.ProjectByName(t.Context(), f.project.Name)
		require.ErrorIs(t, err, db.ErrNotFound)
		require.NotContains(t, string(raw), f.home)
	})
	for _, scenario := range []struct {
		phase   string
		corrupt bool
	}{{"preparing", false}, {"frozen", false}, {"transmitting", false}, {"frozen", true}, {"transmitting", true}} {
		t.Run(fmt.Sprintf("artifact %s corrupt=%t", scenario.phase, scenario.corrupt), func(t *testing.T) {
			phase := scenario.phase
			f := newAdoptionFixture(t, nil)
			op := db.FederationAdoptionOperation{OperationUID: "01K00000000000000000000005", SourceInstanceUID: f.store.InstanceUID(), ProjectUID: f.project.UID, TargetInstanceUID: f.hub.store.InstanceUID(), TargetOrigin: f.localOrigin(t), CatalogName: "selected-hub", Account: "member", ProjectName: f.project.Name, ProjectID: f.project.ID, Phase: "preparing"}
			native := f.store.(db.FederationAdoptionStore)
			_, err := native.BeginFederationAdoption(t.Context(), op)
			require.NoError(t, err)
			if phase != "preparing" {
				document, err := federationpublication.Capture(t.Context(), f.store, f.project.ID, db.FederationPublication{OperationUID: op.OperationUID, SourceInstanceUID: op.SourceInstanceUID, ProjectUID: op.ProjectUID, TargetInstanceUID: op.TargetInstanceUID, ProjectName: op.ProjectName})
				require.NoError(t, err)
				raw, err := federationpublication.Encode(document)
				require.NoError(t, err)
				path, err := config.WriteFederationAdoptionEnvelope(f.home, op.OperationUID, raw)
				require.NoError(t, err)
				next := op
				next.Phase = "frozen"
				next.Digest = document.Digest
				next.EnvelopePath = path
				require.NoError(t, native.AdvanceFederationAdoption(t.Context(), op, next))
				op = next
				if phase == "transmitting" {
					next.Phase = phase
					require.NoError(t, native.AdvanceFederationAdoption(t.Context(), op, next))
					op = next
				}
				if scenario.corrupt {
					changed := bytes.ReplaceAll(raw, []byte("Retained source issue"), []byte("Tampered source issue"))
					require.NotEqual(t, raw, changed)
					_, err = config.WriteFederationAdoptionEnvelope(f.home, op.OperationUID, changed)
					require.NoError(t, err)
					_, err = config.ReadFederationAdoptionEnvelope(f.home, op.OperationUID, op.Digest)
					require.NoError(t, err, "config checks only the header; daemon must validate the complete codec")
				} else {
					require.NoError(t, os.Remove(path))
				}
			}
			status, raw := adoptionConnect(t, f, false)
			if phase == "transmitting" || scenario.corrupt {
				require.Equal(t, 409, status, string(raw))
				require.Contains(t, string(raw), "recovery")
				still, err := native.FederationAdoption(t.Context(), f.project.ID)
				require.NoError(t, err)
				require.Equal(t, op, still)
				_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
				require.ErrorIs(t, err, db.ErrNotFound)
			} else {
				require.Equal(t, 200, status, string(raw))
			}
		})
	}
}

func (f adoptionFixture) localOrigin(t *testing.T) string {
	t.Helper()
	// Status is intentionally unavailable before an operation; retain the
	// selected origin by observing the local server's read-only preflight.
	status, raw := adoptionConnect(t, f, true)
	require.Equal(t, 200, status, string(raw))
	var body api.FederationBridgeBody
	require.NoError(t, json.Unmarshal(raw, &body))
	return body.HubURL
}

func TestAdoptionDisconnectRecovery(t *testing.T) {
	for _, mode := range []string{"commit_then_404", "commit_then_plain_404", "definite_invalid"} {
		t.Run(mode, func(t *testing.T) {
			f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if r.Method == "POST" && r.URL.Path == publicationPath {
					if strings.HasPrefix(mode, "commit_then_") {
						recorder := httptest.NewRecorder()
						next.ServeHTTP(recorder, r)
						require.Equal(t, 200, recorder.Code, recorder.Body.String())
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(404)
						if mode == "commit_then_404" {
							_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"concealed after commit"}}`))
						} else {
							_, _ = w.Write([]byte("not found"))
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":{"code":"federation_publication_invalid","message":"invalid"}}`))
					return
				}
				next.ServeHTTP(w, r)
			})
			status, raw := adoptionConnect(t, f, false)
			require.GreaterOrEqual(t, status, 400, string(raw))
			if mode == "definite_invalid" {
				require.Contains(t, string(raw), "kata federation bridge disconnect")
			}
			native := f.store.(db.FederationAdoptionStore)
			op, err := native.FederationAdoption(t.Context(), f.project.ID)
			require.NoError(t, err)
			status, _, raw = f.local.request(t, "POST", "/api/v1/federation/bridges/"+f.project.Name+"/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
			if strings.HasPrefix(mode, "commit_then_") {
				require.Equal(t, "transmitting", op.Phase)
				require.Equal(t, 409, status, string(raw))
				_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
				require.NoError(t, err)
				still, err := native.FederationAdoption(t.Context(), f.project.ID)
				require.NoError(t, err)
				require.Equal(t, op, still)
			} else {
				require.Equal(t, "rejected", op.Phase)
				require.Equal(t, 200, status, string(raw))
				_, err = native.FederationAdoption(t.Context(), f.project.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
				_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Writable after definite rejection", Author: "local-member"})
				require.NoError(t, err)
			}
		})
	}
}

func TestAdoptionDisconnectReportsCleanupAfterCancellation(t *testing.T) {
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == publicationPath {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":"federation_publication_invalid","message":"invalid"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 400, status, string(raw))
	native := f.store.(db.FederationAdoptionStore)
	op, err := native.FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.NoError(t, os.Remove(op.EnvelopePath))
	require.NoError(t, os.Symlink("missing-artifact", op.EnvelopePath))
	status, _, raw = f.local.request(t, "POST", "/api/v1/federation/bridges/"+f.project.Name+"/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, 500, status, string(raw))
	require.Equal(t, "federation_adoption_cleanup_failed", bridgeErrorCode(t, raw))
	require.Contains(t, string(raw), "pause was released")
	require.Contains(t, string(raw), op.OperationUID)
	require.NotContains(t, string(raw), "remain paused")
	require.NotContains(t, string(raw), f.home)
	_, err = native.FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: "Writable after artifact cleanup failure", Author: "local-member"})
	require.NoError(t, err)
}

func TestAdoptionAttachedRetryUsesActiveHop(t *testing.T) {
	var enrollments int
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/api/v1/federation/enrollments" && r.Method == "POST" {
			enrollments++
		}
		if strings.Contains(r.URL.Path, "/relay/") || strings.Contains(r.URL.Path, "/relay:") {
			w.WriteHeader(503)
			return
		}
		next.ServeHTTP(w, r)
	})
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"status":"pending"`)
	require.Equal(t, 1, enrollments)
	status, raw = adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Equal(t, 1, enrollments, "attached retry must sync the active hop rather than reenroll")
}

func TestAdoptionAttachedRevocationRecovery(t *testing.T) {
	blocked := true
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if blocked && (strings.Contains(r.URL.Path, "/relay/") || strings.Contains(r.URL.Path, "/relay:")) {
			w.WriteHeader(503)
			return
		}
		next.ServeHTTP(w, r)
	})
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"status":"pending"`)
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	binding, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	revoked := *binding.RelayConfig
	revoked.UpstreamRevoked = true
	_, err = f.store.SetRelayBindingConfig(db.WithFederationAdoptionAttachment(t.Context(), op), f.project.ID, revoked)
	require.NoError(t, err)
	_, _, err = f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Author: "local-member", Title: "Still paused"})
	require.ErrorIs(t, err, db.ErrFederationAdoptionPaused)
	blocked = false
	status, raw = adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	binding, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.False(t, binding.RelayConfig.UpstreamRevoked)
}

func TestAdoptionAttachedAccountTokenReplacement(t *testing.T) {
	blocked := true
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if blocked && (strings.Contains(r.URL.Path, "/relay/") || strings.Contains(r.URL.Path, "/relay:")) {
			w.WriteHeader(503)
			return
		}
		next.ServeHTTP(w, r)
	})
	origin := f.localOrigin(t)
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"status":"pending"`)
	before, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	credentials := config.DefaultFederationCredentialStore()
	credential, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	parent, err := f.hub.store.ResolveAPIToken(t.Context(), "member-test-token")
	require.NoError(t, err)
	_, _, err = f.hub.store.RevokeAPIToken(t.Context(), parent.ID, "admin")
	require.NoError(t, err)
	replacement, _, err := f.hub.store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		Actor: parent.Actor, AdminActor: "admin", PlaintextToken: "replacement-account-test-token",
	})
	require.NoError(t, err)
	catalog := f.hub.catalog(origin)
	catalog[0].Token = "replacement-account-test-token"
	f.local = newAdoptionLocalDaemon(t, f.store, catalog)
	blocked = false
	var result api.FederationBridgeBody
	for range 6 {
		status, raw = adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status, "same-account token replacement must recover a paused cutover")
	after, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, before.RelayConfig.BindingUID, after.RelayConfig.BindingUID)
	require.Equal(t, before.RelayConfig.ResetEpoch, after.RelayConfig.ResetEpoch)
	current, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found && current.Equal(credential), "recovery must retain the exact activated transport credential")
	grants, err := f.hub.store.ListProjectFederationEnrollments(t.Context(), before.HubProjectID)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, &replacement.ID, grants[0].ParentTokenID)
}

func TestAdoptionRetryAfterCompletedCutover(t *testing.T) {
	publications := 0
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == "POST" && r.URL.Path == publicationPath {
			publications++
		}
		next.ServeHTTP(w, r)
	})
	var result api.FederationBridgeBody
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status)
	before := publications
	_, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	artifacts, err := os.ReadDir(filepath.Join(f.home, "federation", "adoptions"))
	require.NoError(t, err)
	require.Empty(t, artifacts)
	_, err = f.hub.store.RenameProject(t.Context(), result.HubProjectID, "renamed-project")
	require.NoError(t, err)
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"status":"connected"`)
	require.Equal(t, before, publications, "a lost final response must not create a new publication operation")
	_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	artifacts, err = os.ReadDir(filepath.Join(f.home, "federation", "adoptions"))
	require.NoError(t, err)
	require.Empty(t, artifacts)
	catalog := f.hub.catalog(f.localOrigin(t))
	catalog[0].Token = "nonmember-test-token"
	other := f
	other.local = newAdoptionLocalDaemon(t, f.store, catalog)
	status, raw = adoptionConnect(t, other, false)
	require.Equal(t, 409, status, string(raw))
	require.Equal(t, before, publications)
	catalog = f.hub.catalog(f.hub.root.server.URL)
	other.local = newAdoptionLocalDaemon(t, f.store, catalog)
	status, raw = adoptionConnect(t, other, false)
	require.Equal(t, 409, status, string(raw), "same hub identity at a changed destination still refuses")
	require.Equal(t, before, publications)
	status, _, raw = f.local.request(t, "POST", "/api/v1/federation/bridges/"+f.project.Name+"/disconnect", "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, 200, status, string(raw))
	_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
	require.NoError(t, err, "disconnect retains published hub content")
}

func TestCompletedAdoptionRetryReauthorizesReplacementAccountToken(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	var result api.FederationBridgeBody
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status)

	origin := f.localOrigin(t)
	parent, err := f.hub.store.ResolveAPIToken(t.Context(), "member-test-token")
	require.NoError(t, err)
	_, _, err = f.hub.store.RevokeAPIToken(t.Context(), parent.ID, "admin")
	require.NoError(t, err)
	replacement, _, err := f.hub.store.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		Actor: parent.Actor, AdminActor: "admin", PlaintextToken: "replacement-account-test-token",
	})
	require.NoError(t, err)
	catalog := f.hub.catalog(origin)
	catalog[0].Token = "replacement-account-test-token"
	f.local = newAdoptionLocalDaemon(t, f.store, catalog)

	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, http.StatusOK, status, string(raw))
	require.Contains(t, string(raw), `"status":"connected"`)
	binding, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	grants, err := f.hub.store.ListProjectFederationEnrollments(t.Context(), binding.HubProjectID)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, &replacement.ID, grants[0].ParentTokenID,
		"completed retry must reauthorize the retained relay grant under the current account token")
}

func TestAdoptedBridgeLocalOnlyDisconnectAfterLocalRename(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	var result api.FederationBridgeBody
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status)

	const renamed = "renamed-replica"
	_, err := f.store.RenameProject(t.Context(), f.project.ID, renamed)
	require.NoError(t, err)
	path := "/api/v1/federation/bridges/" + renamed + "/disconnect"
	status, _, raw := f.local.request(t, http.MethodPost, path, "", map[string]any{"local_only": true}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, status, string(raw))
	var detached bridgeDisconnectBody
	require.NoError(t, json.Unmarshal(raw, &detached))
	require.Equal(t, "disconnected", detached.Status)
	require.True(t, detached.LocalOnly)
	require.Equal(t, f.project.UID, detached.ProjectUID)
	_, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.False(t, found)
	grants, err := f.hub.store.ListProjectFederationEnrollments(t.Context(), result.HubProjectID)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Nil(t, grants[0].RevokedAt, "a local-only disconnect does not contact or revoke the hub grant")
}

func TestAdoptedBridgeDisconnectAfterLocalRename(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	var result api.FederationBridgeBody
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status)

	const renamed = "renamed-replica"
	_, err := f.store.RenameProject(t.Context(), f.project.ID, renamed)
	require.NoError(t, err)
	path := "/api/v1/federation/bridges/" + renamed + "/disconnect"
	status, _, raw := f.local.request(t, http.MethodPost, path, "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, status, string(raw))
	var disconnected bridgeDisconnectBody
	require.NoError(t, json.Unmarshal(raw, &disconnected))
	require.Equal(t, "disconnected", disconnected.Status)
	require.False(t, disconnected.LocalOnly)
	require.Equal(t, f.project.UID, disconnected.ProjectUID)
	_, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.False(t, found)
	grants, err := f.hub.store.ListProjectFederationEnrollments(t.Context(), result.HubProjectID)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.NotNil(t, grants[0].RevokedAt, "ordinary disconnect revokes the retained hub grant")
}

func TestAdoptionPauseBlocksForwardedLeaseMutations(t *testing.T) {
	for _, action := range []struct {
		name, method, suffix string
		body                 map[string]any
	}{
		{name: "acquire", method: http.MethodPost, suffix: "acquire", body: map[string]any{"holder": "local-member", "claim_kind": "hard"}},
		{name: "renew", method: http.MethodPost, suffix: "renew", body: map[string]any{"holder": "local-member", "ttl_seconds": 300}},
		{name: "release", method: http.MethodPost, suffix: "release", body: map[string]any{"holder": "local-member", "reason": "done"}},
	} {
		t.Run(action.name, func(t *testing.T) {
			var forwarded atomic.Int64
			f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if strings.Contains(r.URL.Path, "/lease/actions/") {
					forwarded.Add(1)
				}
				next.ServeHTTP(w, r)
			})
			origin := f.localOrigin(t)
			credentials := config.DefaultFederationCredentialStore()
			f.local = newAdoptionLocalDaemonUsing(t, f.store, f.hub.catalog(origin), credentials, func(cfg *daemon.ServerConfig) {
				cfg.FederationAdoptionSync = func(context.Context, db.FederationBinding, config.FederationCredential, func(int64, []db.Event), func(context.Context, db.FederationBinding) error) error {
					return nil
				}
			})
			status, raw := adoptionConnect(t, f, false)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Contains(t, string(raw), `"status":"pending"`)
			op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
			require.NoError(t, err)
			require.Equal(t, "attached", op.Phase)
			binding, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
			require.NoError(t, err)
			projectEvents, err := f.store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.project.ID, Limit: 20})
			require.NoError(t, err)
			var issue db.Issue
			for _, event := range projectEvents {
				if event.Type != "issue.created" || event.IssueUID == nil {
					continue
				}
				issue, err = f.store.IssueByUID(t.Context(), *event.IssueUID, db.IncludeDeletedNo)
				require.NoError(t, err)
				break
			}
			require.NotEmpty(t, issue.UID)

			path := fmt.Sprintf("/api/v1/projects/%d/issues/%s/lease/actions/%s", f.project.ID, issue.ShortID, action.suffix)
			status, _, raw = f.local.request(t, action.method, path, "", action.body, bridgeOwnerHeaders)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Equal(t, "federation_adoption_paused", bridgeErrorCode(t, raw))
			require.Zero(t, forwarded.Load(), "a paused lease mutation must not reach the hub")
			if action.name == "acquire" {
				hubStatus, err := f.hub.store.ClaimStatus(t.Context(), binding.HubProjectID, issue.UID, time.Now().UTC())
				require.NoError(t, err)
				require.False(t, hubStatus.Held, "a rejected acquire must not leave an unreported hub lease")
			}
		})
	}
}

func TestRejectedAdoptionIsNotPublishedByOverlappingRetry(t *testing.T) {
	firstPublication := make(chan struct{}, 1)
	releasePublication := make(chan struct{}, 1)
	secondRead := make(chan db.FederationAdoptionOperation, 1)
	releaseSecondRead := make(chan struct{}, 1)
	t.Cleanup(func() {
		select {
		case releasePublication <- struct{}{}:
		default:
		}
		select {
		case releaseSecondRead <- struct{}{}:
		default:
		}
	})
	f := newAdoptionFixture(t, nil)
	origin := f.localOrigin(t)
	collision, _, err := f.hub.store.CreateProjectAndEvent(t.Context(), f.project.Name, "hub-member")
	require.NoError(t, err)
	probe := &adoptionConcurrentReadProbe{
		adoptionCaptureProbe: &adoptionCaptureProbe{
			Storage:                 f.store,
			FederationAdoptionStore: f.store.(db.FederationAdoptionStore),
			before:                  func(context.Context) {},
		},
		observed: secondRead,
		release:  releaseSecondRead,
	}
	var publications atomic.Int64
	f.local = newAdoptionLocalDaemonUsing(t, probe, f.hub.catalog(origin), config.DefaultFederationCredentialStore(), func(cfg *daemon.ServerConfig) {
		cfg.FederationAdoptionPublish = func(ctx context.Context, catalog config.CatalogDaemonConfig, raw []byte, preview bool) (api.FederationPublicationBody, error) {
			if !preview && publications.Add(1) == 1 {
				firstPublication <- struct{}{}
				<-releasePublication
			}
			hub, err := federation.NewHubClient(ctx, catalog)
			if err != nil {
				return api.FederationPublicationBody{}, err
			}
			return hub.PublishFederationProject(ctx, raw, preview)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	firstResult := make(chan adoptionConnectHTTPResult, 1)
	go func() { firstResult <- postAdoptionConnect(ctx, f.local.server, f.project.Name) }()
	select {
	case <-firstPublication:
	case first := <-firstResult:
		t.Fatalf("first connect returned before publication: status=%d err=%v body=%s", first.status, first.err, first.body)
	case <-ctx.Done():
		t.Fatal("first publication did not reach the hub")
	}
	secondResult := make(chan adoptionConnectHTTPResult, 1)
	go func() { secondResult <- postAdoptionConnect(ctx, f.local.server, f.project.Name) }()
	select {
	case op := <-secondRead:
		require.Equal(t, "transmitting", op.Phase, "the overlapping request read before the first definite rejection")
	case <-ctx.Done():
		t.Fatal("overlapping request did not read the transmitting operation")
	}
	releasePublication <- struct{}{}
	first := <-firstResult
	require.NoError(t, first.err)
	require.Equal(t, http.StatusConflict, first.status, string(first.body))
	require.Equal(t, "federation_publication_conflict", bridgeErrorCode(t, first.body))
	rejected, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "rejected", rejected.Phase)
	_, err = f.hub.store.RenameProject(t.Context(), collision.ID, "resolved-collision")
	require.NoError(t, err)
	releaseSecondRead <- struct{}{}
	second := <-secondResult
	require.NoError(t, second.err)
	require.Equal(t, int64(1), publications.Load(), "the stale retry must not publish after the operation is rejected")
	_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
	require.ErrorIs(t, err, db.ErrNotFound, "the rejected operation must not leave an orphan hub project")
	require.Equal(t, http.StatusConflict, second.status, string(second.body))
	require.Equal(t, "federation_adoption_rejected", bridgeErrorCode(t, second.body))
}

type adoptionConcurrentReadProbe struct {
	*adoptionCaptureProbe
	reads    atomic.Int32
	observed chan<- db.FederationAdoptionOperation
	release  <-chan struct{}
}

func (p *adoptionConcurrentReadProbe) FederationAdoption(ctx context.Context, projectID int64) (db.FederationAdoptionOperation, error) {
	op, err := p.FederationAdoptionStore.FederationAdoption(ctx, projectID)
	if p.reads.Add(1) == 3 {
		p.observed <- op
		select {
		case <-p.release:
		case <-ctx.Done():
			return db.FederationAdoptionOperation{}, ctx.Err()
		}
	}
	return op, err
}

type adoptionConnectHTTPResult struct {
	status int
	body   []byte
	err    error
}

func postAdoptionConnect(ctx context.Context, server *httptest.Server, projectName string) adoptionConnectHTTPResult {
	body := bridgeConnectBody(projectName, false)
	body["adopt_existing"] = true
	raw, err := json.Marshal(body)
	if err != nil {
		return adoptionConnectHTTPResult{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/federation/bridges", bytes.NewReader(raw))
	if err != nil {
		return adoptionConnectHTTPResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer local-owner-test-token")
	resp, err := server.Client().Do(req)
	if err != nil {
		return adoptionConnectHTTPResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, err := io.ReadAll(resp.Body)
	return adoptionConnectHTTPResult{status: resp.StatusCode, body: responseBody, err: err}
}

type adoptionCaptureProbe struct {
	db.Storage
	db.FederationAdoptionStore
	before func(context.Context)
}

type adoptionActorAccessRevoker struct {
	db.Storage
	db.FederationAdoptionStore
	teamUID string
	revoked atomic.Bool
}

func (s *adoptionActorAccessRevoker) BeginFederationAdoption(ctx context.Context, op db.FederationAdoptionOperation) (db.FederationAdoptionOperation, error) {
	if s.revoked.CompareAndSwap(false, true) {
		if _, err := s.SetTeamMembership(ctx, s.teamUID, "local-member", false, "admin"); err != nil {
			return db.FederationAdoptionOperation{}, err
		}
		if _, _, err := s.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: op.ProjectUID, Visibility: "teams", TeamUIDs: []string{s.teamUID}}, "admin"); err != nil {
			return db.FederationAdoptionOperation{}, err
		}
	}
	return s.FederationAdoptionStore.BeginFederationAdoption(ctx, op)
}

func (s *adoptionCaptureProbe) BeginExportSnapshot(ctx context.Context) (db.Storage, func() error, error) {
	s.before(ctx)
	return s.Storage.(interface {
		BeginExportSnapshot(context.Context) (db.Storage, func() error, error)
	}).BeginExportSnapshot(ctx)
}

func TestAdoptionPausePrecedesCaptureAndMapsConflict(t *testing.T) {
	blocked := false
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if blocked && r.Method == "POST" && r.URL.Path == publicationPath {
			w.WriteHeader(503)
			return
		}
		next.ServeHTTP(w, r)
	})
	catalog := f.hub.catalog(f.localOrigin(t))
	blocked = true
	captures := 0
	probe := &adoptionCaptureProbe{Storage: f.store, FederationAdoptionStore: f.store.(db.FederationAdoptionStore), before: func(ctx context.Context) {
		op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(ctx, f.project.ID)
		require.NoError(t, err)
		require.Equal(t, "preparing", op.Phase)
		captures++
	}}
	f.local = newAdoptionLocalDaemon(t, probe, catalog)
	status, raw := adoptionConnect(t, f, false)
	require.GreaterOrEqual(t, status, 500, string(raw))
	require.Equal(t, 1, captures)
	status, _, raw = f.local.request(t, "POST", fmt.Sprintf("/api/v1/projects/%d/issues", f.project.ID), "", map[string]any{"title": "Cannot enter frozen source", "actor": "local-member"}, bridgeOwnerHeaders)
	require.Equal(t, 409, status, string(raw))
	require.Contains(t, string(raw), "federation_adoption_paused")
}

type adoptionActivationFailure struct {
	config.FederationManagedCredentialStore
	fail bool
}

func (s *adoptionActivationFailure) ReplaceFederationCredential(ctx context.Context, r config.FederationCredentialReplacement) error {
	if s.fail {
		s.fail = false
		return errors.New("injected credential activation failure")
	}
	return s.FederationManagedCredentialStore.(config.FederationCredentialReplacer).ReplaceFederationCredential(ctx, r)
}

func TestAdoptionCredentialActivationFailureRetainsCandidate(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	catalog := f.hub.catalog(f.localOrigin(t))
	credentials := &adoptionActivationFailure{FederationManagedCredentialStore: config.DefaultFederationCredentialStore(), fail: true}
	f.local = newAdoptionLocalDaemonUsing(t, f.store, catalog, credentials)
	status, raw := adoptionConnect(t, f, false)
	require.GreaterOrEqual(t, status, 500, string(raw))
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "published", op.Phase)
	retained, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, retained.RelayEnrollmentPending)
	require.NotEmpty(t, retained.Token)
	_, err = config.ReadFederationAdoptionEnvelope(f.home, op.OperationUID, op.Digest)
	require.NoError(t, err)
	status, raw = adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	active, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, retained.Token, active.Token)
	require.False(t, active.RelayEnrollmentPending)
	require.NotContains(t, string(raw), retained.Token)
}

func TestAdoptionPublishedCandidateBlocksLegacyLeavePreparation(t *testing.T) {
	enableFailed := false
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/federation/enable") && !enableFailed {
			enableFailed = true
			http.Error(w, "transient enable failure", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
	catalog := f.hub.catalog(f.localOrigin(t))
	credentials := config.DefaultFederationCredentialStore()
	f.local = newAdoptionLocalDaemonUsing(t, f.store, catalog, credentials)
	status, raw := adoptionConnect(t, f, false)
	require.GreaterOrEqual(t, status, 500, string(raw))
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "published", op.Phase)
	candidate, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, candidate.RelayEnrollmentPending)
	_, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "the failure is before a local relay binding exists")

	leavePath := fmt.Sprintf("/api/v1/federation/replicas/%d/actions/leave", f.project.ID)
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"preflight", map[string]any{"disposition": "detach", "preflight": true, "actor": "local-member"}},
		{"prepare", map[string]any{"disposition": "detach", "prepare": true, "actor": "local-member"}},
	} {
		status, _, raw = f.local.request(t, http.MethodPost, leavePath, "", tc.body, bridgeOwnerHeaders)
		if status != http.StatusConflict {
			t.Errorf("leave %s status = %d, want %d: %s", tc.name, status, http.StatusConflict, raw)
		} else if code := bridgeErrorCode(t, raw); code != "federation_adoption_paused" {
			t.Errorf("leave %s error code = %q, want federation_adoption_paused: %s", tc.name, code, raw)
		}
		current, currentFound, readErr := credentials.FederationCredential(t.Context(), f.project.UID)
		if readErr != nil || !currentFound || !candidate.Equal(current) {
			t.Errorf("leave %s changed the retained adoption credential: found=%t err=%v", tc.name, currentFound, readErr)
		}
	}

	status, raw = adoptionConnect(t, f, false)
	require.Equal(t, http.StatusOK, status, string(raw), "exact retry must remain able to attach the published project")
	active, found, err := credentials.FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, active.LeavePending)
}

func TestPreparedLegacyLeaveBlocksFederationAdoption(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	origin := f.localOrigin(t)
	catalog := f.hub.catalog(origin)
	credentials := config.DefaultFederationCredentialStore()
	f.local = newAdoptionLocalDaemonUsing(t, f.store, catalog, credentials)
	candidate := config.FederationCredential{
		HubURL: origin, HubProjectID: f.hub.root.private.ID, Token: "ordinary-test-token",
		Actor: "member", Capabilities: "claim,pull,push", ManagedByConfig: true,
		HubCatalog: catalog[0].Name, HubProjectName: f.hub.root.private.Name,
		SpokeProjectName: f.project.Name, RequestedActor: "local-member",
		AllowInsecure: true, RelayEnrollmentPending: true,
	}
	require.NoError(t, daemon.ReserveFederationReplicaCredential(t.Context(), f.store, credentials,
		daemon.ReserveFederationReplicaCredentialParams{HubProjectUID: f.project.UID, ProjectName: f.project.Name, Credential: candidate}))
	prepared, err := daemon.PrepareFederationReplicaLeave(t.Context(), f.store, credentials, f.project.ID, "")
	require.NoError(t, err)
	require.True(t, prepared.ManagedReservationFound)
	require.True(t, prepared.ManagedReservation.Credential.LeavePending)

	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, http.StatusConflict, status, string(raw))
	require.Equal(t, "federation_adoption_conflict", bridgeErrorCode(t, raw))
	_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "a rejected admission must not install an adoption fence")
	_, err = f.hub.store.ProjectByUID(t.Context(), f.project.UID)
	require.ErrorIs(t, err, db.ErrNotFound, "a prepared leave must prevent hub publication")
}

type adoptionCredentialReadProbe struct {
	config.FederationCredentialStore
	reads, changeAt int
}

func (s *adoptionCredentialReadProbe) FederationCredential(ctx context.Context, projectUID string) (config.FederationCredential, bool, error) {
	credential, found, err := s.FederationCredentialStore.FederationCredential(ctx, projectUID)
	s.reads++
	if s.reads == s.changeAt {
		credential.LeavePending = true
	}
	return credential, found, err
}

func TestAdoptionFinalizationRevalidatesCredentialAtCommit(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	catalog := f.hub.catalog(f.localOrigin(t))
	credentials := config.DefaultFederationCredentialStore()
	probe := &adoptionCredentialReadProbe{FederationCredentialStore: credentials, changeAt: 3}
	drained := 0
	f.local = newAdoptionLocalDaemonUsing(t, f.store, catalog, credentials, func(cfg *daemon.ServerConfig) {
		finalizerConfig := *cfg
		finalizerConfig.FederationCredentials = probe
		cfg.FederationAdoptionSync = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential, pulled func(int64, []db.Event), _ func(context.Context, db.FederationBinding) error) error {
			return federation.SyncFederationOnceWithCallbacks(ctx, f.store, b, c, client.Opts{}, pulled, func(ctx context.Context, current db.FederationBinding) error {
				drained++
				probe.reads = 0
				return daemon.FinalizeFederationAdoptionAfterSync(ctx, finalizerConfig, current)
			})
		}
	})
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, 200, status, string(raw))
		if drained > 0 {
			require.Contains(t, string(raw), `"status":"pending"`)
			break
		}
	}
	require.Positive(t, drained)
	require.GreaterOrEqual(t, probe.reads, 3, "native commit must re-read the active credential")
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	_, err = config.ReadFederationAdoptionEnvelope(f.home, op.OperationUID, op.Digest)
	require.NoError(t, err, "failed live credential proof retains the frozen recovery artifact")
	probe.changeAt = 0
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, 200, status, string(raw))
	require.Contains(t, string(raw), `"status":"connected"`)
	_, err = f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound)
}

// Adoption selects the hub credential exactly as bridge connect does:
// token > token_file > token_env, with no fallback from a failed source.
func TestAdoptionHubCredentialFollowsCatalogPrecedence(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	hubURL := f.localOrigin(t)
	tokenFile := filepath.Join(t.TempDir(), "hub-token")
	file, err := safefileio.CreatePrivateFile(tokenFile)
	require.NoError(t, err)
	_, err = file.WriteString("member-test-token\n")
	require.NoError(t, errors.Join(err, file.Close()))
	t.Setenv("KATA_TEST_ADOPTION_HUB_TOKEN", "wrong-test-token")
	missing := filepath.Join(t.TempDir(), "missing-token")
	for _, tc := range []struct {
		name   string
		mutate func(*config.CatalogDaemonConfig)
		status int
	}{
		{"token_file", func(c *config.CatalogDaemonConfig) { c.Token, c.TokenFile = "", tokenFile }, http.StatusOK},
		{"inline_over_env", func(c *config.CatalogDaemonConfig) { c.TokenEnv = "KATA_TEST_ADOPTION_HUB_TOKEN" }, http.StatusOK},
		{"failed_file_does_not_fall_back", func(c *config.CatalogDaemonConfig) {
			c.Token, c.TokenFile, c.TokenEnv = "", missing, "KATA_TEST_ADOPTION_HUB_TOKEN"
		}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := f.hub.catalog(hubURL)
			tc.mutate(&catalog[0])
			f.local = newAdoptionLocalDaemon(t, f.store, catalog)
			status, raw := adoptionConnect(t, f, true)
			require.Equal(t, tc.status, status, string(raw))
			if tc.status != http.StatusOK {
				require.Equal(t, "hub_credential_required", bridgeErrorCode(t, raw))
				require.NotContains(t, string(raw), missing, "the daemon-host credential path stays private")
			}
		})
	}
}

// A failed first sync must not read like progress that a plain retry finishes.
func TestAdoptionSyncFailureGuidanceDistinguishesCause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		syncErr error
		want    []string
		reject  string
	}{
		{"unfinished_turn", nil, []string{"Source writes remain paused", "still in progress"}, "failed"},
		{"signing_rejected", &federation.HubStatusError{Path: "/api/v1/federation/pull", StatusCode: http.StatusUnauthorized, Body: `{"status":401,"error":{"code":"signature_invalid","message":"federation signature rejected"}}`},
			[]string{"Source writes remain paused", "request signature", "kata federation signing configure"}, "still in progress"},
		{"hub_refused", &federation.HubStatusError{Path: "/api/v1/federation/pull", StatusCode: http.StatusForbidden, Body: `{"status":403,"error":{"code":"forbidden","message":"private hub detail"}}`},
			[]string{"Source writes remain paused", "403", "forbidden"}, "private hub detail"},
		{"local_failure", errors.New("private local detail"), []string{"Source writes remain paused", "daemon log"}, "private local detail"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptionFixture(t, nil)
			f.local = newAdoptionLocalDaemonUsing(t, f.store, f.hub.catalog(f.localOrigin(t)), config.DefaultFederationCredentialStore(), func(cfg *daemon.ServerConfig) {
				cfg.FederationAdoptionSync = func(context.Context, db.FederationBinding, config.FederationCredential, func(int64, []db.Event), func(context.Context, db.FederationBinding) error) error {
					return tc.syncErr
				}
			})
			status, raw := adoptionConnect(t, f, false)
			require.Equal(t, http.StatusOK, status, string(raw))
			var body api.FederationBridgeBody
			require.NoError(t, json.Unmarshal(raw, &body))
			require.True(t, body.SourcePaused, string(raw))
			for _, want := range tc.want {
				assert.Contains(t, body.Warning, want)
			}
			assert.NotContains(t, body.Warning, tc.reject)
		})
	}
}

// Writes pause before the first publication file is saved, so a preparation
// failure must name the cancellation that releases them, never a backup that
// was never made.
func TestAdoptionPreparationFailureNamesCancellation(t *testing.T) {
	type failure struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	disconnect := "kata federation bridge disconnect --project shared-replica"
	t.Run("first_save", func(t *testing.T) {
		f := newAdoptionFixture(t, nil)
		require.NoError(t, os.MkdirAll(filepath.Join(f.home, "federation"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(f.home, "federation", "adoptions"), nil, 0o600))
		status, raw := adoptionConnect(t, f, false)
		require.GreaterOrEqual(t, status, 400, string(raw))
		var body failure
		require.NoError(t, json.Unmarshal(raw, &body), string(raw))
		assert.NotEqual(t, "federation_adoption_recovery_required", body.Error.Code)
		assert.Contains(t, body.Error.Message, "has not started")
		assert.Contains(t, body.Error.Hint, disconnect)
		assert.NotContains(t, string(raw), "backup")
	})
	t.Run("oversized_source", func(t *testing.T) {
		f := newAdoptionFixture(t, nil)
		hubURL := f.localOrigin(t)
		limited, err := sqlitestore.Open(t.Context(), f.store.(*sqlitestore.Store).Path(), db.WithRelayCheckpointCapacity(1))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, limited.Close()) })
		f.store = limited
		f.local = newAdoptionLocalDaemon(t, limited, f.hub.catalog(hubURL))
		status, raw := adoptionConnect(t, f, true)
		require.Equal(t, http.StatusRequestEntityTooLarge, status, string(raw))
		assert.NotContains(t, string(raw), "disconnect", "preflight pauses nothing, so it needs no cancellation")
		status, raw = adoptionConnect(t, f, false)
		require.Equal(t, http.StatusRequestEntityTooLarge, status, string(raw))
		var body failure
		require.NoError(t, json.Unmarshal(raw, &body), string(raw))
		assert.Equal(t, "federation_publication_too_large", body.Error.Code)
		assert.Contains(t, body.Error.Hint, disconnect, "edits that shrink the source need the pause released first")
	})
}

// A disconnect that detached a renamed adopted bridge but could not delete its
// credential must finish on retry by the project's current name once the
// credential file is writable again.
func TestAdoptedBridgeDisconnectCleanupRetryAfterRename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only directory does not block file replacement on Windows")
	}
	var lockCredentials atomic.Bool
	var credentialsDir string
	f := newAdoptionFixture(t, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if lockCredentials.Load() && strings.HasSuffix(r.URL.Path, "/federation/relay:disconnect") {
			if err := os.Chmod(credentialsDir, 0o500); err != nil { //nolint:gosec // The fixture owns this temporary directory.
				t.Error(err)
			}
		}
		next.ServeHTTP(w, r)
	})
	path, err := config.FederationCredentialsPath()
	require.NoError(t, err)
	credentialsDir = filepath.Dir(path)
	t.Cleanup(func() { _ = os.Chmod(credentialsDir, 0o700) }) //nolint:gosec // Restore the fixture directory for removal.
	var result api.FederationBridgeBody
	for range 4 {
		status, raw := adoptionConnect(t, f, false)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &result))
		if result.Status == "connected" {
			break
		}
	}
	require.Equal(t, "connected", result.Status)
	const renamed = "renamed-replica"
	_, err = f.store.RenameProject(t.Context(), f.project.ID, renamed)
	require.NoError(t, err)

	disconnectPath := "/api/v1/federation/bridges/" + renamed + "/disconnect"
	lockCredentials.Store(true)
	status, _, raw := f.local.request(t, http.MethodPost, disconnectPath, "", map[string]any{}, bridgeOwnerHeaders)
	lockCredentials.Store(false)
	require.GreaterOrEqual(t, status, 400, string(raw))
	_, err = f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.ErrorIs(t, err, db.ErrNotFound, "the replica detached before credential cleanup failed")
	require.NoError(t, os.Chmod(credentialsDir, 0o700)) //nolint:gosec // The fixture owns this temporary directory.

	status, _, raw = f.local.request(t, http.MethodPost, disconnectPath, "", map[string]any{}, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, status, string(raw))
	var disconnected bridgeDisconnectBody
	require.NoError(t, json.Unmarshal(raw, &disconnected))
	require.Equal(t, "disconnected", disconnected.Status)
	_, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.project.UID)
	require.NoError(t, err)
	require.False(t, found, "the retained credential is removed on retry")
}

// A pending adoption whose background sync fails must show that failure in
// bridge status, not only its pending phase.
func TestAdoptionBridgeStatusShowsRecordedSyncFailure(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	f.local = newAdoptionLocalDaemonUsing(t, f.store, f.hub.catalog(f.localOrigin(t)), config.DefaultFederationCredentialStore(), func(cfg *daemon.ServerConfig) {
		cfg.FederationAdoptionSync = func(context.Context, db.FederationBinding, config.FederationCredential, func(int64, []db.Event), func(context.Context, db.FederationBinding) error) error {
			return errors.New("hold adoption sync")
		}
	})
	status, raw := adoptionConnect(t, f, false)
	require.Equal(t, http.StatusOK, status, string(raw))
	op, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Equal(t, "attached", op.Phase)
	require.NoError(t, f.store.RecordFederationSyncError(t.Context(), f.project.ID, fmt.Errorf("%w: key not registered", federationsigning.ErrHubRejected), time.Now().UTC()))

	code, _, raw := f.local.request(t, http.MethodGet, "/api/v1/federation/bridges/"+f.project.Name, "", nil, bridgeOwnerHeaders)
	require.Equal(t, http.StatusOK, code, string(raw))
	var body api.FederationBridgeStatusBody
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, "signing_rejected", body.State, "a failed sync must not read as pending progress")
	assert.Equal(t, "attached", body.Phase)
	assert.Equal(t, op.OperationUID, body.OperationUID)
	assert.True(t, body.SourcePaused)
	assert.NotEqual(t, "adoption_pending", body.CredentialStatus, "credential status reports the saved credential")
	require.NotNil(t, body.Federation)
	require.NotNil(t, body.Federation.LastError)
}

func TestAdoptionRejectsRestrictedSourceBeforePause(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	setAdoptionProjectTeamAccess(t, f.store, f.project.UID, "local-member")
	for _, preview := range []bool{true, false} {
		status, raw := adoptionConnect(t, f, preview)
		require.Equal(t, 409, status, string(raw))
		require.Equal(t, "federation_adoption_ineligible", bridgeErrorCode(t, raw))
		require.Contains(t, string(raw), "teams")
		_, err := f.store.(db.FederationAdoptionStore).FederationAdoption(t.Context(), f.project.ID)
		require.ErrorIs(t, err, db.ErrNotFound)
	}
}

func TestAdoptionMissingSourceReturnsNotFound(t *testing.T) {
	f := newAdoptionFixture(t, nil)
	body := bridgeConnectBody("missing-project", true)
	body["project_name"] = "missing-project"
	body["adopt_existing"] = true
	status, _, raw := f.local.request(t, http.MethodPost, "/api/v1/federation/bridges", "", body, bridgeOwnerHeaders)
	require.Equal(t, 404, status, string(raw))
	require.Equal(t, "project_not_found", bridgeErrorCode(t, raw))
}

// Reuse the credential-store wrapper seam to fail the first read after activation.
type adoptionAttachedReadFailure struct {
	config.FederationManagedCredentialStore
	armed, failed bool
}

func (s *adoptionAttachedReadFailure) ReplaceFederationCredential(ctx context.Context, r config.FederationCredentialReplacement) error {
	err := s.FederationManagedCredentialStore.(config.FederationCredentialReplacer).ReplaceFederationCredential(ctx, r)
	if err == nil && !s.failed {
		s.armed = true
	}
	return err
}

func (s *adoptionAttachedReadFailure) FederationCredential(ctx context.Context, projectUID string) (config.FederationCredential, bool, error) {
	if s.armed {
		s.armed = false
		s.failed = true
		return config.FederationCredential{}, false, errors.New("injected attached credential read failure")
	}
	return s.FederationManagedCredentialStore.FederationCredential(ctx, projectUID)
}
