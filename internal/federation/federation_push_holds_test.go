package federation

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// holdFixture is a hub and a joined spoke. The hub owns the title of every
// issue made with hubOwned, so it refuses a spoke's edit of that title.
type holdFixture struct {
	*pushHeldSpoke
	hub        *testenv.Env
	hubProject db.Project
	ingests    atomic.Int64
	// answer, when set, replaces the hub's answer to one ingest request.
	answer func(w http.ResponseWriter, body []byte, next func()) bool
}

func newHoldFixture(t *testing.T, backend string) *holdFixture {
	t.Helper()
	hub, projects := newMoveDeliveryHub(t, "hub-project")
	f := &holdFixture{pushHeldSpoke: newPushHeldSpoke(t, hub, projects[0], backend), hub: hub, hubProject: projects[0]}
	f.bindThrough(t, hub.URL, nil, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if !strings.HasSuffix(r.URL.Path, federationIngestPathSuffix) {
			next.ServeHTTP(w, r)
			return
		}
		f.ingests.Add(1)
		if f.answer == nil {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		if !f.answer(w, raw, func() { next.ServeHTTP(w, r) }) {
			next.ServeHTTP(w, r)
		}
	})
	return f
}

func eachHoldBackend(t *testing.T, run func(t *testing.T, f *holdFixture)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) { run(t, newHoldFixture(t, backend)) })
	}
}

func (f *holdFixture) create(t *testing.T, title string) db.Issue {
	t.Helper()
	issue, _, err := f.store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: f.project.ID, Title: title, Author: "worker"})
	require.NoError(t, err)
	return issue
}

// hubOwned creates an issue on the hub, pulls it, and then gives its title to
// the hub.
func (f *holdFixture) hubOwned(t *testing.T, title string) db.Issue {
	t.Helper()
	ctx := t.Context()
	issue, _, err := f.hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: f.hubProject.ID, Title: title, Author: "worker"})
	require.NoError(t, err)
	require.NoError(t, f.sync(t))
	_, _, err = f.hub.DB.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: f.hubProject.ID, IssueID: issue.ID, ConnectorInstance: "example", ExternalRootKey: title,
		ExternalAccountKey: "account", Actor: "worker", ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	local, err := f.store.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	return local
}

func (f *holdFixture) retitle(t *testing.T, issue db.Issue, title string) db.Event {
	t.Helper()
	_, event, _, err := f.store.EditIssue(t.Context(), db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "worker"})
	require.NoError(t, err)
	require.NotNil(t, event)
	return *event
}

func (f *holdFixture) comment(t *testing.T, issue db.Issue, body, replyTo string) db.Comment {
	t.Helper()
	params := db.CreateCommentParams{IssueID: issue.ID, Author: "worker", Body: body}
	if replyTo != "" {
		params.ReplyToUID, params.ReplyKind, params.ValidateReply = replyTo, "reply", true
	}
	comment, _, err := f.store.CreateComment(t.Context(), params)
	require.NoError(t, err)
	return comment
}

func (f *holdFixture) link(t *testing.T, kind string, child, parent db.Issue) db.Link {
	t.Helper()
	link, _, err := f.store.CreateLinkAndEvent(t.Context(),
		db.CreateLinkParams{FromIssueID: child.ID, ToIssueID: parent.ID, Type: "parent", Author: "worker"},
		parentLinkEvent(kind, child, parent))
	require.NoError(t, err)
	return link
}

func (f *holdFixture) onHub(t *testing.T, issue db.Issue) bool {
	t.Helper()
	_, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	if errors.Is(err, db.ErrNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

func (f *holdFixture) hubComments(t *testing.T, issue db.Issue) []string {
	t.Helper()
	hubIssue, err := f.hub.DB.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	comments, err := f.hub.DB.CommentsByIssue(t.Context(), hubIssue.ID)
	require.NoError(t, err)
	bodies := make([]string, len(comments))
	for i, comment := range comments {
		bodies[i] = comment.Body
	}
	return bodies
}

func (f *holdFixture) quarantines(t *testing.T) []db.FederationQuarantine {
	t.Helper()
	rows, err := f.store.ActiveFederationQuarantinesByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	return rows
}

func (f *holdFixture) pending(t *testing.T) []string {
	t.Helper()
	binding, err := f.store.FederationBindingByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	events, err := f.store.PendingFederationPushEvents(t.Context(), f.project.ID, f.store.InstanceUID(), binding.PushCursorEventID, 1000)
	require.NoError(t, err)
	uids := make([]string, len(events))
	for i, event := range events {
		uids[i] = event.UID
	}
	return uids
}

func (f *holdFixture) retry(t *testing.T, id int64) {
	t.Helper()
	_, err := f.store.RetryFederationQuarantine(t.Context(), db.RetryFederationQuarantineParams{ID: id, ProjectID: f.project.ID, Actor: "worker"})
	require.NoError(t, err)
}

func (f *holdFixture) skip(t *testing.T, id int64) {
	t.Helper()
	_, err := f.store.SkipFederationQuarantine(t.Context(), db.SkipFederationQuarantineParams{ID: id, ProjectID: f.project.ID, Actor: "worker"})
	require.NoError(t, err)
}

func TestSyncFederationHoldsOnlyTheRefusedTask(t *testing.T) {
	eachHoldBackend(t, func(t *testing.T, f *holdFixture) {
		owned := f.hubOwned(t, "owned by the hub")
		before := f.create(t, "before")
		refused := f.retitle(t, owned, "spoke title")
		after := f.create(t, "after")

		err := f.sync(t)
		require.ErrorIs(t, err, ErrFederationPushQuarantined)
		require.ErrorContains(t, err, "external root owns", "status names the refusal")
		require.True(t, f.onHub(t, before))
		require.True(t, f.onHub(t, after))
		rows := f.quarantines(t)
		require.Len(t, rows, 1)
		require.Equal(t, []string{refused.UID}, rows[0].EventUIDs)

		// Later passes hold the same task and deliver everything else.
		f.comment(t, owned, "waits with the title", "")
		f.comment(t, before, "goes out", "")
		sent := f.ingests.Load()
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.EqualValues(t, 1, f.ingests.Load()-sent, "a known refusal costs no extra request")
		require.Equal(t, []string{"goes out"}, f.hubComments(t, before))
		require.Empty(t, f.hubComments(t, owned))
		require.Len(t, f.pending(t), 2)
		_, err = f.store.DisableFederationPushWhenSettled(t.Context(), f.project.ID, f.store.InstanceUID())
		require.ErrorIs(t, err, db.ErrFederationPushPending)

		f.skip(t, rows[0].ID)
		require.NoError(t, f.sync(t))
		require.Equal(t, []string{"waits with the title"}, f.hubComments(t, owned))
		require.Empty(t, f.pending(t))
		hubIssue, err := f.hub.DB.IssueByUID(t.Context(), owned.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "owned by the hub", hubIssue.Title)
	})
}

// An edit that was sent alone would let the hub create the next occurrence of
// a task the spoke had already reopened.
func TestSyncFederationSplitKeepsCloseAndReopenTogether(t *testing.T) {
	eachHoldBackend(t, func(t *testing.T, f *holdFixture) {
		ctx := t.Context()
		owned := f.hubOwned(t, "owned by the hub")
		rule, _, err := f.hub.DB.CreateRecurrence(ctx, db.CreateRecurrenceIn{ProjectID: f.hubProject.ID, Actor: "worker", Rule: "FREQ=WEEKLY", DTStart: "2026-10-12", Timezone: "UTC", Template: db.RecurrenceTemplate{Title: "weekly report"}})
		require.NoError(t, err)
		first, err := f.hub.DB.MaterializeNext(ctx, rule.ID, "2026-10-12", "worker")
		require.NoError(t, err)
		hubTask, err := f.hub.DB.IssueByID(ctx, first.NewIssueID)
		require.NoError(t, err)
		require.NoError(t, f.sync(t))
		task, err := f.store.IssueByUID(ctx, hubTask.UID, db.IncludeDeletedNo)
		require.NoError(t, err)

		_, _, _, err = f.store.CloseIssue(ctx, task.ID, "done", "worker", "", nil)
		require.NoError(t, err)
		f.retitle(t, owned, "spoke title")
		f.create(t, "between")
		_, _, _, err = f.store.ReopenIssue(ctx, task.ID, "worker")
		require.NoError(t, err)

		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		current, err := f.hub.DB.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "open", current.Status)
		issues, err := f.hub.DB.ListIssues(ctx, db.ListIssuesParams{ProjectID: f.hubProject.ID})
		require.NoError(t, err)
		require.Equal(t, 1, countTitle(issues, "weekly report"))
	})
}

func countTitle(issues []db.Issue, title string) int {
	n := 0
	for _, issue := range issues {
		if issue.Title == title {
			n++
		}
	}
	return n
}

func TestSyncFederationParentCycleArrivesAfterUnlinkAndRetry(t *testing.T) {
	eachHoldBackend(t, func(t *testing.T, f *holdFixture) {
		ctx := t.Context()
		a, b := f.create(t, "a"), f.create(t, "b")
		require.NoError(t, f.sync(t))
		hubA, err := f.hub.DB.IssueByUID(ctx, a.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		hubB, err := f.hub.DB.IssueByUID(ctx, b.UID, db.IncludeDeletedNo)
		require.NoError(t, err)
		_, _, err = f.hub.DB.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: hubA.ID, ToIssueID: hubB.ID, Type: "parent", Author: "worker"}, parentLinkEvent("issue.linked", hubA, hubB))
		require.NoError(t, err)
		link := f.link(t, "issue.linked", b, a)
		f.comment(t, a, "after the link", "")
		other := f.create(t, "unrelated")

		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.True(t, f.onHub(t, other))
		rows := f.quarantines(t)
		require.Len(t, rows, 1)

		_, err = f.store.DeleteLinkAndEvent(ctx, link, parentLinkEvent("issue.unlinked", b, a))
		require.NoError(t, err)
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.Empty(t, f.hubComments(t, a), "both endpoints wait")
		f.retry(t, rows[0].ID)
		require.NoError(t, f.sync(t))
		require.Equal(t, []string{"after the link"}, f.hubComments(t, a))
		require.Empty(t, f.pending(t))
	})
}

func TestSyncFederationHoldsReplyChain(t *testing.T) {
	eachHoldBackend(t, func(t *testing.T, f *holdFixture) {
		a := f.hubOwned(t, "a")
		b, c := f.create(t, "b"), f.create(t, "c")
		require.NoError(t, f.sync(t))
		f.retitle(t, a, "spoke title")
		first := f.comment(t, a, "on a", "")
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)

		// Each reply reaches the next page, so the hold must outlive a page.
		SetPushPageLimitForTest(t, 1)
		second := f.comment(t, b, "replies to a", first.UID)
		f.comment(t, c, "replies to b", second.UID)
		other := f.create(t, "unrelated")
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.Empty(t, f.hubComments(t, b))
		require.Empty(t, f.hubComments(t, c))
		require.True(t, f.onHub(t, other))

		f.skip(t, f.quarantines(t)[0].ID)
		require.NoError(t, f.sync(t))
		require.Equal(t, []string{"replies to a"}, f.hubComments(t, b))
		require.Equal(t, []string{"replies to b"}, f.hubComments(t, c))
	})
}

// Two refused tasks sit among good work on several pages. One answer is lost
// after the hub stored the events, and every pass starts from stored state.
func TestSyncFederationSplitDeliversEachGoodChangeOnce(t *testing.T) {
	eachHoldBackend(t, func(t *testing.T, f *holdFixture) {
		SetPushPageLimitForTest(t, 5)
		one, two := f.hubOwned(t, "one"), f.hubOwned(t, "two")
		var good []db.Issue
		for i := range 14 {
			switch i {
			case 3:
				f.retitle(t, one, "spoke one")
			case 9:
				f.retitle(t, two, "spoke two")
			}
			good = append(good, f.create(t, fmt.Sprintf("good %d", i)))
		}
		lose := 2
		f.answer = func(_ http.ResponseWriter, _ []byte, next func()) bool {
			if lose--; lose != 0 {
				return false
			}
			next()
			panic(http.ErrAbortHandler)
		}
		require.Error(t, f.sync(t))
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.Len(t, f.quarantines(t), 2)
		issues, err := f.hub.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: f.hubProject.ID})
		require.NoError(t, err)
		for _, issue := range good {
			require.Equal(t, 1, countTitle(issues, issue.Title), issue.Title)
		}
		require.Len(t, f.pending(t), 2)
	})
}

func TestSyncFederationSplitLimits(t *testing.T) {
	f := newHoldFixture(t, "sqlite")
	var owned []db.Issue
	for i := range maxActiveFederationPushQuarantines + 1 {
		owned = append(owned, f.hubOwned(t, fmt.Sprintf("owned %d", i)))
	}
	for i, issue := range owned {
		f.retitle(t, issue, fmt.Sprintf("spoke %d", i))
	}
	last := f.create(t, "last")
	for range 4 {
		sent := f.ingests.Load()
		require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
		require.LessOrEqual(t, f.ingests.Load()-sent, int64(maxFederationPushSplitRequests+1))
	}
	sent := f.ingests.Load()
	require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
	require.EqualValues(t, 1, f.ingests.Load()-sent, "a full project does not look for more refused tasks")
	rows := f.quarantines(t)
	require.Len(t, rows, maxActiveFederationPushQuarantines)
	require.Len(t, f.pending(t), maxActiveFederationPushQuarantines+2, "nothing is dropped at the limit")
	status, err := f.store.FederationSyncStatusByProject(t.Context(), f.project.ID)
	require.NoError(t, err)
	require.Contains(t, *status.LastError, "retry or skip")

	f.skip(t, rows[0].ID)
	require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
	require.True(t, f.onHub(t, last))
}

// A refusal of the whole project says nothing about one task. It costs one
// request a pass and leaves one quarantine, however much work follows.
func TestSyncFederationProjectWideRefusalIsNotSplit(t *testing.T) {
	for _, refusal := range []api.ErrorBody{
		{Code: "cron_permission_denied", Message: "actor cannot observe cron runs"},
		{Code: "validation", Message: "federation ingest validation: project is not an enabled federation hub"},
		{Code: "validation", Message: "federation ingest validation: event 01CCCCCCCCCCCCCCCCCCCCCCCC origin mismatch"},
	} {
		t.Run(refusal.Code+"/"+refusal.Message, func(t *testing.T) {
			f := newHoldFixture(t, "sqlite")
			f.answer = func(w http.ResponseWriter, _ []byte, _ func()) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.MarshalWrite(w, api.ErrorEnvelope{Status: http.StatusBadRequest, Error: refusal})
				return true
			}
			for pass := range 3 {
				f.create(t, "first")
				f.create(t, "second")
				require.ErrorIs(t, f.sync(t), ErrFederationPushQuarantined)
				require.EqualValues(t, pass+1, f.ingests.Load())
				require.Len(t, f.quarantines(t), 1)
			}
			f.answer = nil
			f.retry(t, f.quarantines(t)[0].ID)
			require.NoError(t, f.sync(t))
			require.Empty(t, f.pending(t))
		})
	}
}

// movedHoldSpoke shares two projects with one hub.
type movedHoldSpoke struct {
	moveDeliverySpoke
	hub         *testenv.Env
	hubProjects []db.Project
}

func newMovedHoldSpoke(t *testing.T) movedHoldSpoke {
	t.Helper()
	hub, projects := newMoveDeliveryHub(t, "source", "destination")
	return movedHoldSpoke{moveDeliverySpoke: newMoveDeliverySpoke(t, hub, projects), hub: hub, hubProjects: projects}
}

func (s movedHoldSpoke) create(t *testing.T, store db.Storage, project int64, title string) db.Issue {
	t.Helper()
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project, Title: title, Author: "worker"})
	require.NoError(t, err)
	return issue
}

// refuseTitle makes the hub refuse the spoke's next title edit of the issue.
func (s movedHoldSpoke) refuseTitle(t *testing.T, issue db.Issue, project int) {
	t.Helper()
	ctx := t.Context()
	hubIssue, err := s.hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, _, err = s.hub.DB.CreateExternalRootBinding(ctx, db.CreateExternalRootBindingParams{
		ProjectID: s.hubProjects[project].ID, IssueID: hubIssue.ID, ConnectorInstance: "example", ExternalRootKey: "root",
		ExternalAccountKey: "account", Actor: "worker", ReceiveCommentsAfter: time.Now().UTC(),
	})
	require.NoError(t, err)
	title := "refused title"
	_, _, _, err = s.env.DB.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Actor: "worker"})
	require.NoError(t, err)
}

// requireGoesOn syncs a project in which a moved task waits, and checks that
// new work passes in both directions.
func (s movedHoldSpoke) requireGoesOn(t *testing.T, project int, rows int) {
	t.Helper()
	ctx := t.Context()
	out := s.create(t, s.env.DB, s.projects[project].ID, "spoke work")
	in := s.create(t, s.hub.DB, s.hubProjects[project].ID, "hub work")
	require.ErrorContains(t, s.sync(t, project), "a moved task waits")
	_, err := s.hub.DB.IssueByUID(ctx, out.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = s.env.DB.IssueByUID(ctx, in.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	status, err := s.env.DB.FederationSyncStatusByProject(ctx, s.projects[project].ID)
	require.NoError(t, err)
	require.Contains(t, *status.LastError, "a moved task waits")
	active, err := s.env.DB.ActiveFederationQuarantinesByProject(ctx, s.projects[project].ID)
	require.NoError(t, err)
	require.Len(t, active, rows)
}

// The hub answers 404 for a move whose task it does not know yet. That stopped
// the whole destination, sending and receiving.
func TestSyncFederationMoveThatIsEarlyWaitsAlone(t *testing.T) {
	ctx := t.Context()
	s := newMovedHoldSpoke(t)
	const other, destination = 0, 1
	held := s.create(t, s.env.DB, s.projects[destination].ID, "held")
	require.NoError(t, s.sync(t, destination))
	s.refuseTitle(t, held, destination)
	require.ErrorIs(t, s.sync(t, destination), ErrFederationPushQuarantined)

	moved := s.create(t, s.env.DB, s.projects[other].ID, "linked to the held task")
	_, _, err := s.env.DB.CreateLinkAndEvent(ctx,
		db.CreateLinkParams{FromIssueID: moved.ID, ToIssueID: held.ID, Type: "blocks", Author: "worker"},
		db.LinkEventParams{EventType: "issue.linked", EventIssueID: moved.ID, FromShortID: moved.ShortID, FromUID: moved.UID, ToShortID: held.ShortID, ToUID: held.UID, Actor: "worker"})
	require.NoError(t, err)
	moved, err = s.env.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	s.move(t, moved, other, destination)
	s.requireGoesOn(t, destination, 1)

	require.NoError(t, s.sync(t, other))
	require.ErrorIs(t, s.sync(t, destination), ErrFederationPushQuarantined)
	arrived, err := s.hub.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, s.hubProjects[destination].ID, arrived.ProjectID)
}

// A move carries the task's comments, so the hub needs an edited comment before
// the move. While that edit is held, or after it is skipped, only this task
// waits. A second move from the same project is not affected.
func TestSyncFederationMoveOfHeldCommentEditWaitsAlone(t *testing.T) {
	ctx := t.Context()
	s := newMovedHoldSpoke(t)
	const source, destination = 0, 1
	task := s.create(t, s.env.DB, s.projects[source].ID, "moves while held")
	ready := s.create(t, s.env.DB, s.projects[source].ID, "moves freely")
	comment, _, err := s.env.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: task.ID, Author: "worker", Body: "original"})
	require.NoError(t, err)
	require.NoError(t, s.sync(t, source))
	s.refuseTitle(t, task, source)
	_, _, _, err = s.env.DB.EditComment(ctx, db.EditCommentParams{IssueID: task.ID, CommentUID: comment.UID, Actor: "worker", Body: "edited"})
	require.NoError(t, err)
	require.ErrorIs(t, s.sync(t, source), ErrFederationPushQuarantined)
	task, err = s.env.DB.IssueByUID(ctx, task.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	s.move(t, task, source, destination)
	s.move(t, ready, source, destination)
	s.requireGoesOn(t, destination, 0)

	rows, err := s.env.DB.ActiveFederationQuarantinesByProject(ctx, s.projects[source].ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	_, err = s.env.DB.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: rows[0].ID, ProjectID: s.projects[source].ID, Actor: "worker"})
	require.NoError(t, err)
	require.NoError(t, s.sync(t, source))
	for range 2 {
		s.requireGoesOn(t, destination, 0)
	}
	arrived, err := s.hub.DB.IssueByUID(ctx, ready.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, s.hubProjects[destination].ID, arrived.ProjectID)
}

func TestFederationPushSubjects(t *testing.T) {
	issue, peer := "01AAAAAAAAAAAAAAAAAAAAAAAA", "01BBBBBBBBBBBBBBBBBBBBBBBB"
	for _, tc := range []struct {
		name    string
		event   db.Event
		want    []string
		related bool
	}{
		{name: "edit", event: db.Event{Type: "issue.updated", Payload: `{}`}, want: []string{issue}},
		{name: "creation does not join its link peer", event: db.Event{Type: "issue.created", Payload: `{"links":[{"type":"parent","to_issue_uid":"` + peer + `"}]}`}, related: true, want: []string{issue}},
		{name: "link", event: db.Event{Type: "issue.linked", Payload: `{"type":"blocks","from_uid":"` + peer + `","to_uid":"` + issue + `"}`}, want: []string{issue, peer}},
		{name: "link set", event: db.Event{Type: "issue.links_changed", Payload: `{"blocked_by_added_uids":["` + peer + `"]}`}, want: []string{issue, peer}},
		{name: "reply", event: db.Event{Type: "issue.commented", Payload: `{"reply_to_uid":"01CCCCCCCCCCCCCCCCCCCCCCCC"}`}, related: true, want: []string{issue, peer}},
		{name: "recurring task belongs to cron", event: db.Event{Type: "issue.created", Payload: `{"metadata":{"cron.occurrence":{}}}`}, want: []string{issue, federationCronSubject}},
		{name: "cron control belongs to cron", event: db.Event{Type: "project.metadata_updated", Payload: `{"diff":{"cron.pause":{"to":null}}}`}, want: []string{federationCronSubject}},
		{name: "project metadata", event: db.Event{Type: "project.metadata_updated", Payload: `{"diff":{"area":{"to":"x"}}}`}, want: []string{federationProjectSubject}},
		{name: "cron run", event: db.Event{Type: "cron.run.observed", Payload: `{"issue_uid":"` + issue + `"}`}, want: []string{federationCronSubject}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.event.Type, "issue.") {
				tc.event.IssueUID = &issue
			}
			if tc.related {
				tc.event.RelatedIssueUID = &peer
			}
			subject, joined := federationPushSubjects(tc.event)
			got := append([]string{subject}, joined...)
			slices.Sort(got)
			slices.Sort(tc.want)
			require.Equal(t, tc.want, slices.Compact(got))
		})
	}
}

// SQLite spokes and hubs exchanged text with a NUL character before Kata
// refused it in new text. A hub that refused that history would hold it back.
func TestSyncFederationSQLiteHubStillTakesNULText(t *testing.T) {
	f := newHoldFixture(t, "sqlite")
	issue := f.create(t, "Build fails")
	f.comment(t, issue, "cut\x00off", "")
	require.NoError(t, f.sync(t))
	require.Equal(t, []string{"cut\x00off"}, f.hubComments(t, issue))
	require.Empty(t, f.quarantines(t))
}
