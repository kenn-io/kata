package daemon_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/federation"
	"go.kenn.io/kata/internal/testenv"
)

type moveClaimFixture struct {
	spoke *testenv.Env
	// projects are the spoke's projects in creation order.
	projects []db.Project
}

func newMoveClaimFixture(t *testing.T, names ...string) *moveClaimFixture {
	t.Helper()
	f := &moveClaimFixture{}
	hub := testenv.New(t)
	var hubProjects []db.Project
	if len(names) == 0 {
		names = []string{"source-project", "target-project"}
	}
	for _, name := range names {
		p, err := hub.DB.CreateProject(t.Context(), name)
		require.NoError(t, err)
		_, err = hub.DB.EnableProjectFederation(t.Context(), p.ID, "tester")
		require.NoError(t, err)
		hubProjects = append(hubProjects, p)
	}
	f.spoke = testenv.New(t, func(cfg *daemon.ServerConfig) {
		cfg.FederationPushPending = federation.DirectSpokePushPending(cfg.DB, cfg.Publish().Events, cfg.FederationCredentials)
	})
	for _, h := range hubProjects {
		p, err := f.spoke.DB.CreateProjectWithUID(t.Context(), h.Name, h.UID)
		require.NoError(t, err)
		f.projects = append(f.projects, p)
		_, err = f.spoke.DB.UpsertFederationBinding(t.Context(), db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: h.ID, HubProjectUID: h.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true, PushEnabled: true})
		require.NoError(t, err)
		grant, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{SpokeInstanceUID: f.spoke.DB.InstanceUID(), ProjectID: &h.ID, Capabilities: "claim,push", Actor: "tester"})
		require.NoError(t, err)
		require.NoError(t, config.WriteFederationCredential(p.UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: h.ID, Token: grant.Token, Capabilities: "claim,push", Actor: "tester"}))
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
	filler := f.issue(t, project, "between pages")
	for i := range 1000 {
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
	resp, raw := envDoRaw(t, f.spoke, http.MethodPost, issuePathRef(f.projects[2].ID, target.ShortID, "actions/claim"), map[string]any{"actor": "tester", "if_unowned": true, "ttl_seconds": 120}, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	require.Empty(t, f.pending(t, 0), "the first source delivered before the refusal")
	require.Len(t, f.pending(t, 1), 1, "the undeliverable source creation stays pending")
	require.NotEmpty(t, f.pending(t, 2), "the target stays pending")
}
