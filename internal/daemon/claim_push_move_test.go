package daemon_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

// pushEventCounter counts the pending push events a claim loads.
type pushEventCounter struct {
	db.Storage
	events atomic.Int64
}

func (s *pushEventCounter) PendingFederationPushEvents(ctx context.Context, project int64, origin string, after int64, limit int) ([]db.Event, error) {
	out, err := s.Storage.PendingFederationPushEvents(ctx, project, origin, after, limit)
	s.events.Add(int64(len(out)))
	return out, err
}

type moveClaimFixture struct {
	spoke *testenv.Env
	// projects are the spoke's projects in creation order.
	projects []db.Project
	hub      *testenv.Env
	counter  *pushEventCounter
	push     func(context.Context, db.FederationBinding, config.FederationCredential) error
	tokens   []string
}

func newMoveClaimFixture(t *testing.T, names ...string) *moveClaimFixture {
	t.Helper()
	f := &moveClaimFixture{hub: testenv.New(t)}
	var hubProjects []db.Project
	if len(names) == 0 {
		names = []string{"source-project", "target-project"}
	}
	for _, name := range names {
		p, err := f.hub.DB.CreateProject(t.Context(), name)
		require.NoError(t, err)
		_, err = f.hub.DB.EnableProjectFederation(t.Context(), p.ID, "tester")
		require.NoError(t, err)
		hubProjects = append(hubProjects, p)
	}
	f.spoke = testenv.New(t, func(cfg *daemon.ServerConfig) {
		f.counter = &pushEventCounter{Storage: cfg.DB}
		cfg.DB = f.counter
		f.push = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events, cfg.FederationCredentials)
		cfg.FederationPushPending = f.push
	})
	for _, h := range hubProjects {
		p, err := f.spoke.DB.CreateProjectWithUID(t.Context(), h.Name, h.UID)
		require.NoError(t, err)
		f.projects = append(f.projects, p)
		_, err = f.spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: f.hub.URL, HubProjectID: h.ID, HubProjectUID: h.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		grant, err := f.hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: f.spoke.DB.InstanceUID(), ProjectID: &h.ID, Capabilities: "claim,push", Actor: "tester"})
		require.NoError(t, err)
		f.tokens = append(f.tokens, grant.Token)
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
	resp, raw := envDoRaw(t, f.spoke, http.MethodPost, issuePathRef(f.projects[project].ID, issue.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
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
	source, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.projects[0].ID)
	require.NoError(t, err)
	pending, err := f.spoke.DB.PendingFederationPushEvents(t.Context(), f.projects[0].ID, f.spoke.DB.InstanceUID(), source.PushCursorEventID, 1000)
	require.NoError(t, err)
	require.Len(t, pending, 1, "the source push stops at the issue's creation, so only the later unrelated create is pending")
}

// A fresh target is delivered without the unrelated moves queued behind it.
func TestClaimFreshTargetBeforeUnrelatedMove(t *testing.T) {
	f := newMoveClaimFixture(t)
	issue := f.issue(t, 1, "fresh target")
	for range 3 {
		f.move(t, f.issue(t, 0, "unrelated"), 0, 1)
	}
	f.claim(t, 1, issue)
}

// An issue the hub already holds is settled without loading unrelated payloads.
func TestClaimSettledTargetLoadsNoUnrelatedPushEvents(t *testing.T) {
	f := newMoveClaimFixture(t)
	issue := f.issue(t, 1, "settled target")
	binding, err := f.spoke.DB.FederationBindingByProject(t.Context(), f.projects[1].ID)
	require.NoError(t, err)
	require.NoError(t, f.push(t.Context(), binding, config.FederationCredential{HubURL: f.hub.URL, HubProjectID: binding.HubProjectID, Token: f.tokens[1], Actor: "tester"}))
	for range 5 {
		f.issue(t, 1, "unrelated backlog")
	}
	f.counter.events.Store(0)
	f.claim(t, 1, issue)
	require.Zero(t, f.counter.events.Load())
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
