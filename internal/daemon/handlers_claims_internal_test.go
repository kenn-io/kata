package daemon

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	katauid "go.kenn.io/kata/internal/uid"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/stacktest"
)

func TestBoundSpokeClaimPrincipalPreservesLocalOwnerIdentity(t *testing.T) {
	binding := db.FederationBinding{Role: db.FederationRoleSpoke, Actor: "spoke-actor"}
	first := boundSpokeClaimPrincipal(binding, db.ClaimPrincipal{
		Holder: hostClaimHolder("user-one"), ClientKind: "cli", AuthenticatedHost: true,
	}, "local-instance")
	second := boundSpokeClaimPrincipal(binding, db.ClaimPrincipal{
		Holder: hostClaimHolder("user-two"), ClientKind: "cli", AuthenticatedHost: true,
	}, "local-instance")

	assert.Equal(t, "spoke-actor", first.Holder)
	assert.Equal(t, "spoke-actor", second.Holder)
	assert.NotEqual(t, first.ClientKind, second.ClientKind)
}

func TestBoundSpokeClaimPrincipalKeepsLegacyClientIdentity(t *testing.T) {
	binding := db.FederationBinding{Role: db.FederationRoleSpoke, Actor: "spoke-actor"}
	for _, holder := range []string{"local-worker", "host:worker"} {
		legacy := boundSpokeClaimPrincipal(binding, db.ClaimPrincipal{
			Holder: holder, ClientKind: "cli",
		}, "local-instance")

		assert.Equal(t, "spoke-actor", legacy.Holder)
		assert.Equal(t, "cli", legacy.ClientKind)
	}
}

func TestApplyForwardedPendingClaimResponsePreservesCachedLease(t *testing.T) {
	ctx := t.Context()
	store := openClaimGateHelperDB(t)
	project, issue := createClaimGateHelperIssue(t, store)
	now := time.Now().UTC()
	claimUID := newClaimGateHelperUID(t)
	holder := db.ClaimPrincipal{
		HolderInstanceUID: store.InstanceUID(), Holder: "competing-agent", ClientKind: "cli",
	}
	claim := &db.IssueClaim{
		ClaimUID: claimUID, ProjectID: project.ID, IssueID: issue.ID, IssueUID: issue.UID,
		Holder: holder.Holder, HolderInstanceUID: holder.HolderInstanceUID,
		ClientKind: holder.ClientKind, ClaimKind: "hard", AcquiredAt: now,
		Revision: 1, UpdatedAt: now,
	}
	require.NoError(t, store.ApplyClaimStatus(ctx, project.ID, issue.UID, db.ClaimStatus{
		Held: true, Holder: holder, Claim: claim, HubNow: now,
	}))

	err := applyForwardedClaimAction(ctx, store, project.ID, issue.ShortID,
		api.ClaimActionResponseBody{
			Pending: true,
			Holder:  api.ClaimPrincipalOut{HolderInstanceUID: "pending-leaf", Holder: "requesting-agent", ClientKind: "cli"},
		}, true)
	require.NoError(t, err)

	status, err := store.ClaimStatusReadOnly(ctx, project.ID, issue.UID, now)
	require.NoError(t, err)
	require.True(t, status.Held, "a queued acquire is not an authoritative no-lease status")
	require.NotNil(t, status.Claim)
	assert.Equal(t, claimUID, status.Claim.ClaimUID)
}

func TestNewClaimHubClientHonorsTrustedPrivateNetwork(t *testing.T) {
	t.Setenv("KATA_TRUST_PRIVATE_NETWORK", "1")

	client, err := newClaimHubClient(t.Context(), "http://100.64.0.5:7787", "enrollment-token", false, nil)

	require.NoError(t, err)
	require.NotNil(t, client)
	assert.Equal(t, "http://100.64.0.5:7787", client.baseURL)
}

func TestNewClaimHubClientHonorsAllowInsecureHostnameOptIn(t *testing.T) {
	client, err := newClaimHubClient(t.Context(), "http://tailnet-hub.internal:7787", "enrollment-token", true, nil)

	require.NoError(t, err)
	require.NotNil(t, client)
	assert.Equal(t, "http://tailnet-hub.internal:7787", client.baseURL)
}

func TestClaimHubClientNormalizesDeprecatedClaimFields(t *testing.T) {
	legacyClaim := &api.IssueClaimOut{
		ClaimUID: "01HZNQ7VFPK1XGD8R5MABCD4EF",
		IssueUID: "01HZNQ7VFPK1XGD8R5MABCD4EG",
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(api.ClaimStatusBody{Held: true, Claim: legacyClaim})
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(api.ClaimActionResponseBody{Granted: true, Claim: legacyClaim})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(hub.Close)

	client, err := newClaimHubClient(t.Context(), hub.URL, "enrollment-token", false, nil)
	require.NoError(t, err)

	actions := []struct {
		name string
		call func() (api.ClaimActionResponseBody, error)
	}{
		{"acquire", func() (api.ClaimActionResponseBody, error) {
			return client.AcquireClaim(t.Context(), 42, "ABC", api.ClaimActionBody{})
		}},
		{"renew", func() (api.ClaimActionResponseBody, error) {
			return client.RenewClaim(t.Context(), 42, "ABC", api.ClaimActionBody{})
		}},
		{"release", func() (api.ClaimActionResponseBody, error) {
			return client.ReleaseClaim(t.Context(), 42, "ABC", api.ClaimActionBody{})
		}},
	}
	for _, action := range actions {
		t.Run(action.name, func(t *testing.T) {
			body, err := action.call()
			require.NoError(t, err)
			assert.Equal(t, legacyClaim, body.Lease)
			assert.Equal(t, legacyClaim, body.Claim)
		})
	}

	status, err := client.ClaimStatus(t.Context(), 42, "ABC")
	require.NoError(t, err)
	assert.Equal(t, legacyClaim, status.Lease)
	assert.Equal(t, legacyClaim, status.Claim)
}

func TestClaimHubClientUsesUnixRuntimeForKataInvalid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets unsupported on windows")
	}
	tmp, err := os.MkdirTemp("/tmp", "kata-claim-unix-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("KATA_HOME", tmp)
	t.Setenv("KATA_DB", filepath.Join(tmp, "kata.db"))
	t.Setenv("TMPDIR", tmp)
	ns, err := daemonruntime.NewNamespace()
	require.NoError(t, err)
	require.NoError(t, ns.EnsureDirs())
	sock := filepath.Join(ns.SocketDir, "daemon.sock")
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	var gotPath string
	var gotAuth string
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/ping":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":      true,
					"service": "kata",
					"version": "test",
					"pid":     os.Getpid(),
				})
			case "/api/v1/projects/42/issues/ABC/lease/actions/acquire":
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				_ = json.NewEncoder(w).Encode(api.ClaimActionResponseBody{Granted: true})
			default:
				http.NotFound(w, r)
			}
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	// t.Context() is already canceled when cleanup runs.
	t.Cleanup(func() { _ = srv.Shutdown(context.WithoutCancel(t.Context())) })
	_, err = (kitdaemon.RuntimeStore{Dir: ns.DataDir}).Write(kitdaemon.RuntimeRecord{
		PID:       os.Getpid(),
		Network:   "unix",
		Address:   sock,
		Metadata:  map[string]string{"db_path": filepath.Join(tmp, "kata.db")},
		StartedAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	client, err := newClaimHubClient(t.Context(), "http://kata.invalid", "enrollment-token", false, nil)
	require.NoError(t, err)
	_, err = client.AcquireClaim(t.Context(), 42, "ABC", api.ClaimActionBody{})

	require.NoError(t, err)
	assert.Equal(t, "/api/v1/projects/42/issues/ABC/lease/actions/acquire", gotPath)
	assert.Equal(t, "Bearer enrollment-token", gotAuth)
}

// A forwarded no-op must uphold the claim response contract in the Go
// response object itself: events is a required array, so the construction
// path normalizes a nil slice (a hub body with no events) to the empty
// array rather than relying on the encoder's nil-slice rendering.
func TestApplyForwardedAssignmentClaimNoOpNormalizesEmptyEvents(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "claim target",
		Author:    "tester",
	})
	require.NoError(t, err)

	// A hub no-op carries no events, so forwarded Events decodes nil just
	// like an absent or null JSON array would.
	response, err := applyForwardedAssignmentClaim(ctx, ServerConfig{DB: store}, project.ID, issue.UID, api.ClaimResponseBody{Changed: false})
	require.NoError(t, err)
	require.False(t, response.Body.Changed)
	require.Nil(t, response.Body.Event)
	require.NotNil(t, response.Body.Events, "events is a required array: nil must be normalized at the response boundary")
	require.Empty(t, response.Body.Events)

	// encoding/json v1 renders a nil slice as null, so the response object
	// must carry the empty array itself even outside the daemon's JSON v2
	// writer.
	raw, err := json.Marshal(response.Body)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"events":[]`)
}

// Embedding the storage interface hides optional materialization methods,
// exercising the fallback used by stores without scoped materialization.
type fullMaterializationOnly struct{ db.Storage }

func TestApplyForwardedAssignmentClaimScopesMaterializationAndRetry(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	peerProject, err := store.CreateProject(ctx, "example-peer")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim target", Author: "tester"})
	require.NoError(t, err)
	sibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "untouched", Author: "tester"})
	require.NoError(t, err)
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: peerProject.ID, Title: "peer", Author: "tester"})
	require.NoError(t, err)
	_, _, err = store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "related", Author: "tester"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromUID: issue.UID, ToUID: peer.UID, Actor: "tester"})
	require.NoError(t, err)
	for _, p := range []db.Project{project, peerProject} {
		_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: p.ID, HubProjectUID: p.UID, Enabled: true})
		require.NoError(t, err)
	}
	links, err := store.LinksByIssue(ctx, issue.ID)
	require.NoError(t, err)
	require.Len(t, links, 1)
	hub := "01HZNQ7VFPK1XGD8R5MABCD4EH"
	update := forwardedHubWireEvent(t, project, sibling.UID, "issue.updated", "tester", hub, 9_000_000_000_000, `{"title":"unprojected"}`)
	inserted, err := store.InsertRemoteEvent(ctx, project.ID, remoteEventFromStoredEvent(update))
	require.NoError(t, err)
	require.True(t, inserted)
	assigned := forwardedHubWireEvent(t, project, issue.UID, "issue.assigned", "tester", hub, 9_000_000_000_001, `{"owner":"worker","assignment_expires_on":"2026-11-03T04:00:00.000Z","updated_at":"2026-11-03T03:00:00.000Z"}`)
	// Simulate interruption after insertion but before materialization.
	inserted, err = store.InsertRemoteEvent(ctx, project.ID, remoteEventFromStoredEvent(assigned))
	require.NoError(t, err)
	require.True(t, inserted)
	forwarded := api.ClaimResponseBody{Changed: true, Events: []db.Event{assigned}}
	for range 2 {
		response, err := applyForwardedAssignmentClaim(ctx, ServerConfig{DB: store}, project.ID, issue.UID, forwarded)
		require.NoError(t, err)
		require.NotNil(t, response.Body.Issue.Owner)
		require.Equal(t, "worker", *response.Body.Issue.Owner)
		require.NotNil(t, response.Body.Issue.AssignmentExpiresOn)
		got, err := store.IssueByUID(ctx, sibling.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		assert.Equal(t, "untouched", got.Title)
		gotLinks, err := store.LinksByIssue(ctx, issue.ID)
		require.NoError(t, err)
		assert.Equal(t, links, gotLinks)
	}
	_, err = applyForwardedAssignmentClaim(ctx, ServerConfig{DB: fullMaterializationOnly{store}}, project.ID, issue.UID, forwarded)
	require.NoError(t, err)
	got, err := store.IssueByUID(ctx, sibling.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "unprojected", got.Title, "stores without scoped materialization must keep the full rebuild")
}

func TestApplyForwardedAssignmentClaimFollowsMovedIssueProject(t *testing.T) {
	ctx := t.Context()
	hub, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	spoke, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })

	hubSource, err := hub.CreateProject(ctx, "example-source")
	require.NoError(t, err)
	hubTarget, err := hub.CreateProject(ctx, "example-target")
	require.NoError(t, err)
	issueUID, err := katauid.New()
	require.NoError(t, err)
	hubIssue, created, err := hub.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubSource.ID, UID: issueUID, Title: "claim after move", Author: "worker",
	})
	require.NoError(t, err)
	for _, project := range []db.Project{hubSource, hubTarget} {
		_, err := hub.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
	}

	// The local source's numeric ID matches the hub destination's ID. Routing
	// the response by the original project ID would therefore read the wrong
	// project even though the envelopes identify the destination by UID.
	_, err = spoke.CreateProject(ctx, "example-leading-project")
	require.NoError(t, err)
	localSource, err := spoke.CreateProjectWithUID(ctx, "spoke-source", hubSource.UID)
	require.NoError(t, err)
	localTarget, err := spoke.CreateProjectWithUID(ctx, "spoke-target", hubTarget.UID)
	require.NoError(t, err)
	for _, pair := range []struct {
		local db.Project
		hub   db.Project
	}{{localSource, hubSource}, {localTarget, hubTarget}} {
		_, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: pair.local.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: pair.hub.ID,
			HubProjectUID: pair.hub.UID, Actor: "worker", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	_, err = spoke.InsertRemoteEvent(ctx, localSource.ID, remoteEventFromStoredEvent(created))
	require.NoError(t, err)
	require.NoError(t, spoke.MaterializeFederatedProject(ctx, localSource.ID))
	localIssue, err := spoke.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, localSource.ID, localIssue.ProjectID, "the spoke has not pulled the hub move yet")

	moved, err := hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: hubIssue.ID, FromProjectID: hubSource.ID, ToProjectID: hubTarget.ID,
		IfMatchRev: hubIssue.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Event)
	inserted, err := spoke.InsertRemoteEvent(ctx, localTarget.ID, remoteEventFromStoredEvent(*moved.Event))
	require.NoError(t, err)
	require.True(t, inserted)
	require.NoError(t, spoke.MaterializeFederatedProject(ctx, localTarget.ID))
	movedIssue, err := spoke.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, localTarget.ID, movedIssue.ProjectID)
	assigned := forwardedHubWireEvent(t, hubTarget, issueUID, "issue.assigned", "worker", hub.InstanceUID(),
		moved.Event.HLCPhysicalMS+1,
		`{"owner":"worker","assignment_expires_on":"2026-11-03T04:00:00.000Z","updated_at":"2026-11-03T03:00:00.000Z"}`)
	broadcaster := NewEventBroadcaster()
	targetEvents := broadcaster.Subscribe(SubFilter{ProjectID: localTarget.ID})
	defer targetEvents.Unsub()

	response, err := applyForwardedAssignmentClaim(ctx, ServerConfig{DB: spoke, Broadcaster: broadcaster},
		localSource.ID, issueUID, api.ClaimResponseBody{
			Changed: true, Events: []db.Event{assigned},
		})
	require.NoError(t, err)
	require.Equal(t, localTarget.ID, response.Body.Issue.ProjectID,
		"forwarded assignment routing must use the moved issue's current project")
	require.Len(t, response.Body.Events, 1)
	assert.Equal(t, assigned.UID, response.Body.Events[0].UID)
	got := receiveInternalMsg(t, targetEvents.Ch, "current project assignment broadcast")
	require.NotNil(t, got.Event)
	assert.Equal(t, assigned.UID, got.Event.UID)
}

func TestApplyForwardedAssignmentClaimReplaysMove(t *testing.T) {
	ctx := t.Context()
	hub, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	spoke, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "spoke.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })

	hubSource, err := hub.CreateProject(ctx, "example-source")
	require.NoError(t, err)
	hubTarget, err := hub.CreateProject(ctx, "example-target")
	require.NoError(t, err)
	issueUID, err := katauid.New()
	require.NoError(t, err)
	hubIssue, created, err := hub.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubSource.ID, UID: issueUID, Title: "claim after move", Author: "worker",
	})
	require.NoError(t, err)
	for _, project := range []db.Project{hubSource, hubTarget} {
		_, err := hub.EnableProjectFederation(ctx, project.ID, "worker")
		require.NoError(t, err)
	}

	// The local source's numeric ID matches the hub destination's ID. Routing
	// the response by the original project ID would therefore read the wrong
	// project even though the envelopes identify the destination by UID.
	_, err = spoke.CreateProject(ctx, "example-leading-project")
	require.NoError(t, err)
	localSource, err := spoke.CreateProjectWithUID(ctx, "spoke-source", hubSource.UID)
	require.NoError(t, err)
	localTarget, err := spoke.CreateProjectWithUID(ctx, "spoke-target", hubTarget.UID)
	require.NoError(t, err)
	for _, pair := range []struct {
		local db.Project
		hub   db.Project
	}{{localSource, hubSource}, {localTarget, hubTarget}} {
		_, err := spoke.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID: pair.local.ID, Role: db.FederationRoleSpoke,
			HubURL: "https://hub.example", HubProjectID: pair.hub.ID,
			HubProjectUID: pair.hub.UID, Actor: "worker", Enabled: true, PushEnabled: true,
		})
		require.NoError(t, err)
	}
	_, err = spoke.InsertRemoteEvent(ctx, localSource.ID, remoteEventFromStoredEvent(created))
	require.NoError(t, err)
	require.NoError(t, spoke.MaterializeFederatedProject(ctx, localSource.ID))
	localIssue, err := spoke.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, localSource.ID, localIssue.ProjectID, "the spoke has not pulled the hub move yet")

	moved, err := hub.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: hubIssue.ID, FromProjectID: hubSource.ID, ToProjectID: hubTarget.ID,
		IfMatchRev: hubIssue.Revision, Actor: "worker",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Event)
	assigned := forwardedHubWireEvent(t, hubTarget, issueUID, "issue.assigned", "worker", hub.InstanceUID(),
		moved.Event.HLCPhysicalMS+1,
		`{"owner":"worker","assignment_expires_on":"2026-11-03T04:00:00.000Z","updated_at":"2026-11-03T03:00:00.000Z"}`)
	broadcaster := NewEventBroadcaster()
	targetEvents := broadcaster.Subscribe(SubFilter{ProjectID: localTarget.ID})
	defer targetEvents.Unsub()

	response, err := applyForwardedAssignmentClaim(ctx, ServerConfig{DB: spoke, Broadcaster: broadcaster},
		localSource.ID, issueUID, api.ClaimResponseBody{
			Changed: true, ReplayEvents: []db.Event{*moved.Event}, Events: []db.Event{assigned},
		})
	require.NoError(t, err)
	require.Equal(t, localTarget.ID, response.Body.Issue.ProjectID,
		"forwarded assignment routing must use the moved issue's current project")
	require.Len(t, response.Body.Events, 1)
	assert.Equal(t, assigned.UID, response.Body.Events[0].UID)
	got := receiveInternalMsg(t, targetEvents.Ch, "replayed move broadcast")
	require.NotNil(t, got.Event)
	assert.Equal(t, moved.Event.UID, got.Event.UID)
	got = receiveInternalMsg(t, targetEvents.Ch, "current project assignment broadcast")
	require.NotNil(t, got.Event)
	assert.Equal(t, assigned.UID, got.Event.UID)
	before, err := spoke.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.NoError(t, spoke.MaterializeFederatedProject(ctx, localTarget.ID))
	after, err := spoke.IssueByUID(ctx, issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// forwardedHubWireEvent builds a hub-side event as the claim response would
// carry it across federation: full payload, hub instance identity, and a valid
// portable content hash so the spoke's insert accepts it.
func forwardedHubWireEvent(
	t *testing.T,
	project db.Project,
	issueUID string,
	eventType, actor, originInstanceUID string,
	physicalMS int64,
	payload string,
) db.Event {
	t.Helper()
	eventUID, err := katauid.New()
	require.NoError(t, err)
	event := db.Event{
		UID: eventUID, OriginInstanceUID: originInstanceUID,
		ProjectID: project.ID, ProjectUID: project.UID, ProjectName: project.Name,
		IssueUID: &issueUID, Type: eventType, Actor: actor,
		HLCPhysicalMS: physicalMS, HLCCounter: 2, Payload: payload,
		CreatedAt: time.Date(2026, 5, 23, 12, 0, 0, 0, time.UTC),
	}
	event.ContentHash, err = db.EventContentHash(db.EventHashInput{
		UID: event.UID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName,
		IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		HLCCounter: event.HLCCounter,
		CreatedAt:  event.CreatedAt.UTC().Format(db.EventTimestampFormat),
		Payload:    jsontext.Value(event.Payload),
	})
	require.NoError(t, err)
	return event
}

// An issue-scoped caller reading a forwarded assignment response must see the
// same typed safe projection every other scoped response applies: out-of-scope
// events drop, hub infrastructure identity (origin instance UID and content
// hash) redacts. The raw events still publish so mirror SSE subscribers and
// hooks keep their durable form; shipped middleware already rejects scoped
// tokens on spokes, so this seam test exercises the response projection only.
func TestApplyForwardedAssignmentClaimProjectsScopedResponseAndPublishesRaw(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	root, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "scoped claim target", Author: "tester",
	})
	require.NoError(t, err)
	sibling, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID, Title: "outside subtree", Author: "tester",
	})
	require.NoError(t, err)
	// The seam runs on a spoke mirror: materialization needs the binding row.
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: "https://hub.example", HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 1, Enabled: true,
	})
	require.NoError(t, err)

	hubInstanceUID := "01HZNQ7VFPK1XGD8R5MABCD4EH"
	assigned := forwardedHubWireEvent(t, project, root.UID, "issue.assigned", "tester", hubInstanceUID, 500,
		`{"owner":"tester","assignment_expires_on":"2026-05-23T13:00:00.000Z","updated_at":"2026-05-23T12:05:00.000Z"}`)
	siblingUpdated := forwardedHubWireEvent(t, project, sibling.UID, "issue.updated", "tester", hubInstanceUID, 501,
		`{"title":"sibling title","updated_at":"2026-05-23T12:05:01.000Z"}`)
	forwarded := api.ClaimResponseBody{
		Changed: true,
		Events:  []db.Event{assigned, siblingUpdated},
	}

	broadcaster := NewEventBroadcaster()
	sub := broadcaster.Subscribe(SubFilter{ProjectID: project.ID})
	defer sub.Unsub()

	scopedCtx := WithPrincipal(ctx, Principal{
		Kind: PrincipalDBToken,
		Scope: &db.APITokenScope{
			Kind: db.APITokenScopeIssueSubtree, ProjectUID: project.UID, RootIssueUID: root.UID,
		},
	})
	response, err := applyForwardedAssignmentClaim(scopedCtx, ServerConfig{DB: store, Broadcaster: broadcaster},
		project.ID, root.UID, forwarded)
	require.NoError(t, err)

	// The out-of-subtree event drops and the surviving event loses hub
	// infrastructure identity.
	require.Len(t, response.Body.Events, 1)
	projected := response.Body.Events[0]
	assert.Equal(t, assigned.UID, projected.UID)
	assert.Equal(t, "issue.assigned", projected.Type)
	assert.Empty(t, projected.OriginInstanceUID, "scoped responses must not carry the hub instance UID")
	assert.Empty(t, projected.ContentHash, "scoped responses must not carry portable event hashes")
	require.NotNil(t, response.Body.Event)
	assert.Equal(t, projected.UID, response.Body.Event.UID)

	// Publishing remains raw: mirror subscribers receive every inserted event
	// with its durable payload and hub identity intact.
	first := receiveInternalMsg(t, sub.Ch, "raw assigned broadcast")
	require.NotNil(t, first.Event)
	assert.Equal(t, assigned.UID, first.Event.UID)
	assert.Equal(t, hubInstanceUID, first.Event.OriginInstanceUID)
	assert.Equal(t, assigned.Payload, first.Event.Payload)
	second := receiveInternalMsg(t, sub.Ch, "raw sibling broadcast")
	require.NotNil(t, second.Event)
	assert.Equal(t, siblingUpdated.UID, second.Event.UID)
	assert.Equal(t, hubInstanceUID, second.Event.OriginInstanceUID)

	// An unscoped caller keeps the raw response shape: both events, hub
	// identity intact.
	unscoped, err := applyForwardedAssignmentClaim(ctx, ServerConfig{DB: store, Broadcaster: NewEventBroadcaster()},
		project.ID, root.UID, forwarded)
	require.NoError(t, err)
	require.Len(t, unscoped.Body.Events, 2)
	assert.Equal(t, hubInstanceUID, unscoped.Body.Events[0].OriginInstanceUID)
	assert.Equal(t, hubInstanceUID, unscoped.Body.Events[1].OriginInstanceUID)
}

func receiveInternalMsg(t *testing.T, ch <-chan StreamMsg, label string) StreamMsg {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(2 * time.Second):
		stacktest.Dump(t)
		t.Fatalf("%s: did not receive within timeout", label)
		return StreamMsg{}
	}
}

// The forwarded claim answers with the issue reloaded after the replica
// materialized. That reload is recorded like every issue read, so the final
// access recheck withholds it from a member who lost the project.
func TestApplyForwardedAssignmentClaimRecordsReloadedIssue(t *testing.T) {
	ctx := t.Context()
	store, err := sqlitestore.Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim target", Author: "tester"})
	require.NoError(t, err)
	revision, err := store.ProjectAccessRevision(ctx)
	require.NoError(t, err)
	decision := &ProjectAccessDecision{Actor: "member", ProjectUIDs: []string{project.UID}, PolicyRevision: revision, store: store}
	requestCtx := db.WithExposedIssues(context.WithValue(ctx, projectAccessContextKey{}, decision))

	_, err = applyForwardedAssignmentClaim(requestCtx, ServerConfig{DB: store}, project.ID, issue.UID, api.ClaimResponseBody{Changed: false})
	require.NoError(t, err)
	require.Contains(t, db.ExposedIssues(requestCtx), issue.ID, "the reload is recorded for the release recheck")
	require.NoError(t, decision.revalidateRelease(requestCtx), "an unchanged membership releases the reload")

	team, _, err := store.CreateTeam(ctx, "reviewers", "admin")
	require.NoError(t, err)
	_, _, err = store.SetProjectAccessPolicy(ctx, db.ProjectAccessPolicy{ProjectUID: project.UID, Visibility: "teams", TeamUIDs: []string{team.UID}}, "admin")
	require.NoError(t, err)
	require.ErrorContains(t, decision.revalidateRelease(requestCtx), "not found", "a project the member lost withholds the reloaded issue")
}
