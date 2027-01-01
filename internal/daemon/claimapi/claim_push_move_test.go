package claimapi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/testenv"
)

type moveClaimFixture struct {
	hub         *testenv.Env
	hubProjects []db.Project
	spoke       *testenv.Env
	// projects are the spoke's projects in creation order.
	projects []db.Project
}

func newMoveClaimFixture(t *testing.T, names ...string) *moveClaimFixture {
	t.Helper()
	f := &moveClaimFixture{}
	f.hub = testenv.New(t)
	if len(names) == 0 {
		names = []string{"source-project", "target-project"}
	}
	for _, name := range names {
		p, err := f.hub.DB.CreateProject(t.Context(), name)
		require.NoError(t, err)
		_, err = f.hub.DB.EnableProjectFederation(t.Context(), p.ID, "tester")
		require.NoError(t, err)
		f.hubProjects = append(f.hubProjects, p)
	}
	f.spoke = testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events, cfg.FederationCredentials)
	})
	for _, h := range f.hubProjects {
		p, err := f.spoke.DB.CreateProjectWithUID(t.Context(), h.Name, h.UID)
		require.NoError(t, err)
		f.projects = append(f.projects, p)
		_, err = f.spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: f.hub.URL, HubProjectID: h.ID, HubProjectUID: h.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		grant, err := f.hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: f.spoke.DB.InstanceUID(), ProjectID: &h.ID, Capabilities: "claim,push", Actor: "tester"})
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(p.UID, config.FederationCredential{HubURL: f.hub.URL, HubProjectID: h.ID, Token: grant.Token, Capabilities: "claim,push", Actor: "tester"}))
	}
	return f
}

func (f *moveClaimFixture) issue(t *testing.T, project int, title string) db.Issue {
	t.Helper()
	issue, _, err := f.spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.projects[project].ID, Title: title, Author: "tester"})
	require.NoError(t, err)
	return issue
}

func (f *moveClaimFixture) move(t *testing.T, issue db.Issue, from, to int) db.Issue {
	t.Helper()
	moved, err := f.spoke.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: f.projects[from].ID, ToProjectID: f.projects[to].ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	return moved.Issue
}

func (f *moveClaimFixture) claim(t *testing.T, project int, issue db.Issue) {
	t.Helper()
	resp, raw := daemontest.EnvDoRaw(t, f.spoke, http.MethodPost, daemontest.IssuePathRef(f.projects[project].ID, issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
}

func (f *moveClaimFixture) pending(t *testing.T, project int) []db.Event {
	t.Helper()
	binding, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.projects[project].ID)
	require.NoError(t, err)
	events, err := f.spoke.DB.PendingFederationPushEvents(t.Context(), binding.ProjectID, f.spoke.DB.InstanceUID(), binding.PushCursorEventID, 1000)
	require.NoError(t, err)
	return events
}

// A moved issue's source creation reaches the hub before the move that needs it.
func TestClaimMovedBeforeSourcePush(t *testing.T) {
	f := newMoveClaimFixture(t)
	for range 3 {
		f.issue(t, 0, "unrelated")
	}
	issue := f.issue(t, 0, "target")
	moved := f.move(t, issue, 0, 1)
	f.issue(t, 0, "later unrelated")
	f.claim(t, 1, moved)
	require.Len(t, f.pending(t, 0), 1, "the source push leaves the later unrelated create pending")
}

// A fresh target is delivered without the unrelated moves queued behind it.
func TestClaimFreshTargetBeforeUnrelatedMove(t *testing.T) {
	f := newMoveClaimFixture(t)
	issue := f.issue(t, 1, "fresh target")
	for range 3 {
		f.move(t, f.issue(t, 0, "unrelated"), 0, 1)
	}
	source := f.pending(t, 0)
	require.Len(t, source, 3)
	f.claim(t, 1, issue)
	require.Equal(t, source, f.pending(t, 0), "the unrelated moves' source creations stay pending")
}

// A move chain delivers each source creation before the move that needs it, and
// a create-move-return cycle ends after one push per project.
func TestClaimMovedChainAndRoundTripBeforeSourcePush(t *testing.T) {
	f := newMoveClaimFixture(t, "chain-a", "chain-b", "chain-c")
	chain := f.move(t, f.move(t, f.issue(t, 0, "chain"), 0, 1), 1, 2)
	f.claim(t, 2, chain)
	trip := f.move(t, f.move(t, f.move(t, f.issue(t, 0, "round trip"), 0, 1), 1, 0), 0, 1)
	f.claim(t, 1, trip)
}

// Two moves in one destination batch can need different creations from one source.
func TestClaimTwoMovedIssuesFromOneSource(t *testing.T) {
	f := newMoveClaimFixture(t)
	first := f.issue(t, 0, "first")
	second := f.issue(t, 0, "second")
	f.move(t, first, 0, 1)
	f.claim(t, 1, f.move(t, second, 0, 1))
}

func (f *moveClaimFixture) fillPushPage(t *testing.T, project int) {
	t.Helper()
	const pageLimit = 4
	federation.SetPushPageLimitForTest(t, pageLimit)
	filler := f.issue(t, project, "between pages")
	for i := range pageLimit {
		priority := int64(i%2 + 1)
		_, _, changed, err := f.spoke.DB.UpdatePriority(t.Context(), filler.ID, &priority, "tester")
		require.NoError(t, err)
		require.True(t, changed)
	}
}

// Moves from one source can lie more than one destination page apart, and each
// page needs its own source creation before the claim's target is delivered.
func TestClaimMovedAcrossPushPages(t *testing.T) {
	f := newMoveClaimFixture(t)
	first := f.issue(t, 0, "first")
	second := f.issue(t, 0, "second")
	f.move(t, first, 0, 1)
	f.fillPushPage(t, 1)
	target := f.move(t, second, 0, 1)
	f.issue(t, 0, "later source")
	f.issue(t, 1, "later destination")
	f.claim(t, 1, target)
	require.Len(t, f.pending(t, 0), 1, "the source push leaves the later unrelated create pending")
	require.Len(t, f.pending(t, 1), 1, "the claim leaves the later destination create pending")
}

// A later page whose source cannot be delivered refuses the claim after the
// earlier page's source and destination work were delivered.
func TestClaimMovedAcrossPushPagesRefusedAfterProgress(t *testing.T) {
	f := newMoveClaimFixture(t, "source-a", "source-b", "destination")
	f.move(t, f.issue(t, 0, "first"), 0, 2)
	f.fillPushPage(t, 2)
	target := f.move(t, f.issue(t, 1, "second"), 1, 2)
	require.NoError(t, config.DeleteFederationCredential(f.projects[1].UID))
	resp, raw := daemontest.EnvDoRaw(t, f.spoke, http.MethodPost, daemontest.IssuePathRef(f.projects[2].ID, target.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	require.Empty(t, f.pending(t, 0), "the first source delivered before the refusal")
	require.Len(t, f.pending(t, 1), 1, "the undeliverable source creation stays pending")
	require.NotEmpty(t, f.pending(t, 2), "the target stays pending")
}

// One source that cannot be pushed does not keep the claim from a task that
// another source can deliver.
func TestClaimMovedPastUnreachableSource(t *testing.T) {
	f := newMoveClaimFixture(t, "busy-source", "source", "destination")
	f.move(t, f.issue(t, 0, "unreachable"), 0, 2)
	target := f.move(t, f.issue(t, 1, "target"), 1, 2)
	finish, err := federationcoord.BeginRebind(t.Context(), federationcoord.Key(f.spoke.DB.InstanceUID(), f.projects[0].ID), f.spoke.DB, f.projects[0].ID)
	require.NoError(t, err)
	t.Cleanup(finish)
	f.claim(t, 2, target)
	require.Len(t, f.pending(t, 0), 1)
}

// The source's quarantine can hold another task. The moved task's creation
// arrived, so the first claim succeeds.
func TestClaimMovedPastSourceQuarantine(t *testing.T) {
	f := newMoveClaimFixture(t)
	held := f.issue(t, 0, "held")
	event := f.pending(t, 0)[0]
	_, err := f.spoke.DB.RecordFederationQuarantine(t.Context(), db.RecordFederationQuarantineParams{
		ProjectID: f.projects[0].ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: event.ID, LastEventID: event.ID,
		EventUIDs: []string{event.UID}, Error: "refused", CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	f.claim(t, 1, f.move(t, f.issue(t, 0, "target"), 0, 1))
	_, err = f.hub.DB.IssueByUID(t.Context(), held.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
}

// A->B->C->B moves before syncing deliver A, retry B after A's lasting progress,
// and succeed without spinning when a source makes no progress.
func TestClaimMovedCycleThroughThirdProject(t *testing.T) {
	t.Run("a-b-c-b", func(t *testing.T) {
		f := newMoveClaimFixture(t, "cycle-a", "cycle-b", "cycle-c")
		issue := f.issue(t, 0, "cycle")
		moved := f.move(t, f.move(t, f.move(t, issue, 0, 1), 1, 2), 2, 1)
		f.issue(t, 0, "later unrelated in a")
		f.claim(t, 1, moved)
		require.Len(t, f.pending(t, 0), 1, "the source push leaves the later unrelated create pending")
	})

	t.Run("reverse-source-order-c-before-a", func(t *testing.T) {
		f := newMoveClaimFixture(t, "order-a", "order-b", "order-c")
		// Record a C->B move in B ahead of A->B so deliverMoveSources visits C first.
		prefix := f.issue(t, 1, "prefix")
		f.move(t, f.move(t, prefix, 1, 2), 2, 1)
		target := f.issue(t, 0, "target")
		moved := f.move(t, f.move(t, f.move(t, target, 0, 1), 1, 2), 2, 1)
		f.claim(t, 1, moved)
	})

	t.Run("four-project-cycle", func(t *testing.T) {
		f := newMoveClaimFixture(t, "hop-a", "hop-b", "hop-c", "hop-d")
		issue := f.issue(t, 0, "four-hop")
		moved := f.move(t, f.move(t, f.move(t, f.move(t, issue, 0, 1), 1, 2), 2, 3), 3, 1)
		f.claim(t, 1, moved)
	})

	t.Run("no-progress-ends", func(t *testing.T) {
		f := newMoveClaimFixture(t, "stall-a", "stall-b", "stall-c")
		issue := f.issue(t, 0, "stalled")
		moved := f.move(t, f.move(t, f.move(t, issue, 0, 1), 1, 2), 2, 1)
		require.NoError(t, config.DeleteFederationCredential(f.projects[0].UID))
		resp, raw := daemontest.EnvDoRaw(t, f.spoke, http.MethodPost, daemontest.IssuePathRef(f.projects[1].ID, moved.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
		daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusServiceUnavailable, "federation_offline")
		require.Len(t, f.pending(t, 0), 1)
	})

	t.Run("a-b-c-edit-b", func(t *testing.T) {
		f := newMoveClaimFixture(t, "edit-a", "edit-b", "edit-c")
		issue := f.issue(t, 0, "cycle with edit")
		comment, _, err := f.spoke.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "original"})
		require.NoError(t, err)
		inB := f.move(t, issue, 0, 1)
		inC := f.move(t, inB, 1, 2)
		_, _, changed, err := f.spoke.DB.EditComment(t.Context(), db.EditCommentParams{IssueID: inC.ID, CommentUID: comment.UID, Actor: "tester", Body: "edited in c"})
		require.NoError(t, err)
		require.True(t, changed)
		backInB := f.move(t, inC, 2, 1)
		f.issue(t, 0, "later unrelated a")
		f.issue(t, 1, "later unrelated b")
		f.issue(t, 2, "later unrelated c")

		f.claim(t, 1, backInB)

		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, f.hubProjects[1].ID, hubIssue.ProjectID)
		comments, err := f.hub.DB.CommentsByIssue(t.Context(), hubIssue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Equal(t, "edited in c", comments[0].Body)
		require.Len(t, f.pending(t, 0), 1, "later unrelated event in A stays pending")
		require.Len(t, f.pending(t, 1), 1, "later unrelated event in B stays pending")
		require.Len(t, f.pending(t, 2), 1, "later unrelated event in C stays pending")
	})

	t.Run("a-b-c-edit-b-with-prefix-events", func(t *testing.T) {
		f := newMoveClaimFixture(t, "prefix-a", "prefix-b", "prefix-c")
		f.issue(t, 1, "local in b before moves")
		other := f.issue(t, 0, "other from a")
		f.move(t, other, 0, 1)
		issue := f.issue(t, 0, "cycle with edit")
		comment, _, err := f.spoke.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "original"})
		require.NoError(t, err)
		inB := f.move(t, issue, 0, 1)
		inC := f.move(t, inB, 1, 2)
		_, _, changed, err := f.spoke.DB.EditComment(t.Context(), db.EditCommentParams{IssueID: inC.ID, CommentUID: comment.UID, Actor: "tester", Body: "edited in c"})
		require.NoError(t, err)
		require.True(t, changed)
		backInB := f.move(t, inC, 2, 1)
		f.issue(t, 0, "later unrelated a")
		f.issue(t, 1, "later unrelated b")
		f.issue(t, 2, "later unrelated c")

		f.claim(t, 1, backInB)

		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, f.hubProjects[1].ID, hubIssue.ProjectID)
		comments, err := f.hub.DB.CommentsByIssue(t.Context(), hubIssue.ID)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		require.Equal(t, "edited in c", comments[0].Body)
		require.Len(t, f.pending(t, 0), 1, "later unrelated event in A stays pending")
		require.Len(t, f.pending(t, 1), 1, "later unrelated event in B stays pending")
		require.Len(t, f.pending(t, 2), 1, "later unrelated event in C stays pending")
	})
}

// Editing an already-synced comment and immediately moving its issue must push
// the pending comment edit from the source before retrying the destination move,
// while leaving later unrelated source events pending.
func TestClaimMovedAfterEditingSyncedComment(t *testing.T) {
	f := newMoveClaimFixture(t)
	issue := f.issue(t, 0, "synced issue")
	comment, _, err := f.spoke.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "original"})
	require.NoError(t, err)

	// Push source-project so both issue.created and issue.commented are acknowledged.
	binding, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.projects[0].ID)
	require.NoError(t, err)
	cred, found, err := config.DefaultFederationCredentialStore().FederationCredential(t.Context(), f.projects[0].UID)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, federation.DirectSpokePushPending(f.spoke.DB, nil)(t.Context(), binding, cred))
	require.Empty(t, f.pending(t, 0))

	_, _, changed, err := f.spoke.DB.EditComment(t.Context(), db.EditCommentParams{IssueID: issue.ID, CommentUID: comment.UID, Actor: "tester", Body: "edited before move"})
	require.NoError(t, err)
	require.True(t, changed)

	moved := f.move(t, issue, 0, 1)
	f.issue(t, 0, "later unrelated in source")
	f.claim(t, 1, moved)

	require.Len(t, f.pending(t, 0), 1, "the source push leaves the later unrelated create pending")
	hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, f.hubProjects[1].ID, hubIssue.ProjectID)
	comments, err := f.hub.DB.CommentsByIssue(t.Context(), hubIssue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "edited before move", comments[0].Body)
}

// When the hub refuses the move with 404 and then answers 429, for the source or
// for other work in the destination, the claim preserves 429 server_busy and the
// Retry-After delay, and sends nothing more.
func TestClaimMovedRateLimitedPreservesBusy(t *testing.T) {
	t.Run("source", func(t *testing.T) { checkClaimMovedRateLimited(t, 0, 0) })
	t.Run("destination", func(t *testing.T) { checkClaimMovedRateLimited(t, 1, 1) })
}

// checkClaimMovedRateLimited lets one project's first pushes pass and then
// answers 429 to it.
func checkClaimMovedRateLimited(t *testing.T, busy int, pass int32) {
	t.Helper()
	hub := testenv.New(t)
	var hubProjects []db.Project
	for _, name := range []string{"source-busy", "target-busy"} {
		p, err := hub.DB.CreateProject(t.Context(), name)
		require.NoError(t, err)
		_, err = hub.DB.EnableProjectFederation(t.Context(), p.ID, "tester")
		require.NoError(t, err)
		hubProjects = append(hubProjects, p)
	}
	targetURL, err := url.Parse(hub.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(targetURL)
	busyIngestPath := fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", hubProjects[busy].ID)
	var passed, limited, afterLimit atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() > 0 {
			afterLimit.Add(1)
		}
		if r.URL.Path == busyIngestPath && passed.Add(1) > pass {
			limited.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"admission_limited","message":"busy"}}`))
			return
		}
		r.Host = targetURL.Host
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	spoke := testenv.New(t, func(cfg *httpd.Config) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events, cfg.FederationCredentials)
	})
	var projects []db.Project
	for _, h := range hubProjects {
		p, err := spoke.DB.CreateProjectWithUID(t.Context(), h.Name, h.UID)
		require.NoError(t, err)
		projects = append(projects, p)
		_, err = spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: front.URL, HubProjectID: h.ID, HubProjectUID: h.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		grant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &h.ID, Capabilities: "claim,push", Actor: "tester"})
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(p.UID, config.FederationCredential{HubURL: front.URL, HubProjectID: h.ID, Token: grant.Token, Capabilities: "claim,push", Actor: "tester"}))
	}

	issue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projects[0].ID, Title: "rate-limited move", Author: "tester"})
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: projects[1].ID, Title: "unrelated", Author: "tester"})
	require.NoError(t, err)
	moved, err := spoke.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: projects[0].ID, ToProjectID: projects[1].ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)

	resp, raw := daemontest.EnvDoRaw(t, spoke, http.MethodPost, daemontest.IssuePathRef(projects[1].ID, moved.Issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
	daemontest.AssertAPIError(t, resp.StatusCode, raw, http.StatusTooManyRequests, "server_busy")
	require.Equal(t, "7", resp.Header.Get("Retry-After"))
	require.Zero(t, afterLimit.Load(), "a busy hub gets no further requests")
	_, err = hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.ErrorIs(t, err, db.ErrNotFound)
}

// A project-restricted caller's pre-claim push must still resolve linked issues
// in excluded same-hub projects (so supplemental source tokens are attached)
// without leaking those issues into the caller's exposure registry.
func TestDirectSpokePushPendingResolvesLinksUnderRestrictedCaller(t *testing.T) {
	hub := testenv.New(t, func(cfg *httpd.Config) {
		cfg.AuthorizeFederationReference = func(context.Context, db.Transaction, httpd.HostFederationAccessRequest, httpd.HostFederationAccessRequest) error {
			return nil
		}
	})
	visibleHub, err := hub.DB.CreateProject(t.Context(), "visible-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), visibleHub.ID, "tester")
	require.NoError(t, err)
	excludedHub, err := hub.DB.CreateProject(t.Context(), "excluded-project")
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), excludedHub.ID, "other-actor")
	require.NoError(t, err)

	spoke := testenv.New(t)
	visible, err := spoke.DB.CreateProjectWithUID(t.Context(), visibleHub.Name, visibleHub.UID)
	require.NoError(t, err)
	excluded, err := spoke.DB.CreateProjectWithUID(t.Context(), excludedHub.Name, excludedHub.UID)
	require.NoError(t, err)

	visibleBinding, err := spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: visible.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: visibleHub.ID, HubProjectUID: visibleHub.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
	require.NoError(t, err)
	excludedBinding, err := spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: excluded.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: excludedHub.ID, HubProjectUID: excludedHub.UID, ReplayHorizonEventID: 1, Actor: "other-actor", Enabled: true, PushEnabled: true})
	require.NoError(t, err)

	visibleGrant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &visibleHub.ID, Capabilities: "claim,push", Actor: "tester"})
	require.NoError(t, err)
	excludedGrant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &excludedHub.ID, Capabilities: "claim,push", Actor: "other-actor"})
	require.NoError(t, err)

	visibleCred := config.FederationCredential{HubURL: hub.URL, HubProjectID: visibleHub.ID, Token: visibleGrant.Token, Capabilities: "claim,push", Actor: "tester"}
	excludedCred := config.FederationCredential{HubURL: hub.URL, HubProjectID: excludedHub.ID, Token: excludedGrant.Token, Capabilities: "claim,push", Actor: "other-actor"}
	require.NoError(t, config.WriteFederationCredential(visible.UID, visibleCred))
	require.NoError(t, config.WriteFederationCredential(excluded.UID, excludedCred))

	excludedIssue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: excluded.ID, Title: "excluded", Author: "other-actor"})
	require.NoError(t, err)
	push := federation.DirectSpokePushPending(spoke.DB, nil)
	require.NoError(t, push(t.Context(), excludedBinding, excludedCred))

	visibleIssue, _, err := spoke.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: visible.ID, Title: "visible", Author: "tester"})
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateLinkAndEvent(t.Context(),
		db.CreateLinkParams{FromIssueID: visibleIssue.ID, ToIssueID: excludedIssue.ID, Type: "blocks", Author: "tester"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: visibleIssue.ID, FromShortID: visibleIssue.ShortID, FromUID: visibleIssue.UID, ToShortID: excludedIssue.ShortID, ToUID: excludedIssue.UID, Actor: "tester"},
	)
	require.NoError(t, err)

	restricted := db.WithAuthorizedProjects(db.WithExposedIssues(t.Context()), []string{visible.UID})
	require.NoError(t, push(restricted, visibleBinding, visibleCred))
	require.Empty(t, db.ExposedIssues(restricted))
	_, err = hub.DB.IssueByUID(t.Context(), visibleIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
}
