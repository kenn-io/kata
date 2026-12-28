package cronapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationcoord"
)

func TestCronSpokeForwardLifecycle(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	hub, hp, spoke, sp, parent, definition, target := f.Hub, f.Hp, f.Spoke, f.Sp, f.Parent, f.Definition, f.Target
	path := fmt.Sprintf("/api/v1/projects/%d/cron/jobs/%s", sp.ID, daemontest.CronHTTPUID(t))
	var current api.CronJob
	for _, op := range []string{"create", "replace", "archive", "restore"} {
		method, endpoint := http.MethodPut, path
		body := map[string]any{"actor": "local-author", "name": "Review", "definition": definition}
		if op != "create" {
			body["expected_event_uid"] = current.DefinitionEventUID
		}
		if op == "archive" || op == "restore" {
			delete(body, "name")
			delete(body, "definition")
			method = http.MethodDelete
		}
		if op == "restore" {
			method = http.MethodPost
			endpoint += "/restore"
		}
		response, raw := daemontest.EnvDoRaw(t, target, method, endpoint, body, nil)
		require.Equalf(t, 200, response.StatusCode, "%s: %s", op, raw)
		var result api.CronJobResponse
		require.NoError(t, json.Unmarshal(raw, &result.Body))
		current = result.Body.Job
		require.Equal(t, "tester", current.Author)
		require.Equal(t, sp.ID, current.ProjectID)
		require.Zero(t, current.ID)
		require.Zero(t, current.Revision)
		require.Empty(t, result.Body.Events)
		_, err := spoke.DB.CronJob(t.Context(), sp.ID, current.UID)
		require.ErrorIs(t, err, db.ErrNotFound)
	}
	_, err := hub.DB.IssueByUID(t.Context(), parent.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	binding, err := spoke.DB.FederationBindingByProject(t.Context(), sp.ID)
	require.NoError(t, err)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), spoke.DB, binding, f.Credential))
	local, err := spoke.DB.CronJob(t.Context(), sp.ID, current.UID)
	require.NoError(t, err)
	require.Equal(t, current.DefinitionEventUID, local.DefinitionEventUID)
	candidates, err := spoke.DB.ListRecurringCronJobs(t.Context(), "", 100)
	require.NoError(t, err)
	require.Empty(t, candidates)
	candidates, err = hub.DB.ListRecurringCronJobs(t.Context(), "", 100)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	delivered, err := hub.DB.DispatchRecurringCron(t.Context(), db.DispatchRecurringCronIn{ProjectID: hp.ID, JobUID: current.UID, ExpectedEventUID: current.DefinitionEventUID, Now: time.Now().Add(3 * time.Hour)})
	require.NoError(t, err)
	require.NotEmpty(t, delivered.Events)
}

func TestCronSpokeForwardRefusals(t *testing.T) {
	for _, kind := range []string{"disabled", "push-disabled", "relay", "no-credentials", "credential-target", "credential-project", "unavailable", "old-hub", "hub-busy", "revoked-enrollment", "push-failure", "push-busy", "changed-binding", "busy"} {
		t.Run(kind, func(t *testing.T) {
			var release func()
			f := daemontest.NewCronForwardFixture(t, func(f *daemontest.CronForwardFixture, cfg *httpd.Config) {
				b, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
				require.NoError(t, err)
				switch kind {
				case "disabled":
					b.Enabled = false
				case "push-disabled":
					b.PushEnabled = false
				case "relay":
					daemontest.ConfigureClaimRelayBinding(t, f.Spoke.DB, f.Sp, f.Hub.DB.InstanceUID(), "tester", "tester")
				case "no-credentials":
					require.NoError(t, config.DefaultFederationCredentialStore().DeleteFederationCredential(t.Context(), f.Sp.UID))
				case "credential-target":
					c := f.Credential
					c.HubURL = "https://other.example"
					require.NoError(t, config.WriteFederationCredential(f.Sp.UID, c))
				case "credential-project":
					c := f.Credential
					c.HubProjectID++
					require.NoError(t, config.WriteFederationCredential(f.Sp.UID, c))
				case "unavailable":
					cfg.FederationPushPending = nil
				case "revoked-enrollment":
					require.NoError(t, f.Hub.DB.RevokeFederationEnrollment(t.Context(), f.EnrollmentID))
				case "old-hub", "hub-busy":
					endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						require.Equal(t, http.MethodGet, r.Method)
						if kind == "hub-busy" {
							w.Header().Set("Retry-After", "2")
							w.WriteHeader(http.StatusTooManyRequests)
							_, _ = w.Write([]byte("Rate exceeded."))
							return
						}
						_, _ = w.Write([]byte(`{}`))
					}))
					t.Cleanup(endpoint.Close)
					b.HubURL = endpoint.URL
					c := f.Credential
					c.HubURL = endpoint.URL
					require.NoError(t, config.WriteFederationCredential(f.Sp.UID, c))
				case "push-failure":
					cfg.FederationPushPending = func(context.Context, db.FederationBinding, config.FederationCredential) error {
						return errors.New("push failed")
					}
				case "push-busy":
					cfg.FederationPushPending = func(context.Context, db.FederationBinding, config.FederationCredential) error {
						return fmt.Errorf("push: %w", &federation.HubStatusError{StatusCode: http.StatusTooManyRequests, Body: `{"error":{"code":"admission_limited","message":"busy"}}`, RetryAfter: 5 * time.Second})
					}
				case "changed-binding":
					cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, _ config.FederationCredential) error {
						b.HubURL = "https://other.example"
						_, err := f.Spoke.DB.UpsertFederationBinding(ctx, b)
						return err
					}
				case "busy":
					release, err = federationcoord.BeginRebind(t.Context(), federationcoord.Key(f.Spoke.DB.InstanceUID(), f.Sp.ID), f.Spoke.DB, f.Sp.ID)
					require.NoError(t, err)
				}
				if kind == "disabled" || kind == "push-disabled" || kind == "old-hub" || kind == "hub-busy" {
					_, err = f.Spoke.DB.UpsertFederationBinding(t.Context(), b)
					require.NoError(t, err)
				}
			})
			if release != nil {
				defer release()
			}
			response, raw := f.Put(t, daemontest.CronHTTPUID(t), "")
			want := 503
			if kind == "disabled" || kind == "push-disabled" || kind == "relay" || kind == "old-hub" {
				want = 409
			}
			if kind == "revoked-enrollment" {
				want = 403
			}
			if kind == "hub-busy" || kind == "push-busy" {
				want = http.StatusTooManyRequests
				daemontest.AssertAPIError(t, response.StatusCode, raw, want, "server_busy")
			}
			require.Equalf(t, want, response.StatusCode, "%s", raw)
			require.NotContains(t, string(raw), f.Credential.Token)
			jobs, err := f.Hub.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: f.Hp.ID})
			require.NoError(t, err)
			require.Empty(t, jobs)
			require.Zero(t, f.Writes.Load(), "denial must send no outbound job mutation")
		})
	}
}

func TestCronSpokeForwardConflictAndUncertainResponse(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	f.Definition.Issue.Body = strings.Repeat("body", 2000)
	uid := daemontest.CronHTTPUID(t)
	response, raw := f.Put(t, uid, "")
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	var created api.CronJobResponse
	require.NoError(t, json.Unmarshal(raw, &created.Body))
	authoritative, err := f.Hub.DB.CronJob(t.Context(), f.Hp.ID, uid)
	require.NoError(t, err)
	normalized := api.CronJobFrom(authoritative)
	normalized.ID = 0
	normalized.Revision = 0
	normalized.ProjectID = f.Sp.ID
	require.Equal(t, normalized, created.Body.Job)
	require.NotNil(t, created.Body.Job.UpdatedBy)
	require.Equal(t, "tester", *created.Body.Job.UpdatedBy)

	response, raw = f.Put(t, uid, "")
	require.Equalf(t, 409, response.StatusCode, "%s", raw)
	require.Greater(t, len(raw), 4096)
	var conflict struct {
		Error struct {
			Code string `json:"code"`
			Hint string `json:"hint"`
			Data struct {
				Current api.CronJob `json:"current"`
			} `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &conflict))
	require.Equal(t, "cron_conflict", conflict.Error.Code)
	require.NotEmpty(t, conflict.Error.Hint)
	require.Equal(t, created.Body.Job.DefinitionEventUID, conflict.Error.Data.Current.DefinitionEventUID)
	require.Equal(t, f.Definition.Issue.Body, conflict.Error.Data.Current.Definition.Issue.Body)
	require.Equal(t, f.Sp.ID, conflict.Error.Data.Current.ProjectID)
	require.Zero(t, conflict.Error.Data.Current.ID)
	require.Zero(t, conflict.Error.Data.Current.Revision)
	require.Equal(t, normalized, conflict.Error.Data.Current)
	for _, mode := range []string{"redirect", "same-origin-redirect", "metadata-redirect", "malformed-success", "lost"} {
		t.Run(mode, func(t *testing.T) {
			var writes atomic.Int32
			trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { writes.Add(1) }))
			defer trap.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/trap" {
					writes.Add(1)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "/metadata") {
					if mode == "metadata-redirect" {
						http.Redirect(w, r, "/trap", http.StatusTemporaryRedirect)
						return
					}
					_, _ = w.Write([]byte(`{"native_cron_writes":true}`))
					return
				}
				if mode == "malformed-success" {
					_, _ = w.Write([]byte(`{}`))
					return
				}
				if mode == "same-origin-redirect" {
					http.Redirect(w, r, "/trap", http.StatusTemporaryRedirect)
					return
				}
				if mode == "redirect" {
					http.Redirect(w, r, trap.URL, http.StatusTemporaryRedirect)
					return
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				require.NoError(t, err)
				_ = conn.Close()
			}))
			defer proxy.Close()
			b, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
			require.NoError(t, err)
			b.HubURL = proxy.URL
			_, err = f.Spoke.DB.UpsertFederationBinding(t.Context(), b)
			require.NoError(t, err)
			c := f.Credential
			c.HubURL = proxy.URL
			require.NoError(t, config.WriteFederationCredential(f.Sp.UID, c))
			// No pending events remain; the shared push phase sends no request.
			response, raw := f.Put(t, daemontest.CronHTTPUID(t), "")
			require.Equal(t, 503, response.StatusCode)
			require.Contains(t, string(raw), "outcome may be unknown")
			require.Zero(t, writes.Load())
		})
	}
}

type cronForwardHost struct{ denied *atomic.Bool }

func (h cronForwardHost) Authorize(context.Context, httpd.HostAccessRequest) (httpd.HostAccessDecision, error) {
	return httpd.HostAccessDecision{TransactionFence: func(context.Context, db.Transaction) error {
		if h.denied.Load() {
			return httpd.ErrHostAccessDenied
		}
		return nil
	}}, nil
}

func TestCronSpokeForwardPresendAuthority(t *testing.T) {
	for _, kind := range []string{"identity", "membership", "host"} {
		for _, operation := range []string{"create", "replace", "archive", "restore"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				var denied atomic.Bool
				f := daemontest.NewCronForwardFixture(t, func(f *daemontest.CronForwardFixture, cfg *httpd.Config) {
					token, _, err := f.Spoke.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{PlaintextToken: "incoming-token", Actor: "tester", AdminActor: "admin"})
					require.NoError(t, err)
					cfg.Auth = config.AuthConfig{Token: "owner-token", RequireTokenIdentity: true}
					if kind == "host" {
						cfg.Auth = config.AuthConfig{}
						cfg.HostAccess = cronForwardHost{&denied}
					}
					push := cfg.FederationPushPending
					cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
						if err := push(ctx, b, c); err != nil {
							return err
						}
						switch kind {
						case "identity":
							_, _, err = f.Spoke.DB.RevokeAPIToken(t.Context(), token.ID, "admin")
							return err
						case "membership":
							_, _, err = f.Spoke.DB.SetProjectAccessPolicy(t.Context(), db.ProjectAccessPolicy{ProjectUID: f.Sp.UID, Visibility: "teams"}, "admin")
							return err
						default:
							denied.Store(true)
							return nil
						}
					}
				})
				method, path, body := http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", f.Sp.ID), map[string]any{"actor": "tester", "name": "Review", "definition": f.Definition}
				if operation == "create" {
					method = http.MethodPost
				} else {
					path += "/" + daemontest.CronHTTPUID(t)
				}
				if operation == "archive" || operation == "restore" {
					method = http.MethodDelete
					delete(body, "name")
					delete(body, "definition")
					body["expected_event_uid"] = daemontest.CronHTTPUID(t)
				}
				if operation == "restore" {
					method = http.MethodPost
					path += "/restore"
				}
				response, raw := daemontest.EnvDoRaw(t, f.Target, method, path, body, map[string]string{"Authorization": "Bearer incoming-token"})
				want := 404
				if kind == "identity" {
					want = 401
				}
				if kind == "host" {
					want = 404
				}
				require.Equalf(t, want, response.StatusCode, "%s", raw)
				jobs, err := f.Hub.DB.ListCronJobs(t.Context(), db.CronList{ProjectID: f.Hp.ID})
				require.NoError(t, err)
				require.Empty(t, jobs)
				require.Zero(t, f.Writes.Load(), "denial must send no outbound job mutation")
			})
		}
	}
}

type overlappingPushStore struct {
	db.Storage
	arrivals chan struct{}
	proceed  chan struct{}
	reads    atomic.Int32
}

func (s *overlappingPushStore) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, after int64, limit int) ([]db.Event, error) {
	events, err := s.Storage.PendingFederationPushEvents(ctx, projectID, origin, after, limit)
	if len(events) > 0 && s.reads.Add(1) <= 2 {
		s.arrivals <- struct{}{}
		select {
		case <-s.proceed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return events, err
}

func TestCronSpokeForwardPushOnlyOverlap(t *testing.T) {
	var pushReads atomic.Int32
	f := daemontest.NewCronForwardFixture(t, func(f *daemontest.CronForwardFixture, cfg *httpd.Config) {
		enrollment := daemontest.CreateClaimEnrollment(t, f.Hub, f.Hp.ID, f.Spoke.DB.InstanceUID(), "push")
		f.Credential.Token = enrollment.Token
		f.Credential.Capabilities = "push"
		require.NoError(t, config.WriteFederationCredential(f.Sp.UID, f.Credential))
		cfg.FederationPushPending = func(ctx context.Context, b db.FederationBinding, c config.FederationCredential) error {
			client, err := federation.NewClient(ctx, c.HubURL, c.Token, clientpkg.Opts{})
			if err != nil {
				return err
			}
			store := &overlappingPushStore{Storage: f.Spoke.DB, arrivals: make(chan struct{}, 2), proceed: make(chan struct{})}
			results := make(chan error, 2)
			go func() { results <- federation.PushDirectSpoke(ctx, store, b, c.HubProjectID, client) }()
			select {
			case <-store.arrivals:
			case <-ctx.Done():
				return ctx.Err()
			}
			// A concurrent push on the same project joins the active flight
			// instead of issuing a second PendingFederationPushEvents batch.
			go func() { results <- federation.PushDirectSpoke(ctx, store, b, c.HubProjectID, client) }()
			if err := federation.WaitDirectPushWaiterForTest(ctx, f.Spoke.DB.InstanceUID(), b.ProjectID); err != nil {
				close(store.proceed)
				return err
			}
			close(store.proceed)
			for range 2 {
				if err := <-results; err != nil {
					return err
				}
			}
			pushReads.Store(store.reads.Load())
			return nil
		}
	})
	last, err := f.Spoke.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	response, raw := f.Put(t, daemontest.CronHTTPUID(t), "")
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	require.Equal(t, int32(1), pushReads.Load(), "overlapping direct pushes must coalesce into one push flight")
	require.Equal(t, int32(1), f.Writes.Load())
	require.Zero(t, f.Polls.Load(), "push-only authoring must not poll")
	events, err := f.Hub.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.Hp.ID, IssueUID: f.Parent.UID, Types: []string{"issue.created"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1, "overlapping ingest is idempotent")
	require.NoError(t, f.Spoke.DB.AdvanceFederationPushCursor(t.Context(), f.Sp.ID, last-1))
	binding, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
	require.NoError(t, err)
	require.Equal(t, last, binding.PushCursorEventID, "late acknowledgments must not regress the cursor")
}

func TestCronSpokeForwardPOSTCreate(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	response, raw := daemontest.EnvDoRaw(t, f.Target, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/cron/jobs", f.Sp.ID), map[string]any{"actor": "local-author", "name": "Review", "definition": f.Definition}, nil)
	require.Equalf(t, 201, response.StatusCode, "%s", raw)
	var result api.CronJobResponse
	require.NoError(t, json.Unmarshal(raw, &result.Body))
	require.NotEmpty(t, result.Body.Job.UID)
	require.Equal(t, "tester", result.Body.Job.Author)
	require.Equal(t, f.Sp.ID, result.Body.Job.ProjectID)
	require.Zero(t, result.Body.Job.ID)
	require.Zero(t, result.Body.Job.Revision)
	require.Empty(t, result.Body.Events)
}

func TestCronSpokeForwardPreservesUIDPath(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	uid := daemontest.CronHTTPUID(t)
	response, raw := f.Put(t, uid, "")
	require.Equal(t, 200, response.StatusCode)
	var initial api.CronJobResponse
	require.NoError(t, json.Unmarshal(raw, &initial.Body))
	response, raw = f.Put(t, uid+"?unexpected=query", initial.Body.Job.DefinitionEventUID)
	require.Equalf(t, 400, response.StatusCode, "%s", raw)
	current, err := f.Hub.DB.CronJob(t.Context(), f.Hp.ID, uid)
	require.NoError(t, err)
	require.Equal(t, initial.Body.Job.DefinitionEventUID, current.DefinitionEventUID)
}

// The hub now holds the forwarded write, so the spoke pulls it promptly, but
// only through the binding of the project that forwarded it.
func TestCronSpokeForwardWakesOnlyItsProjectBinding(t *testing.T) {
	wakes := &daemontest.RecordedWakes{}
	f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
		cfg.FederationWakeProject = wakes.Project
		cfg.FederationWake = wakes.All
	})
	response, raw := f.Put(t, daemontest.CronHTTPUID(t), "")
	require.Equalf(t, 200, response.StatusCode, "%s", raw)
	projects, all := wakes.Snapshot()
	assert.Equal(t, []int64{f.Sp.ID}, projects)
	assert.Zero(t, all)
}

// TestCronSpokeRejectsNotifyInputsBeforeForwarding enforces client validation at the spoke.
func TestCronSpokeRejectsNotifyInputsBeforeForwarding(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	f.Definition.Options = []byte(`{"input_values":{"flag":true}}`)
	response, raw := f.Put(t, daemontest.CronHTTPUID(t), "")
	require.Equalf(t, http.StatusBadRequest, response.StatusCode, "%s", raw)
	require.Zero(t, f.Writes.Load())
}

func TestCronSessionObservationRequiresHubFeature(t *testing.T) {
	for _, mode := range []string{"supported", "unreachable", "push disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
				if mode == "unreachable" {
					cfg.FederationHubClient = func(context.Context, config.FederationCredential) (*http.Client, error) {
						return nil, errors.New("unreachable")
					}
				}
			})
			definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
			job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Name: "Review", Actor: "tester", Definition: definition})
			require.NoError(t, err)
			if mode == "push disabled" {
				binding, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
				require.NoError(t, err)
				binding.PushEnabled = false
				_, err = f.Spoke.DB.UpsertFederationBinding(t.Context(), binding)
				require.NoError(t, err)
			}
			id := daemontest.CronHTTPUID(t)
			before, err := f.Spoke.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			body := map[string]any{"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "running", "expected_revision": 0, "summary": map[string]any{"version": 1, "sessions": []map[string]string{{"agent": "claude", "session_id": "00000000-0000-4000-8000-000000000001"}}}}
			response, raw := daemontest.EnvDoRaw(t, f.Target, http.MethodPut, fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, id), body, nil)
			if mode == "supported" {
				require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
				_, err = f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
				require.NoError(t, err)
				return
			}
			if mode == "unreachable" {
				require.Equalf(t, http.StatusServiceUnavailable, response.StatusCode, "%s", raw)
			} else {
				require.Equalf(t, http.StatusConflict, response.StatusCode, "%s", raw)
				require.Contains(t, string(raw), "federated_read_only")
				require.Contains(t, string(raw), "run sessions")
				require.NotContains(t, string(raw), "native recurring")
			}
			_, err = f.Spoke.DB.CronRun(t.Context(), f.Sp.ID, id)
			require.ErrorIs(t, err, db.ErrNotFound)
			after, err := f.Spoke.DB.MaxEventID(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestCronSessionFreeObservationsContinueWhenHubUnavailable(t *testing.T) {
	var unavailable atomic.Bool
	f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
		original := cfg.FederationHubClient
		cfg.FederationHubClient = func(ctx context.Context, credential config.FederationCredential) (*http.Client, error) {
			if unavailable.Load() {
				return nil, errors.New("unavailable")
			}
			return original(ctx, credential)
		}
	})
	definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Name: "Review", Actor: "tester", Definition: definition})
	require.NoError(t, err)
	body := map[string]any{"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "running", "expected_revision": 0, "summary": map[string]any{"version": 1, "sessions_incomplete": true}}
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, daemontest.CronHTTPUID(t))
	response, raw := daemontest.EnvDoRaw(t, f.Target, http.MethodPut, path, body, nil)
	require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
	unavailable.Store(true)
	body["expected_revision"] = 1
	body["summary"] = map[string]any{"version": 1}
	response, raw = daemontest.EnvDoRaw(t, f.Target, http.MethodPut, path, body, nil)
	require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
	var result api.ObserveCronRunResponse
	require.NoError(t, json.Unmarshal(raw, &result.Body))
	require.Nil(t, result.Body.Run.Summary.SessionsIncomplete)
	body["expected_revision"] = 0
	path = fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, daemontest.CronHTTPUID(t))
	response, raw = daemontest.EnvDoRaw(t, f.Target, http.MethodPut, path, body, nil)
	require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
}

// cronObservationGateStore stands in for a backend with advisory project locks.
// The coordinator discovers TryAcquireFederationProjectSharedLock through its
// optional backend interface, so the handler's admission is observable without
// scheduling: the lock is held when the local write starts and released only
// after the handler returns.
type cronObservationGateStore struct {
	db.Storage
	held        atomic.Int32
	acquired    atomic.Int32
	heldAtWrite atomic.Int32
}

func (s *cronObservationGateStore) TryAcquireFederationProjectSharedLock(context.Context, int64) (func(), bool, error) {
	s.acquired.Add(1)
	s.held.Add(1)
	var once sync.Once
	return func() { once.Do(func() { s.held.Add(-1) }) }, true, nil
}

func (s *cronObservationGateStore) ObserveCronRun(ctx context.Context, in db.ObserveCronRun) (db.CronRunObservationResult, error) {
	s.heldAtWrite.Store(s.held.Load())
	return s.Storage.ObserveCronRun(ctx, in)
}

func TestCronSessionObservationHoldsFederationAdmission(t *testing.T) {
	var guarded *cronObservationGateStore
	f := daemontest.NewCronForwardFixture(t, func(_ *daemontest.CronForwardFixture, cfg *httpd.Config) {
		guarded = &cronObservationGateStore{Storage: cfg.DB}
		guarded.heldAtWrite.Store(-1)
		cfg.DB = guarded
	})
	definition := cron.JobDefinition{Version: 1, Kind: "job", Trigger: cron.Trigger{Kind: "manual"}, Action: cron.Action{Kind: "execute", Prompt: "Review"}, Issue: &cron.IssuePolicy{Kind: "per-run", Title: "Review"}, Overlap: "forbid", Catchup: "skip"}
	job, _, err := f.Spoke.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: f.Sp.ID, Name: "Review", Actor: "tester", Definition: definition})
	require.NoError(t, err)
	body := map[string]any{"actor": "tester", "job_uid": job.UID, "definition_event_uid": job.DefinitionEventUID, "status": "running", "expected_revision": 0, "summary": map[string]any{"version": 1, "sessions_incomplete": true}}
	path := fmt.Sprintf("/api/v1/projects/%d/cron/runs/%s", f.Sp.ID, daemontest.CronHTTPUID(t))
	response, raw := daemontest.EnvDoRaw(t, f.Target, http.MethodPut, path, body, nil)
	require.Equalf(t, http.StatusOK, response.StatusCode, "%s", raw)
	require.EqualValues(t, 1, guarded.acquired.Load(), "a session-bearing observation must take the federation admission")
	require.EqualValues(t, 1, guarded.heldAtWrite.Load(), "federation admission must be held when the write starts")
	require.Zero(t, guarded.held.Load(), "federation admission must be released after the request")
}
