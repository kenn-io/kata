package daemon_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/uid"
)

type StorageWithTx interface {
	db.Storage
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}
type countingPushStore struct {
	StorageWithTx
	calls int
}

func (s *countingPushStore) PendingFederationPushEvents(ctx context.Context, projectID int64, origin string, afterID int64, limit int) ([]db.Event, error) {
	s.calls++
	return s.StorageWithTx.PendingFederationPushEvents(ctx, projectID, origin, afterID, limit)
}

type signaledProjectLockStore struct {
	StorageWithTx
	lock    sync.RWMutex
	entered chan struct{}
}

func (s *signaledProjectLockStore) AcquireFederationProjectSharedLock(context.Context, int64) (func(), error) {
	s.lock.RLock()
	return s.lock.RUnlock, nil
}
func (s *signaledProjectLockStore) AcquireFederationProjectExclusiveLock(context.Context, int64) (func(), error) {
	close(s.entered)
	s.lock.Lock()
	return s.lock.Unlock, nil
}

func rejoinParams(project db.Project, endpoint string) daemon.EnsureFederationReplicaParams {
	p := adoptionParams(project, endpoint)
	p.AdoptExisting = false
	p.HubProjectUID = project.UID
	return p
}

// Rejoin re-offers local-origin history, even after a later summary clears sessions.
func TestRejoinRetainedSessionFeatures(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		for _, tc := range []struct {
			name, features, missing string
			clear, moved            bool
		}{
			{"cleared", db.CronEventFeature, db.CronRunSessionsEventFeature, true, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				projectUID, err := uid.New()
				require.NoError(t, err)
				project, err := store.CreateProjectWithUID(t.Context(), "spoke-"+projectUID, projectUID)
				require.NoError(t, err)
				if tc.moved {
					source, e := store.CreateProject(t.Context(), "source-project")
					require.NoError(t, e)
					issue, _, e := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: source.ID, Title: "Example", Author: "worker"})
					require.NoError(t, e)
					_, e = store.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: project.ID, IfMatchRev: issue.Revision, Actor: "worker"})
					require.NoError(t, e)
				}
				in := adoptionRun(t, store, project, true)
				if tc.clear {
					in.Summary = cron.Summary{Version: 1}
					_, err = store.ObserveCronRun(t.Context(), in)
					require.NoError(t, err)
				}
				before, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				var features atomic.Value
				features.Store(tc.features)
				var gets atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					gets.Add(1)
					w.Header().Set(db.EventFeaturesHeader, features.Load().(string))
					_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, project.UID)
				}))
				t.Cleanup(server.Close)
				params := rejoinParams(project, server.URL)
				params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return server.Client(), nil }
				credentials := newReplicaCredentialStore()
				credentials.put(project.UID, params.Credential)
				counted := &countingPushStore{StorageWithTx: store.(StorageWithTx)}
				if tc.name == "cleared" {
					factory := params.HubClientFactory
					params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) {
						return nil, fmt.Errorf("hub unavailable")
					}
					_, err = daemon.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
					require.ErrorIs(t, err, daemon.ErrFederationReplicaHubUnavailable)
					params.HubClientFactory = factory
				}
				_, err = daemon.EnsureFederationReplica(t.Context(), counted, credentials, nil, params)
				require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				require.Equal(t, 1, counted.calls, "stop scanning once a session-bearing event is found")
				require.Contains(t, err.Error(), tc.missing)
				require.EqualValues(t, 1, gets.Load())
				current, err := store.ProjectByID(t.Context(), project.ID)
				require.NoError(t, err)
				require.Equal(t, project, current)
				_, err = store.FederationBindingByProject(t.Context(), project.ID)
				require.ErrorIs(t, err, db.ErrNotFound)
				credential, found, err := credentials.FederationCredential(t.Context(), project.UID)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, params.Credential, credential)
				require.Zero(t, credentials.storeCalls)
				require.Zero(t, credentials.rekeyCalls)
				after, err := store.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: project.ID, Limit: 100})
				require.NoError(t, err)
				require.Equal(t, before, after)
				features.Store(db.SupportedEventFeatures)
				result, err := daemon.EnsureFederationReplica(t.Context(), store, credentials, nil, params)
				require.NoError(t, err)
				require.Equal(t, project.UID, result.Project.UID)
				binding, err := store.FederationBindingByProject(t.Context(), project.ID)
				require.NoError(t, err)
				require.True(t, binding.PushEnabled)
				require.Zero(t, binding.PushCursorEventID)
			})
		}
	})
}

func TestRejoinWithoutDirectPushOrSessionsDoesNotProbeMetadata(t *testing.T) {
	for _, mode := range []string{"session-free", "pull-only", "relay"} {
		t.Run(mode, func(t *testing.T) {
			store := openReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", replicaHubProjectUID)
			require.NoError(t, err)
			adoptionRun(t, store, project, mode != "session-free")
			params := rejoinParams(project, "http://hub.example")
			switch mode {
			case "relay":
				params = relayReplicaParams(t, store)
				params.ProjectName = project.Name
			case "pull-only":
				params.PushEnabled = false
			}
			var calls atomic.Int32
			params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) {
				calls.Add(1)
				return nil, fmt.Errorf("unexpected metadata request")
			}
			_, err = daemon.EnsureFederationReplica(t.Context(), store, newReplicaCredentialStore(), nil, params)
			require.NoError(t, err)
			require.Zero(t, calls.Load())
		})
	}
}

// Adoption and rejoin both drain observation admission held by another
// process, then inspect what it committed: the sessions it recorded make the
// preflight reach the hub (no factory here, so the probe reports it
// unavailable). A preflight that ran before the lock would see no sessions and
// succeed.
func TestFederationReplicaWaitsForCommittedObservation(t *testing.T) {
	for _, mode := range []string{"adopt", "rejoin"} {
		t.Run(mode, func(t *testing.T) {
			store := openReplicaServiceStore(t)
			var project db.Project
			var err error
			var params daemon.EnsureFederationReplicaParams
			if mode == "adopt" {
				project, err = store.CreateProject(t.Context(), "spoke-project")
				require.NoError(t, err)
				params = adoptionParams(project, "http://hub.example")
			} else {
				project, err = store.CreateProjectWithUID(t.Context(), "spoke-project", replicaHubProjectUID)
				require.NoError(t, err)
				params = rejoinParams(project, "http://hub.example")
			}
			wrapped := &signaledProjectLockStore{StorageWithTx: store, entered: make(chan struct{})}
			release, err := federationcoord.BeginSync(t.Context(), "other-process-"+federationcoord.Key(store.InstanceUID(), project.ID), wrapped, project.ID)
			require.NoError(t, err)
			t.Cleanup(release)
			done := make(chan error, 1)
			go func() {
				_, e := daemon.EnsureFederationReplica(t.Context(), wrapped, newReplicaCredentialStore(), nil, params)
				done <- e
			}()
			select {
			case err := <-done:
				t.Fatalf("%s completed while observation held admission: %v", mode, err)
			case <-wrapped.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("replica service did not reach the project lock")
			}
			adoptionRun(t, store, project, true)
			release()
			select {
			case err := <-done:
				require.ErrorIs(t, err, daemon.ErrFederationReplicaHubUnavailable, "the preflight must inspect the observation committed before admission released")
			case <-time.After(5 * time.Second):
				t.Fatal("replica service did not proceed after observation")
			}
		})
	}
}

// A blocked hub probe holds the request/rebind admission, so no observation
// starts, but not the process-wide replica mutex, so an unrelated replica
// completes meanwhile.
func TestFederationReplicaProbeHoldsAdmissionOutsideReplicaMutex(t *testing.T) {
	for _, mode := range []string{"adopt", "rejoin"} {
		t.Run(mode, func(t *testing.T) {
			store := openReplicaServiceStore(t)
			var project db.Project
			var err error
			if mode == "adopt" {
				project, err = store.CreateProject(t.Context(), "spoke-project")
			} else {
				project, err = store.CreateProjectWithUID(t.Context(), "spoke-project", replicaHubProjectUID)
			}
			require.NoError(t, err)
			adoptionRun(t, store, project, true)
			entered, resume := make(chan struct{}), make(chan struct{})
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(entered)
				<-resume
				w.Header().Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
				_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, replicaHubProjectUID)
			}))
			t.Cleanup(hub.Close)
			params := adoptionParams(project, hub.URL)
			if mode == "rejoin" {
				params = rejoinParams(project, hub.URL)
			}
			params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return hub.Client(), nil }
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_, e := daemon.EnsureFederationReplica(t.Context(), store, newReplicaCredentialStore(), nil, params)
				done <- e
			}()
			t.Cleanup(func() {
				select {
				case <-resume:
				default:
					close(resume)
				}
				<-finished
			})
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("%s ended before metadata probe: %v", mode, err)
			case <-time.After(5 * time.Second):
				t.Fatal("replica service did not reach metadata probe")
			}
			probeRelease, err := federationcoord.TryBeginSync(t.Context(), federationcoord.Key(store.InstanceUID(), project.ID), store, project.ID)
			if err == nil {
				probeRelease()
			}
			require.ErrorIs(t, err, federationcoord.ErrBusy)
			_, err = store.FederationBindingByProject(t.Context(), project.ID)
			require.ErrorIs(t, err, db.ErrNotFound)
			other := replicaServiceParams()
			other.HubProjectUID = "00000000000000000000000009"
			other.ProjectName = "other-project"
			other.HubProjectID = 43
			other.Credential.HubProjectID = 43
			completed := make(chan error, 1)
			go func() {
				_, e := daemon.EnsureFederationReplica(t.Context(), store, newReplicaCredentialStore(), nil, other)
				completed <- e
			}()
			select {
			case err := <-completed:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("unrelated replica blocked by hub probe")
			}
			close(resume)
			require.NoError(t, <-done)
			_, err = store.FederationBindingByProject(t.Context(), project.ID)
			require.NoError(t, err)
		})
	}
}

func requireRetainedObservationsPushed(t *testing.T, f *cronForwardFixture) {
	t.Helper()
	binding, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
	require.NoError(t, err)
	pending, err := f.spoke.DB.PendingFederationPushEvents(t.Context(), f.sp.ID, f.spoke.DB.InstanceUID(), 0, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), f.spoke.DB, binding, f.credential))
	binding, err = f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, binding.PushCursorEventID, pending[len(pending)-1].ID)
	hubEvents, err := f.hub.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.hp.ID, Limit: 100})
	require.NoError(t, err)
	remote := make(map[string]string, len(hubEvents))
	for _, event := range hubEvents {
		remote[event.UID] = event.Actor
	}
	observations := 0
	for _, local := range pending {
		if local.Type == "cron.run.observed" {
			observations++
			actor, found := remote[local.UID]
			require.Truef(t, found, "retained observation %s was not pushed", local.UID)
			require.Equal(t, local.Actor, actor)
		}
	}
	require.Positive(t, observations)
}

// D24: a rejoin may probe and push with the credential saved under its hub UID.
func TestRejoinEmptyTokenUsesSavedCredential(t *testing.T) {
	for _, compatible := range []bool{true, false} {
		t.Run(fmt.Sprint(compatible), func(t *testing.T) {
			f := newCronForwardFixture(t, nil)
			_, err := f.spoke.DB.LeaveFederationReplica(t.Context(), f.sp.ID)
			require.NoError(t, err)
			adoptionRunAs(t, f.spoke.DB, f.sp, true, f.credential.Actor)
			before, err := f.spoke.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.sp.ID, Limit: 100})
			require.NoError(t, err)
			params := rejoinParams(f.sp, f.credential.HubURL)
			params.HubProjectID = f.hp.ID
			params.Credential = f.credential
			params.Credential.Token = ""
			params.ReplayHorizonEventID = 1
			credentials := newReplicaCredentialStore()
			credentials.put(f.sp.UID, f.credential)
			calls := 0
			params.HubClientFactory = func(ctx context.Context, c config.FederationCredential) (*http.Client, error) {
				calls++
				require.Equal(t, f.credential, c)
				client, e := federation.CredentialHTTPClient(ctx, c)
				if e != nil {
					return nil, e
				}
				transport := client.Transport
				client.Transport = adoptionTransport(func(r *http.Request) (*http.Response, error) {
					response, e := transport.RoundTrip(r)
					if e == nil && !compatible {
						response.Header.Set(db.EventFeaturesHeader, db.CronEventFeature)
					}
					return response, e
				})
				return client, nil
			}
			_, err = daemon.EnsureFederationReplica(t.Context(), f.spoke.DB, credentials, nil, params)
			if !compatible {
				require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				current, e := f.spoke.DB.ProjectByID(t.Context(), f.sp.ID)
				require.NoError(t, e)
				require.Equal(t, f.sp, current)
				_, e = f.spoke.DB.FederationBindingByProject(t.Context(), f.sp.ID)
				require.ErrorIs(t, e, db.ErrNotFound)
				after, e := f.spoke.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.sp.ID, Limit: 100})
				require.NoError(t, e)
				require.Equal(t, before, after)
			} else {
				require.NoError(t, err)
				requireRetainedObservationsPushed(t, f)
			}
			require.Equal(t, 1, calls)
			credential, found, err := credentials.FederationCredential(t.Context(), f.sp.UID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, f.credential, credential)
			require.Zero(t, credentials.storeCalls)
			require.Zero(t, credentials.rekeyCalls)
		})
	}
}
