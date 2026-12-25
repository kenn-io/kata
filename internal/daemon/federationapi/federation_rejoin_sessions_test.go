package federationapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/replica"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationcoord"
)

type signaledProjectLockStore struct {
	daemontest.StorageWithTx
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

// Pull-only and relay rejoins never enter the adoption preflight because
// ensureFederationReplicaState skips them at its outer direct-push gate (the
// inner gate in preflightFederationAdoption needs AttachEmpty, which these
// rows do not set); a session-free rejoin enters it but finds nothing to probe for.
func TestRejoinOuterPushGateOrSessionFreeDoesNotProbeMetadata(t *testing.T) {
	for _, mode := range []string{"session-free", "pull-only", "relay"} {
		t.Run(mode, func(t *testing.T) {
			store := daemontest.OpenReplicaServiceStore(t)
			project, err := store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaHubProjectUID)
			require.NoError(t, err)
			daemontest.AdoptionRun(t, store, project, mode != "session-free")
			params := daemontest.RejoinParams(project, "http://hub.example")
			switch mode {
			case "relay":
				params = daemontest.RelayReplicaParams(t, store)
				params.ProjectName = project.Name
			case "pull-only":
				params.PushEnabled = false
			}
			var calls atomic.Int32
			params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) {
				calls.Add(1)
				return nil, fmt.Errorf("unexpected metadata request")
			}
			_, err = replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, params)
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
			store := daemontest.OpenReplicaServiceStore(t)
			var project db.Project
			var err error
			var params replica.EnsureFederationReplicaParams
			if mode == "adopt" {
				project, err = store.CreateProject(t.Context(), "spoke-project")
				require.NoError(t, err)
				params = daemontest.AdoptionParams(project, "http://hub.example")
			} else {
				project, err = store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaHubProjectUID)
				require.NoError(t, err)
				params = daemontest.RejoinParams(project, "http://hub.example")
			}
			wrapped := &signaledProjectLockStore{StorageWithTx: store, entered: make(chan struct{})}
			release, err := federationcoord.BeginSync(t.Context(), "other-process-"+federationcoord.Key(store.InstanceUID(), project.ID), wrapped, project.ID)
			require.NoError(t, err)
			t.Cleanup(release)
			done := make(chan error, 1)
			go func() {
				_, e := replica.EnsureFederationReplica(t.Context(), wrapped, daemontest.NewReplicaCredentialStore(), nil, params)
				done <- e
			}()
			select {
			case err := <-done:
				t.Fatalf("%s completed while observation held admission: %v", mode, err)
			case <-wrapped.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("replica service did not reach the project lock")
			}
			daemontest.AdoptionRun(t, store, project, true)
			release()
			select {
			case err := <-done:
				require.ErrorIs(t, err, replica.ErrFederationReplicaHubUnavailable, "the preflight must inspect the observation committed before admission released")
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
			store := daemontest.OpenReplicaServiceStore(t)
			var project db.Project
			var err error
			if mode == "adopt" {
				project, err = store.CreateProject(t.Context(), "spoke-project")
			} else {
				project, err = store.CreateProjectWithUID(t.Context(), "spoke-project", daemontest.ReplicaHubProjectUID)
			}
			require.NoError(t, err)
			daemontest.AdoptionRun(t, store, project, true)
			entered, resume := make(chan struct{}), make(chan struct{})
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(entered)
				<-resume
				w.Header().Set(feddb.EventFeaturesHeader, feddb.SupportedEventFeatures)
				_, _ = fmt.Fprintf(w, `{"project_id":42,"project_uid":%q}`, daemontest.ReplicaHubProjectUID)
			}))
			t.Cleanup(hub.Close)
			params := daemontest.AdoptionParams(project, hub.URL)
			if mode == "rejoin" {
				params = daemontest.RejoinParams(project, hub.URL)
			}
			params.HubClientFactory = func(context.Context, config.FederationCredential) (*http.Client, error) { return hub.Client(), nil }
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_, e := replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, params)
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
			other := daemontest.ReplicaServiceParams()
			other.HubProjectUID = "00000000000000000000000009"
			other.ProjectName = "other-project"
			other.HubProjectID = 43
			other.Credential.HubProjectID = 43
			completed := make(chan error, 1)
			go func() {
				_, e := replica.EnsureFederationReplica(t.Context(), store, daemontest.NewReplicaCredentialStore(), nil, other)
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

func requireRetainedObservationsPushed(t *testing.T, f *daemontest.CronForwardFixture) {
	t.Helper()
	binding, err := f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
	require.NoError(t, err)
	pending, err := f.Spoke.DB.PendingFederationPushEvents(t.Context(), f.Sp.ID, f.Spoke.DB.InstanceUID(), 0, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NoError(t, federation.SyncFederationOnce(t.Context(), f.Spoke.DB, binding, f.Credential))
	binding, err = f.Spoke.DB.FederationBindingByProject(t.Context(), f.Sp.ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, binding.PushCursorEventID, pending[len(pending)-1].ID)
	hubEvents, err := f.Hub.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: f.Hp.ID, Limit: 100})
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
// The refusal on an unsupporting hub shares this credential selection and is
// covered by TestRejoinRetainedSessionFeatures and the adoption preflight tests.
func TestRejoinEmptyTokenUsesSavedCredential(t *testing.T) {
	f := daemontest.NewCronForwardFixture(t, nil)
	_, err := f.Spoke.DB.LeaveFederationReplica(t.Context(), f.Sp.ID)
	require.NoError(t, err)
	daemontest.AdoptionRunAs(t, f.Spoke.DB, f.Sp, true, f.Credential.Actor)
	params := daemontest.RejoinParams(f.Sp, f.Credential.HubURL)
	params.HubProjectID = f.Hp.ID
	params.Credential = f.Credential
	params.Credential.Token = ""
	params.ReplayHorizonEventID = 1
	credentials := daemontest.NewReplicaCredentialStore()
	credentials.Put(f.Sp.UID, f.Credential)
	calls := 0
	params.HubClientFactory = func(ctx context.Context, c config.FederationCredential) (*http.Client, error) {
		calls++
		require.Equal(t, f.Credential, c)
		return federation.CredentialHTTPClient(ctx, c)
	}
	_, err = replica.EnsureFederationReplica(t.Context(), f.Spoke.DB, credentials, nil, params)
	require.NoError(t, err)
	requireRetainedObservationsPushed(t, f)
	require.Equal(t, 1, calls)
	credential, found, err := credentials.FederationCredential(t.Context(), f.Sp.UID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, f.Credential, credential)
	require.Zero(t, credentials.StoreCalls)
	require.Zero(t, credentials.RekeyCalls)
}
