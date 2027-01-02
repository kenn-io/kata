package federation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
)

type failingPushSuccessStore struct{ db.Storage }

func (s failingPushSuccessStore) RecordFederationSyncPushSuccess(context.Context, int64, time.Time) error {
	return errors.New("push status unavailable")
}

// repeatedAdoptionCopy is another Kata home that holds its own copy of an
// issue the hub project may already hold, and adopts its project into the hub.
type repeatedAdoptionCopy struct {
	env       *testenv.Env
	projectID int64
	creds     config.FederationCredential
}

func newRepeatedAdoptionCopy(t *testing.T, hub *testenv.Env, hubProject db.Project, issueUID, title, comment string, updatedAt time.Time) repeatedAdoptionCopy {
	t.Helper()
	ctx := t.Context()
	env := testenv.New(t)
	local, err := env.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, UID: issueUID, Title: title, Author: "worker"})
	require.NoError(t, err)
	_, _, err = env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: comment})
	require.NoError(t, err)
	// The copy's updated_at is what the hub compares, so pin it.
	_, err = env.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`, updatedAt.UTC().Format(db.EventTimestampFormat), issue.ID)
	require.NoError(t, err)

	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: env.DB.InstanceUID(), ProjectID: &hubProject.ID,
		Capabilities: "pull,push", Actor: "worker", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, env.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID,
		"project_name": local.Name, "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token": grant.Token, "capabilities": "pull,push", "actor": "worker",
		"push_enabled": true, "adopt_existing": true,
	}, &replica)
	require.True(t, replica.Adopted)
	return repeatedAdoptionCopy{
		env: env, projectID: replica.Project.ID,
		creds: config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: grant.Token, Capabilities: "pull,push"},
	}
}

// ownSnapshots lists the adoption snapshots of the issue that this home still
// holds in its own log.
func (c repeatedAdoptionCopy) ownSnapshots(t *testing.T, issueUID string) []db.Event {
	t.Helper()
	events, err := c.env.DB.EventsAfter(t.Context(), db.EventsAfterParams{ProjectID: c.projectID, IssueUID: issueUID, Types: []string{"issue.snapshot"}, Limit: 10})
	require.NoError(t, err)
	var own []db.Event
	for _, event := range events {
		if event.OriginInstanceUID == c.env.DB.InstanceUID() {
			own = append(own, event)
		}
	}
	return own
}

func (c repeatedAdoptionCopy) sync(t *testing.T) {
	t.Helper()
	// Two cycles: the first pushes the adoption, the second pulls what the hub
	// wrote in answer to it.
	for range 2 {
		binding, err := c.env.DB.FederationBindingByProject(t.Context(), c.projectID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnce(t.Context(), c.env.DB, binding, c.creds))
	}
}

func repeatedAdoptionState(t *testing.T, store db.Storage, issueUID string) (string, []string) {
	t.Helper()
	issue, err := store.IssueByUID(t.Context(), issueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := store.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	bodies := make([]string, 0, len(comments))
	for _, comment := range comments {
		bodies = append(bodies, comment.Body)
	}
	return issue.Title, bodies
}

// A hub project already holds an issue. Other homes adopt their own copy of
// it into the same project. A newer copy updates the hub, an older or
// identical copy leaves no trace on it, and every home ends up with the hub's
// state.
func TestSyncFederationRepeatedAdoptionConvergesOnTheNewestCopy(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)

	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: seed.ID, Author: "worker", Body: "hub comment"})
	require.NoError(t, err)
	seed, err = hub.DB.IssueByUID(ctx, seed.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	// The hub's own history gives the issue its time, so the copies are placed
	// around it.
	winning := seed.UpdatedAt.UTC().Truncate(time.Millisecond).Add(time.Hour)

	newer := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, "newer copy", "newer comment", winning)
	newer.sync(t)
	title, comments := repeatedAdoptionState(t, hub.DB, seed.UID)
	require.Equal(t, "newer copy", title, "a newer copy updates the hub")
	require.ElementsMatch(t, []string{"hub comment", "newer comment"}, comments, "comments merge by UID")
	updated, err := hub.DB.IssueByUID(ctx, seed.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.True(t, winning.Equal(updated.UpdatedAt), "the hub issue takes the winning copy's time, got %s", updated.UpdatedAt)
	title, comments = repeatedAdoptionState(t, newer.env.DB, seed.UID)
	require.Equal(t, "newer copy", title)
	require.ElementsMatch(t, []string{"hub comment", "newer comment"}, comments, "the pushing home receives the hub's comments")
	require.Empty(t, newer.ownSnapshots(t, seed.UID), "the pushing home drops the snapshot the hub did not store")
	snapshots, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hubProject.ID, IssueUID: seed.UID, Types: []string{"issue.snapshot"}, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, snapshots, "the hub stores no snapshot for an issue it already holds")

	lastEvent, err := hub.DB.MaxEventID(ctx)
	require.NoError(t, err)
	for name, updatedAt := range map[string]time.Time{"identical": winning, "older": winning.Add(-2 * time.Hour)} {
		stale := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, name+" copy", name+" comment", updatedAt)
		stale.sync(t)
		after, err := hub.DB.MaxEventID(ctx)
		require.NoError(t, err)
		require.Equal(t, lastEvent, after, "an %s copy writes nothing on the hub", name)
		title, comments = repeatedAdoptionState(t, hub.DB, seed.UID)
		require.Equal(t, "newer copy", title)
		require.ElementsMatch(t, []string{"hub comment", "newer comment"}, comments)
		title, comments = repeatedAdoptionState(t, stale.env.DB, seed.UID)
		require.Equal(t, "newer copy", title, "the home that pushed an %s copy takes the hub's state", name)
		require.ElementsMatch(t, []string{"hub comment", "newer comment"}, comments)
		require.Empty(t, stale.ownSnapshots(t, seed.UID))
	}
}

// A home adopts a newer copy and then edits the issue before its first sync.
// The edit is later than the copy, so it must survive on the hub and on the
// home, whatever order the hub writes its events in.
func TestSyncFederationRepeatedAdoptionKeepsAnEditMadeAfterTheSnapshot(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)

	// The copy is newer than the hub issue and older than the edit below.
	copyTime := seed.UpdatedAt.UTC().Truncate(time.Millisecond).Add(time.Millisecond)
	home := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, "imported", "home comment", copyTime)
	local, err := home.env.DB.IssueByUID(ctx, seed.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	edited := "edited afterward"
	_, _, _, err = home.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: local.ID, Title: &edited, Actor: "worker"})
	require.NoError(t, err)

	home.sync(t)
	// The edit names only the title. Everything else the copy brought stays,
	// on the hub and on the home after it drops its own snapshot.
	title, comments := repeatedAdoptionState(t, hub.DB, seed.UID)
	require.Equal(t, "edited afterward", title)
	require.Equal(t, []string{"home comment"}, comments)
	title, comments = repeatedAdoptionState(t, home.env.DB, seed.UID)
	require.Equal(t, "edited afterward", title)
	require.Equal(t, []string{"home comment"}, comments)
	require.Empty(t, home.ownSnapshots(t, seed.UID))
}

// The hub names the snapshots it did not store, and the pushing home deletes
// them. Until the hub's history for the issue has arrived, the home's own
// snapshot is the only record it has of the issue, so it must keep it. Once
// the history is there, the home drops the snapshot and shows the hub's state
// without waiting for another event.
func TestSyncFederationRepeatedAdoptionKeepsItsSnapshotUntilTheHubHistoryArrives(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)
	older := seed.UpdatedAt.UTC().Truncate(time.Millisecond).Add(-time.Hour)
	home := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, "older copy", "home comment", older)

	// Stop the first cycle after its push, before any pull.
	binding, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)
	client, err := NewClient(ctx, home.creds.HubURL, home.creds.Token, clientpkg.Opts{})
	require.NoError(t, err)
	require.ErrorIs(t, PushDirectSpoke(ctx, home.env.DB, binding, hubProject.ID, client), db.ErrFederationPushAwaitsPull)
	require.Len(t, home.ownSnapshots(t, seed.UID), 1, "the home keeps its snapshot while it has no other history of the issue")
	title, _ := repeatedAdoptionState(t, home.env.DB, seed.UID)
	require.Equal(t, "older copy", title)
	waiting, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)
	require.Equal(t, binding.PushCursorEventID, waiting.PushCursorEventID, "the push is not acknowledged yet")
	status, err := home.env.DB.FederationSyncStatusByProject(ctx, home.projectID)
	require.NoError(t, err)
	require.NotNil(t, status.LastError, "federation status shows why the push has not finished")
	require.Contains(t, *status.LastError, "waits for the hub's history")

	// The rebuild changes rows without a pulled event, so open clients learn
	// of it from a reset the sync publishes.
	var published []db.Event
	for range 2 {
		binding, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, home.env.DB, binding, home.creds, clientOptsWithDefault(clientpkg.Opts{}), func(_ int64, events []db.Event) {
			published = append(published, events...)
		}))
	}
	require.Empty(t, home.ownSnapshots(t, seed.UID))
	cursor, err := home.env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	require.Contains(t, published, db.Event{ID: cursor, ProjectID: home.projectID, Type: db.ProjectScopeResetEventType},
		"the sync publishes the reset that follows the rebuild")
	title, comments := repeatedAdoptionState(t, home.env.DB, seed.UID)
	require.Equal(t, "hub copy", title, "the home shows the hub's state as soon as it drops its snapshot")
	require.Empty(t, comments)
	status, err = home.env.DB.FederationSyncStatusByProject(ctx, home.projectID)
	require.NoError(t, err)
	require.NotNil(t, status.LastPushSuccessAt)
	require.NotNil(t, status.LastErrorAt)
	require.False(t, status.LastPushSuccessAt.Before(*status.LastErrorAt), "the finished push is recorded after the wait")
}

// A direct push can rebuild an unrelated issue before its caller retries a
// claim. The committed reset must be published before that retry can fail.
func TestDirectSpokePushPendingPublishesAdoptionReset(t *testing.T) {
	testDirectSpokePushPendingPublishesAdoptionReset(t, false)
}

func TestDirectSpokePushPendingPublishesAdoptionResetEarlyStop(t *testing.T) {
	testDirectSpokePushPendingPublishesAdoptionReset(t, true)
}

func testDirectSpokePushPendingPublishesAdoptionReset(t *testing.T, early bool) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)
	home := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, "older copy", "home comment", seed.UpdatedAt.Add(-time.Hour))
	binding, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationPullOnlyOnce(ctx, home.env.DB, binding, home.creds))
	binding, err = home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)

	var published []db.Event
	push := DirectSpokePushPending(failingPushSuccessStore{home.env.DB}, func(_ int64, events []db.Event) {
		published = append(published, events...)
	})
	if early {
		events, err := home.env.DB.PendingFederationPushEvents(ctx, home.projectID, home.env.DB.InstanceUID(), binding.PushCursorEventID, 1000)
		require.NoError(t, err)
		require.NotEmpty(t, events)
		ctx = db.WithFederationPushThrough(ctx, events[0].ID)
		require.NoError(t, push(ctx, binding, home.creds))
	} else {
		require.ErrorContains(t, push(ctx, binding, home.creds), "push status unavailable")
	}
	title, _ := repeatedAdoptionState(t, home.env.DB, seed.UID)
	require.Equal(t, "hub copy", title)
	cursor, err := home.env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	require.Contains(t, published, db.Event{ID: cursor, ProjectID: home.projectID, Type: db.ProjectScopeResetEventType})
}

func TestSyncFederationPullsAwaitedHistoryWithHeldPoll(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)
	home := newRepeatedAdoptionCopy(t, hub, hubProject, seed.UID, "older copy", "home comment", seed.UpdatedAt.Add(-time.Hour))
	binding, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)
	client, err := NewClient(ctx, home.creds.HubURL, home.creds.Token, clientOptsWithDefault(clientpkg.Opts{}))
	require.NoError(t, err)
	polls := heldPollFixture(binding.ProjectID, binding.PullCursorEventID, client.heldPollTarget(hubProject.ID))
	require.NoError(t, SyncFederationOnce(withHubLongPolls(ctx, polls), home.env.DB, binding, home.creds))
	after, err := home.env.DB.FederationBindingByProject(ctx, home.projectID)
	require.NoError(t, err)
	require.Greater(t, after.PullCursorEventID, binding.PullCursorEventID, "the turn must pull the history needed to acknowledge the push")
}

// A reset committed by a direct push reaches subscribers even when the
// following hub claim fails. PostgreSQL uses a disposable test database.
func TestDirectSpokePushPendingPublishesAdoptionResetPostgres(t *testing.T) {
	ctx := t.Context()
	t.Setenv("KATA_HOME", t.TempDir())
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	seed, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "hub copy", Author: "worker"})
	require.NoError(t, err)
	target, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	hubProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/actions/claim") {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		r.Host = target.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(hubProxy.Close)
	local, err := store.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, UID: seed.UID, Title: "older copy", Author: "worker"})
	require.NoError(t, err)
	_, _, err = store.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: "home comment"})
	require.NoError(t, err)
	_, err = store.ExecContext(ctx, `UPDATE issues SET updated_at=$1 WHERE id=$2`, seed.UpdatedAt.Add(-time.Hour).UTC().Format(db.EventTimestampFormat), issue.ID)
	require.NoError(t, err)
	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: store.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "pull,push,claim", Actor: "worker", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	broadcaster := httpd.NewEventBroadcaster()
	cfg := httpd.Config{DB: store, Broadcaster: broadcaster}
	cfg.FederationPushPending = DirectSpokePushPending(store, cfg.Publish().Events)
	home := httptest.NewServer(daemon.NewServer(cfg).Handler())
	t.Cleanup(home.Close)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, home.URL, "/api/v1/federation/replicas", map[string]any{"hub_url": hubProxy.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID, "project_name": local.Name, "replay_horizon_event_id": hubBinding.ReplayHorizonEventID, "token": grant.Token, "capabilities": "pull,push,claim", "actor": "worker", "push_enabled": true, "adopt_existing": true}, &replica)
	require.True(t, replica.Adopted)
	binding, err := store.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	cred := config.FederationCredential{HubURL: hubProxy.URL, HubProjectID: hubProject.ID, Token: grant.Token, Capabilities: "pull,push,claim"}
	require.NoError(t, SyncFederationPullOnlyOnce(ctx, store, binding, cred))
	fresh, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.Project.ID, Title: "new target", Author: "worker"})
	require.NoError(t, err)
	sub := broadcaster.Subscribe(httpd.SubFilter{ProjectID: replica.Project.ID})
	defer sub.Unsub()
	path := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/actions/claim", home.URL, replica.Project.ID, fresh.ShortID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewBufferString(`{"actor":"worker","ttl_seconds":120}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	select {
	case msg := <-sub.Ch:
		require.Equal(t, httpd.StreamKindReset, msg.Kind)
		require.Positive(t, msg.ResetID)
	case <-time.After(3 * time.Second):
		t.Fatal("committed reset was not published")
	}
	title, _ := repeatedAdoptionState(t, store, seed.UID)
	require.Equal(t, "hub copy", title)
}

func TestSyncFederationRepeatedAdoptionKeepsIncomingBlockersAndRelatedLinks(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)

	oldBlocker, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old blocker", Author: "worker"})
	require.NoError(t, err)
	oldOther, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old peer", Author: "worker"})
	require.NoError(t, err)
	editedOld, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "Old task", Author: "worker"})
	require.NoError(t, err)

	// Build a second home holding the same three existing issues with equal
	// (non-winning) timestamps, then create links from new and edited tasks
	// without touching oldBlocker or oldOther.
	copyEnv := testenv.New(t)
	local, err := copyEnv.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	localBlocker, _, err := copyEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, UID: oldBlocker.UID, Title: oldBlocker.Title, Author: "worker"})
	require.NoError(t, err)
	localOther, _, err := copyEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, UID: oldOther.UID, Title: oldOther.Title, Author: "worker"})
	require.NoError(t, err)
	localEditedOld, _, err := copyEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: local.ID, UID: editedOld.UID, Title: editedOld.Title, Author: "worker"})
	require.NoError(t, err)

	// Pin unchanged old issues to the hub's timestamps so their snapshots lose
	// repeated adoption even if wall-clock ticks forward.
	for _, pair := range []struct {
		localID int64
		hubAt   time.Time
	}{
		{localBlocker.ID, oldBlocker.UpdatedAt},
		{localOther.ID, oldOther.UpdatedAt},
	} {
		_, err = copyEnv.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`,
			pair.hubAt.UTC().Format(db.EventTimestampFormat), pair.localID)
		require.NoError(t, err)
	}

	// 1. New task blocked by unchanged old task.
	newBlocked, _, err := copyEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: local.ID, Title: "New blocked task", Author: "worker",
		Links: []db.InitialLink{{Type: "blocks", ToNumber: localBlocker.ID, Incoming: true}},
	})
	require.NoError(t, err)
	// 2. New task related to unchanged old task.
	newRelated, _, err := copyEnv.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: local.ID, Title: "New related task", Author: "worker",
		Links: []db.InitialLink{{Type: "related", ToNumber: localBlocker.ID}},
	})
	require.NoError(t, err)
	// 3. Old task edited to be blocked by one unchanged old task and related to another.
	newTitle := "Edited old task"
	_, err = copyEnv.DB.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      localEditedOld.ID,
		Actor:        "worker",
		Title:        &newTitle,
		AddBlockedBy: []int64{localBlocker.ID},
		AddRelated:   []int64{localOther.ID},
	})
	require.NoError(t, err)
	// Ensure editedOld is strictly newer than the hub's copy at millisecond precision.
	_, err = copyEnv.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`,
		editedOld.UpdatedAt.UTC().Truncate(time.Millisecond).Add(time.Hour).Format(db.EventTimestampFormat), localEditedOld.ID)
	require.NoError(t, err)

	grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: copyEnv.DB.InstanceUID(), ProjectID: &hubProject.ID,
		Capabilities: "pull,push", Actor: "worker", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, copyEnv.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID,
		"project_name": local.Name, "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token": grant.Token, "capabilities": "pull,push", "actor": "worker",
		"push_enabled": true, "adopt_existing": true,
	}, &replica)
	require.True(t, replica.Adopted)

	home := repeatedAdoptionCopy{
		env: copyEnv, projectID: replica.Project.ID,
		creds: config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: grant.Token, Capabilities: "pull,push"},
	}
	home.sync(t)

	assertLinks := func(label string, store db.Storage) {
		t.Helper()
		blocker, err := store.IssueByUID(ctx, oldBlocker.UID, db.IncludeDeletedNo)
		require.NoError(t, err, label)
		other, err := store.IssueByUID(ctx, oldOther.UID, db.IncludeDeletedNo)
		require.NoError(t, err, label)
		gotNewBlocked, err := store.IssueByUID(ctx, newBlocked.UID, db.IncludeDeletedNo)
		require.NoError(t, err, label)
		gotNewRelated, err := store.IssueByUID(ctx, newRelated.UID, db.IncludeDeletedNo)
		require.NoError(t, err, label)
		gotEditedOld, err := store.IssueByUID(ctx, editedOld.UID, db.IncludeDeletedNo)
		require.NoError(t, err, label)

		link, err := store.LinkByEndpoints(ctx, blocker.ID, gotNewBlocked.ID, "blocks")
		require.NoError(t, err, "%s: new task --blocked-by old task must survive", label)
		require.Equal(t, oldBlocker.UID, link.FromIssueUID)
		require.Equal(t, newBlocked.UID, link.ToIssueUID)

		link, err = store.LinkByEndpoints(ctx, blocker.ID, gotEditedOld.ID, "blocks")
		require.NoError(t, err, "%s: edited old task --blocked-by old task must survive", label)
		require.Equal(t, oldBlocker.UID, link.FromIssueUID)
		require.Equal(t, editedOld.UID, link.ToIssueUID)

		relFrom, relTo := blocker.ID, gotNewRelated.ID
		if relFrom > relTo {
			relFrom, relTo = relTo, relFrom
		}
		_, err = store.LinkByEndpoints(ctx, relFrom, relTo, "related")
		require.NoError(t, err, "%s: new task --related old task must survive", label)

		relFrom, relTo = other.ID, gotEditedOld.ID
		if relFrom > relTo {
			relFrom, relTo = relTo, relFrom
		}
		_, err = store.LinkByEndpoints(ctx, relFrom, relTo, "related")
		require.NoError(t, err, "%s: edited old task --related old task must survive", label)
	}

	assertLinks("hub", hub.DB)
	assertLinks("spoke", copyEnv.DB)

	// ReadyIssues on the hub must not offer either blocked task while oldBlocker is open.
	ready, err := hub.DB.ReadyIssues(ctx, hubProject.ID, 20, db.ReadyIssuesFilter{})
	require.NoError(t, err)
	readyUIDs := make([]string, 0, len(ready))
	for _, issue := range ready {
		readyUIDs = append(readyUIDs, issue.UID)
	}
	require.NotContains(t, readyUIDs, newBlocked.UID, "blocked new task must not appear ready")
	require.NotContains(t, readyUIDs, editedOld.UID, "blocked edited task must not appear ready")
	require.Contains(t, readyUIDs, oldBlocker.UID)
	require.Contains(t, readyUIDs, newRelated.UID)

	// A second winning repeated adoption of editedOld carrying the same incoming
	// links must not emit duplicate issue.linked events.
	beforeSecond, err := hub.DB.MaxEventID(ctx)
	require.NoError(t, err)
	secondEnv := testenv.New(t)
	secondLocal, err := secondEnv.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	secondBlocker, _, err := secondEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondLocal.ID, UID: oldBlocker.UID, Title: oldBlocker.Title, Author: "worker"})
	require.NoError(t, err)
	secondOther, _, err := secondEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondLocal.ID, UID: oldOther.UID, Title: oldOther.Title, Author: "worker"})
	require.NoError(t, err)
	secondEdited, _, err := secondEnv.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: secondLocal.ID, UID: editedOld.UID, Title: "Edited again", Author: "worker"})
	require.NoError(t, err)
	_, err = secondEnv.DB.EditIssueAtomic(ctx, db.EditIssueAtomicParams{
		IssueID:      secondEdited.ID,
		Actor:        "worker",
		AddBlockedBy: []int64{secondBlocker.ID},
		AddRelated:   []int64{secondOther.ID},
	})
	require.NoError(t, err)
	_, err = secondEnv.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`,
		oldBlocker.UpdatedAt.UTC().Format(db.EventTimestampFormat), secondBlocker.ID)
	require.NoError(t, err)
	_, err = secondEnv.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`,
		oldOther.UpdatedAt.UTC().Format(db.EventTimestampFormat), secondOther.ID)
	require.NoError(t, err)
	_, err = secondEnv.DB.ExecContext(ctx, `UPDATE issues SET updated_at=? WHERE id=?`,
		editedOld.UpdatedAt.UTC().Truncate(time.Millisecond).Add(2*time.Hour).Format(db.EventTimestampFormat), secondEdited.ID)
	require.NoError(t, err)

	secondGrant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: secondEnv.DB.InstanceUID(), ProjectID: &hubProject.ID,
		Capabilities: "pull,push", Actor: "worker", AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	var secondReplica api.CreateFederationReplicaResponseBody
	postJSON(t, secondEnv.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url": hub.URL, "hub_project_id": hubProject.ID, "hub_project_uid": hubProject.UID,
		"project_name": secondLocal.Name, "replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token": secondGrant.Token, "capabilities": "pull,push", "actor": "worker",
		"push_enabled": true, "adopt_existing": true,
	}, &secondReplica)
	require.True(t, secondReplica.Adopted)
	secondHome := repeatedAdoptionCopy{
		env: secondEnv, projectID: secondReplica.Project.ID,
		creds: config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: secondGrant.Token, Capabilities: "pull,push"},
	}
	secondHome.sync(t)

	updatedEdited, err := hub.DB.IssueByUID(ctx, editedOld.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Edited again", updatedEdited.Title, "second copy must win before checking for duplicate link events")
	laterEvents, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hubProject.ID, AfterID: beforeSecond, Types: []string{"issue.linked"}, Limit: 20})
	require.NoError(t, err)
	require.Empty(t, laterEvents, "already-held incoming links must not emit duplicate issue.linked events")
}
