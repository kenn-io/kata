package daemon_test

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

type projectLookupGateStorage struct {
	db.Storage
	projectID int64
	lookups   atomic.Int64
	entered   chan struct{}
	release   chan struct{}
}

func (s *projectLookupGateStorage) ProjectByID(ctx context.Context, projectID int64) (db.Project, error) {
	// Project policy admission and route validation precede the post-subscribe
	// existence check. Pause that final check, after headers have been flushed.
	if projectID == s.projectID && s.lookups.Add(1) == 3 {
		close(s.entered)
		<-s.release
	}
	return s.Storage.ProjectByID(ctx, projectID)
}

func mkProject(t *testing.T, env *testenv.Env, _ string, name string) int64 {
	t.Helper()
	p, err := env.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	// Register env for issuePath's int64→short_id resolution.
	currentEnvForIssuePath = env
	t.Cleanup(func() {
		if currentEnvForIssuePath == env {
			currentEnvForIssuePath = nil
		}
	})
	return p.ID
}

func mkIssue(t *testing.T, env *testenv.Env, projectID int64, title string) db.Issue {
	t.Helper()
	is, _ := mkIssueWithEvent(t, env, projectID, title)
	return is
}

func mkIssueWithEvent(t *testing.T, env *testenv.Env, projectID int64, title string) (db.Issue, db.Event) {
	t.Helper()
	is, evt, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: title, Author: "tester",
	})
	require.NoError(t, err)
	return is, evt
}

// setupLiveSSE creates a project, injects a sentinel issue, opens an SSE
// stream just before that sentinel, and consumes the sentinel frame so the
// returned framer is parked in the live wakeup loop. Use this when a test
// needs to exercise post-drain handler behavior (e.g. broadcaster races,
// purge-reset rechecks) and must not have the events under test land in the
// initial drain phase.
func setupLiveSSE(t *testing.T, env *testenv.Env) (int64, db.Issue, *sseFramer) {
	t.Helper()
	pid := mkProject(t, env, "github.com/test/a", "a")
	sentinelIssue, sentinelEvt := mkIssueWithEvent(t, env, pid, "sentinel")

	hwm, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	resp := openSSE(t, env, "after_id="+strconv.FormatInt(hwm-1, 10), nil)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, 200, resp.StatusCode)

	framer := newSSEFramer(resp.Body)
	first, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "sentinel drain frame should arrive")
	require.Equal(t, strconv.FormatInt(sentinelEvt.ID, 10), first.id)
	return pid, sentinelIssue, framer
}

func eventFilterFixture(t *testing.T) (*testenv.Env, int64, func()) {
	t.Helper()
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	job, _, err := env.DB.PutCronJob(t.Context(), db.PutCronJob{ProjectID: pid, Name: "Inspect", Actor: "operator", Definition: cronHTTPDefinition(t)})
	require.NoError(t, err)
	return env, pid, func() {
		observeCronFleetRun(t, env, pid, job, map[string]any{"status": "succeeded"})
	}
}

func TestPollEvents_TypeFilters(t *testing.T) {
	env, pid, observe := eventFilterFixture(t)
	ctx := t.Context()
	after, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)
	observe()
	issue := mkIssue(t, env, pid, "Work")
	observe()
	_, err = env.DB.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "tester", Patch: map[string]jsontext.Value{"color": jsontext.Value(`"blue"`)},
	})
	require.NoError(t, err)
	_, closed, _, err := env.DB.CloseIssueWithEvents(ctx, issue.ID, "done", "tester", "Finished the work.", nil)
	require.NoError(t, err)
	require.Len(t, closed, 1)
	observe()
	head, err := env.DB.MaxEventID(ctx)
	require.NoError(t, err)

	project := projectPath(pid) + "/events"
	for _, path := range []string{project, "/api/v1/events"} {
		var page api.PollEventsBody
		envGetJSON(t, env, fmt.Sprintf("%s?after_id=%d&exclude_type=cron.run.&limit=3", path, after), &page)
		require.Len(t, page.Events, 3)
		require.Equal(t, "issue.created", page.Events[0].Type)
		require.Equal(t, "issue.metadata_updated", page.Events[1].Type)
		require.Equal(t, "issue.closed", page.Events[2].Type)
		require.Equal(t, closed[0].ID, page.NextAfterID)

		envGetJSON(t, env, fmt.Sprintf("%s?after_id=%d&exclude_type=cron.run.", path, page.NextAfterID), &page)
		require.Empty(t, page.Events)
		require.Equal(t, head, page.NextAfterID)
		require.False(t, page.ResetRequired)

		envGetJSON(t, env, path+"?type=issue.", &page)
		require.Len(t, page.Events, 3)
		envGetJSON(t, env, path+"?type=cron.run.&type=issue.c&exclude_type=issue.cr&exclude_type=cron.", &page)
		require.Len(t, page.Events, 1)
		require.Equal(t, closed[0].ID, page.Events[0].EventID)
	}
	var history api.PollEventsBody
	envGetJSON(t, env, project+"?issue="+issue.UID+"&type=issue.meta&limit=1&include_effective_close_event_uid=true", &history)
	require.Len(t, history.Events, 1)
	require.Equal(t, "issue.metadata_updated", history.Events[0].Type)
	require.Equal(t, closed[0].UID, history.EffectiveCloseEventUID)
	envGetJSON(t, env, fmt.Sprintf("%s?issue=%s&type=cron.&after_id=%d", project, issue.UID, after), &history)
	require.Empty(t, history.Events)
	require.Equal(t, after, history.NextAfterID)
}

func TestPollEvents_EmptyResultIsNonNullArray(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envGetRaw(t, env, "/api/v1/events?after_id=0&limit=10")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"events":[]`, "must be empty array, never null")
	assert.Contains(t, body, `"reset_required":false`)
	assert.Contains(t, body, `"next_after_id":0`)
	assert.NotContains(t, body, `"reset_after_id"`, "ordinary polls omit the reset-only cursor")
}

func TestPollEvents_ReturnsEventsAndAdvancesCursor(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	first := mkIssue(t, env, pid, "first")
	mkIssue(t, env, pid, "second")
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)

	var b struct {
		ResetRequired bool `json:"reset_required"`
		Events        []struct {
			EventID      int64   `json:"event_id"`
			Type         string  `json:"type"`
			ProjectUID   string  `json:"project_uid"`
			IssueUID     *string `json:"issue_uid"`
			IssueShortID *string `json:"issue_short_id"`
		} `json:"events"`
		NextAfterID int64 `json:"next_after_id"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=0&limit=10", &b)
	require.Len(t, b.Events, 3)
	assert.Equal(t, int64(1), b.Events[0].EventID)
	assert.Equal(t, int64(2), b.Events[1].EventID)
	assert.Equal(t, "project.created", b.Events[0].Type)
	assert.Equal(t, "issue.created", b.Events[1].Type)
	assert.Equal(t, project.UID, b.Events[1].ProjectUID)
	require.NotNil(t, b.Events[1].IssueUID)
	assert.Equal(t, first.UID, *b.Events[1].IssueUID)
	require.NotNil(t, b.Events[1].IssueShortID, "envelope must surface joined issue_short_id")
	assert.Equal(t, first.ShortID, *b.Events[1].IssueShortID)
	assert.Equal(t, int64(3), b.NextAfterID, "advances to max event id")
	assert.False(t, b.ResetRequired)
}

func TestPollEvents_OmitsTokenEvents(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "first")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	var b struct {
		Events []struct {
			EventID int64  `json:"event_id"`
			Type    string `json:"type"`
		} `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=0&limit=10", &b)
	require.Len(t, b.Events, 2)
	assert.Equal(t, "project.created", b.Events[0].Type)
	assert.Equal(t, "issue.created", b.Events[1].Type)
}

// TestEvents_PayloadIncludesShortIDNotNumber pins the wire-level rename:
// each event row emits issue_short_id (joined from issues.short_id) and
// issue_uid, and does NOT carry an issue_number field. The check is on raw
// JSON keys (not a typed struct) so a regression that re-introduces
// issue_number would surface.
func TestEvents_PayloadIncludesShortIDNotNumber(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	created := mkIssue(t, env, pid, "evtest")

	var raw struct {
		Events []map[string]any `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/projects/"+strconv.FormatInt(pid, 10)+"/events?after_id=0&limit=10", &raw)
	require.Len(t, raw.Events, 2)
	issueEvent := raw.Events[1]
	assert.Equal(t, "issue.created", issueEvent["type"])
	assert.NotZero(t, issueEvent["hlc_physical_ms"])
	assert.NotNil(t, issueEvent["hlc_counter"])
	assert.Regexp(t, `^[a-f0-9]{64}$`, issueEvent["content_hash"])
	assert.Equal(t, created.ShortID, issueEvent["issue_short_id"])
	assert.Equal(t, created.UID, issueEvent["issue_uid"])
	_, hasNum := issueEvent["issue_number"]
	assert.False(t, hasNum, "issue_number must not appear in event envelope")
}

func TestPollEvents_UIDsIncludeRelatedIssue(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	from := mkIssue(t, env, pid, "from")
	to := mkIssue(t, env, pid, "to")
	project, err := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, err)
	_, _, err = env.DB.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
		FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "tester",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "tester",
	})
	require.NoError(t, err)

	var b struct {
		Events []struct {
			Type                string  `json:"type"`
			ProjectUID          string  `json:"project_uid"`
			IssueUID            *string `json:"issue_uid"`
			IssueShortID        *string `json:"issue_short_id"`
			RelatedIssueUID     *string `json:"related_issue_uid"`
			RelatedIssueShortID *string `json:"related_issue_short_id"`
		} `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=3&limit=10", &b)
	require.Len(t, b.Events, 1)
	assert.Equal(t, "issue.linked", b.Events[0].Type)
	assert.Equal(t, project.UID, b.Events[0].ProjectUID)
	require.NotNil(t, b.Events[0].IssueUID)
	require.NotNil(t, b.Events[0].RelatedIssueUID)
	assert.Equal(t, from.UID, *b.Events[0].IssueUID)
	assert.Equal(t, to.UID, *b.Events[0].RelatedIssueUID)
	require.NotNil(t, b.Events[0].IssueShortID, "envelope must surface issue_short_id for linked events")
	require.NotNil(t, b.Events[0].RelatedIssueShortID, "envelope must surface related_issue_short_id for linked events")
	assert.Equal(t, from.ShortID, *b.Events[0].IssueShortID)
	assert.Equal(t, to.ShortID, *b.Events[0].RelatedIssueShortID)
}

// Cross-project link events reference a related issue in another project;
// the envelope must still hydrate its short_id (the join may not assume the
// related issue lives in the event's project).
func TestPollEvents_RelatedShortIDForCrossProjectLink(t *testing.T) {
	env := testenv.New(t)
	pidA := mkProject(t, env, "github.com/test/a", "a")
	pidB := mkProject(t, env, "github.com/test/b", "b")
	from := mkIssue(t, env, pidA, "from")
	to := mkIssue(t, env, pidB, "to")
	_, _, err := env.DB.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
		FromIssueID: from.ID, ToIssueID: to.ID, Type: "blocks", Author: "tester",
	}, db.LinkEventParams{
		EventType: "issue.linked", EventIssueID: from.ID,
		FromShortID: from.ShortID, FromUID: from.UID,
		ToShortID: to.ShortID, ToUID: to.UID, Actor: "tester",
	})
	require.NoError(t, err)

	var b struct {
		Events []struct {
			Type                string  `json:"type"`
			IssueShortID        *string `json:"issue_short_id"`
			RelatedIssueUID     *string `json:"related_issue_uid"`
			RelatedIssueShortID *string `json:"related_issue_short_id"`
		} `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=0&limit=50", &b)
	var found bool
	for _, ev := range b.Events {
		if ev.Type != "issue.linked" {
			continue
		}
		found = true
		require.NotNil(t, ev.RelatedIssueUID)
		assert.Equal(t, to.UID, *ev.RelatedIssueUID)
		require.NotNil(t, ev.RelatedIssueShortID,
			"cross-project related issue must still hydrate related_issue_short_id")
		assert.Equal(t, to.ShortID, *ev.RelatedIssueShortID)
		require.NotNil(t, ev.IssueShortID)
		assert.Equal(t, from.ShortID, *ev.IssueShortID)
	}
	require.True(t, found, "expected an issue.linked event in the feed")
}

// Moving an issue leaves its historical events in the source project; those
// events must keep hydrating the issue's current short_id rather than going
// blank because the issue's project no longer matches the event's.
func TestPollEvents_IssueShortIDSurvivesMove(t *testing.T) {
	env := testenv.New(t)
	pidA := mkProject(t, env, "github.com/test/a", "a")
	pidB := mkProject(t, env, "github.com/test/b", "b")
	issue := mkIssue(t, env, pidA, "movable")
	moved, err := env.DB.MoveIssueProject(t.Context(), db.MoveIssueProjectIn{
		IssueID:       issue.ID,
		FromProjectID: pidA,
		ToProjectID:   pidB,
		IfMatchRev:    issue.Revision,
		Actor:         "tester",
	})
	require.NoError(t, err)

	var b struct {
		Events []struct {
			Type         string  `json:"type"`
			IssueShortID *string `json:"issue_short_id"`
		} `json:"events"`
	}
	envGetJSON(t, env,
		"/api/v1/projects/"+strconv.FormatInt(pidA, 10)+"/events?after_id=0&limit=50", &b)
	var found bool
	for _, ev := range b.Events {
		if ev.Type != "issue.created" {
			continue
		}
		found = true
		require.NotNil(t, ev.IssueShortID,
			"historical events must keep hydrating the moved issue's short_id")
		assert.Equal(t, moved.Issue.ShortID, *ev.IssueShortID)
	}
	require.True(t, found, "expected the issue.created event in the source project feed")
}

func TestPollEvents_NextAfterIDEchoesAfterIDOnEmpty(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "only")
	head, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	cursor := strconv.FormatInt(head, 10)

	resp, bs := envGetRaw(t, env, "/api/v1/events?after_id="+cursor+"&limit=10")
	require.Equal(t, 200, resp.StatusCode)
	body := string(bs)
	assert.Contains(t, body, `"next_after_id":`+cursor)
	assert.Contains(t, body, `"events":[]`)
}

func TestPollEvents_PerProjectFiltersOtherProjects(t *testing.T) {
	env := testenv.New(t)
	pa := mkProject(t, env, "github.com/test/a", "a")
	pb := mkProject(t, env, "github.com/test/b", "b")
	mkIssue(t, env, pa, "a1")
	mkIssue(t, env, pb, "b1")

	var b struct {
		Events []struct {
			ProjectID int64 `json:"project_id"`
		} `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/projects/"+strconv.FormatInt(pa, 10)+"/events?after_id=0&limit=10", &b)
	require.Len(t, b.Events, 2)
	assert.Equal(t, pa, b.Events[0].ProjectID)
	assert.Equal(t, pa, b.Events[1].ProjectID)
}

func TestPollEvents_ResetRequiredAfterPurge(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	is := mkIssue(t, env, pid, "doomed")
	_, err := env.DB.PurgeIssue(t.Context(), is.ID, "tester", nil)
	require.NoError(t, err)

	// Cursor below the reset → reset_required:true
	var b struct {
		ResetRequired bool  `json:"reset_required"`
		ResetAfterID  int64 `json:"reset_after_id"`
		Events        []struct {
			EventID int64 `json:"event_id"`
		} `json:"events"`
		NextAfterID int64 `json:"next_after_id"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=0&limit=10", &b)
	assert.True(t, b.ResetRequired)
	assert.Greater(t, b.ResetAfterID, int64(0))
	assert.Equal(t, b.ResetAfterID, b.NextAfterID, "next_after_id == reset_after_id when reset")
	assert.Len(t, b.Events, 0)

	// The purge left no event at or above the reset cursor, so resuming there
	// puts the cursor past MaxEventID. It must not count as past the head, or
	// the poller would loop on resets.
	hwm, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Greater(t, b.ResetAfterID, hwm)
	resume := "?after_id=" + strconv.FormatInt(b.ResetAfterID, 10)
	for _, path := range []string{"/api/v1/events", projectPath(pid) + "/events"} {
		var r struct {
			ResetRequired bool  `json:"reset_required"`
			NextAfterID   int64 `json:"next_after_id"`
		}
		envGetJSON(t, env, path+resume, &r)
		assert.False(t, r.ResetRequired, path)
		assert.Equal(t, b.ResetAfterID, r.NextAfterID, path)
	}
}

func TestPollEvents_TypeFilterDoesNotSkipConcurrentPurge(t *testing.T) {
	for _, scope := range []string{"unrestricted", "project", "issue"} {
		t.Run(scope, func(t *testing.T) {
			store := &purgeDuringResetCheckStore{}
			env := testenv.New(t, testenv.WithAuthToken("owner-token"), func(cfg *daemon.ServerConfig) {
				cfg.Auth.RequireTokenIdentity = scope == "issue"
				store.Storage, cfg.DB = cfg.DB, store
			})
			project, err := env.DB.CreateProject(t.Context(), "example-project")
			require.NoError(t, err)
			root := mkIssue(t, env, project.ID, "Root")
			headers := bearer("owner-token")
			switch scope {
			case "project":
				headers[requestProjectScopeHeader] = requestScopeValue(t, project.UID)
			case "issue":
				newScopedTokens(t, env, project, root)
				headers = bearer("worker-token")
			}
			issue, head := mkIssueWithEvent(t, env, project.ID, "Removed")
			store.afterCheck = func() {
				_, err := env.DB.PurgeIssue(t.Context(), issue.ID, "tester", nil)
				assert.NoError(t, err)
				// This excluded event moves the head past the reserved reset ID.
				_, _, err = env.DB.CreateComment(t.Context(), db.CreateCommentParams{IssueID: root.ID, Author: "tester", Body: "Later"})
				assert.NoError(t, err)
			}
			poll := func(after int64) api.PollEventsBody {
				path := fmt.Sprintf("/api/v1/events?after_id=%d&type=issue.created", after)
				resp, body := envDoRaw(t, env, http.MethodGet, path, nil, headers)
				require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				var page api.PollEventsBody
				require.NoError(t, json.Unmarshal(body, &page))
				return page
			}
			after := head.ID - 1
			page := poll(after)
			require.Empty(t, page.Events)
			require.False(t, page.ResetRequired)
			if scope == "unrestricted" {
				require.Equal(t, head.ID, page.NextAfterID)
			} else {
				// Restricted polls can only advance over rows they scanned.
				require.Equal(t, after, page.NextAfterID)
			}
			next := poll(page.NextAfterID)
			require.True(t, next.ResetRequired)
			require.Greater(t, next.ResetAfterID, head.ID)
		})
	}
}

func TestPollEvents_TypeFilterDoesNotSkipProjectCreatedAfterAdmission(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		cursor, err := store.MaxEventID(t.Context())
		require.NoError(t, err)
		const name = "created-after-admission"
		f = projectAccessFixtureWithStorage(t, f, projectAccessReleaseStore{
			Storage:         store,
			maxEventIDCalls: new(int),
			beforeMaxEventID: func(call int) {
				// The first poll's admitted projects exclude this new public project.
				if call == 1 {
					_, err := store.CreateProject(t.Context(), name)
					assert.NoError(t, err)
				}
			},
		})
		poll := func(after int64) api.PollEventsBody {
			t.Helper()
			path := fmt.Sprintf("/api/v1/events?after_id=%d&type=project.", after)
			status, _, body := f.request(t, http.MethodGet, path, "member", nil, nil)
			require.Equal(t, http.StatusOK, status, string(body))
			var page api.PollEventsBody
			require.NoError(t, json.Unmarshal(body, &page))
			require.False(t, page.ResetRequired)
			return page
		}
		page := poll(cursor)
		require.Empty(t, page.Events)
		assert.Equal(t, cursor, page.NextAfterID)
		next := poll(page.NextAfterID)
		require.Len(t, next.Events, 1)
		assert.Equal(t, "project.created", next.Events[0].Type)
		assert.Equal(t, name, next.Events[0].ProjectName)
	})
}

func TestPollEvents_CursorAheadOfHeadRequiresReset(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "existing")
	head, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	query := "?after_id=" + strconv.FormatInt(head+1000, 10)

	type pollBody struct {
		ResetRequired bool  `json:"reset_required"`
		ResetAfterID  int64 `json:"reset_after_id"`
		Events        []any `json:"events"`
		NextAfterID   int64 `json:"next_after_id"`
	}
	for _, path := range []string{"/api/v1/events", projectPath(pid) + "/events"} {
		var ahead pollBody
		envGetJSON(t, env, path+query, &ahead)
		assert.Equal(t, pollBody{ResetRequired: true, ResetAfterID: head, Events: []any{}, NextAfterID: head}, ahead, path)

		var atHead pollBody
		envGetJSON(t, env, path+"?after_id="+strconv.FormatInt(head, 10), &atHead)
		assert.False(t, atHead.ResetRequired, path)
		assert.Equal(t, head, atHead.NextAfterID, path)
	}
}

func TestPollEvents_LimitClampsAt1000(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	for range 3 {
		mkIssue(t, env, pid, "x")
	}
	resp, _ := envGetRaw(t, env, "/api/v1/events?after_id=0&limit=99999")
	assert.Equal(t, 200, resp.StatusCode, "values >1000 must clamp silently, not 400")
}

func TestPollEvents_LimitNonPositiveIs400(t *testing.T) {
	env := testenv.New(t)
	for _, q := range []string{"after_id=0&limit=0", "after_id=0&limit=-5"} {
		resp, bs := envGetRaw(t, env, "/api/v1/events?"+q)
		assertAPIError(t, resp.StatusCode, bs, 400, "validation")
	}
}

func TestPollEvents_NegativeAfterIDIs400(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	pidStr := strconv.FormatInt(pid, 10)
	paths := []string{
		"/api/v1/events?after_id=-1",
		"/api/v1/projects/" + pidStr + "/events?after_id=-1",
	}
	for _, p := range paths {
		resp, bs := envGetRaw(t, env, p)
		assertAPIError(t, resp.StatusCode, bs, 400, "validation")
	}
}

func TestPollEvents_LimitNonNumericIs400(t *testing.T) {
	env := testenv.New(t)
	resp, _ := envGetRaw(t, env, "/api/v1/events?after_id=0&limit=foo")
	assert.Equal(t, 400, resp.StatusCode)
}

func TestPollEvents_LimitAbsentUsesDefault(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "first")
	mkIssue(t, env, pid, "second")

	// No limit query param at all — should default to 100 and return every row.
	var b struct {
		Events []struct {
			EventID int64 `json:"event_id"`
		} `json:"events"`
	}
	envGetJSON(t, env, "/api/v1/events?after_id=0", &b)
	require.Len(t, b.Events, 3, "missing limit should default to pollLimitDefault, not reject the request")
}

// TestPollEvents_PerProject_NonPositiveProjectIDIs400 ensures that a request
// to /api/v1/projects/0/events does not silently fall through to the
// cross-project sentinel (projectID == 0) and leak every project's events.
func TestPollEvents_PerProject_NonPositiveProjectIDIs400(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envGetRaw(t, env, "/api/v1/projects/0/events?after_id=0&limit=10")
	assertAPIError(t, resp.StatusCode, bs, 400, "validation")
}

// TestPollEvents_PerProject_UnknownProjectIs404 mirrors sibling project-scoped
// handlers (e.g. issues/comments) which 404 with project_not_found rather
// than returning an empty list for a project that does not exist.
func TestPollEvents_PerProject_UnknownProjectIs404(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envGetRaw(t, env, "/api/v1/projects/9999/events?after_id=0&limit=10")
	assertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

func TestPollEvents_PerProject_SystemProjectIs404(t *testing.T) {
	env := testenv.New(t)
	sys, err := env.DB.SystemProject(t.Context())
	require.NoError(t, err)
	resp, bs := envGetRaw(t, env,
		"/api/v1/projects/"+strconv.FormatInt(sys.ID, 10)+"/events?after_id=0&limit=10")
	assertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

type sseFrame struct {
	id    string
	event string
	data  string
}

// sseFramer streams SSE frames from a single response body. Use Next() to
// pull one frame at a time so tests can synchronize between frames (e.g.,
// "wait for the drain frame before issuing the live mutation"). A single
// long-lived goroutine owns the bufio.Reader; concurrent ReadString on the
// same reader is undefined behavior.
type sseFramer struct {
	framesCh chan sseFrame
	doneCh   chan struct{}
}

func newSSEFramer(body io.Reader) *sseFramer {
	f := &sseFramer{
		framesCh: make(chan sseFrame, 8),
		doneCh:   make(chan struct{}),
	}
	go func() {
		defer close(f.framesCh)
		defer close(f.doneCh)
		rd := bufio.NewReader(body)
		cur := sseFrame{}
		for {
			s, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			line := strings.TrimRight(s, "\r\n")
			switch {
			case line == "":
				if cur.id != "" || cur.event != "" || cur.data != "" {
					f.framesCh <- cur
					cur = sseFrame{}
				}
			case strings.HasPrefix(line, ":"):
				// comment / heartbeat — ignore
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	return f
}

func (f *sseFramer) Next(t *testing.T, timeout time.Duration) (sseFrame, bool) {
	t.Helper()
	select {
	case fr, ok := <-f.framesCh:
		return fr, ok
	case <-time.After(timeout):
		return sseFrame{}, false
	}
}

// readSSEFramesUntilN is kept for tests that don't need per-frame
// synchronization (e.g., simple drain assertions). Internally it builds an
// sseFramer and pulls n frames or until the deadline.
func readSSEFramesUntilN(t *testing.T, body interface {
	Read([]byte) (int, error)
	Close() error
}, n int, timeout time.Duration) []sseFrame {
	t.Helper()
	framer := newSSEFramer(body)
	deadline := time.Now().Add(timeout)
	var frames []sseFrame
	for len(frames) < n {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return frames
		}
		fr, ok := framer.Next(t, remaining)
		if !ok {
			return frames
		}
		frames = append(frames, fr)
	}
	return frames
}

func openSSE(t *testing.T, env *testenv.Env, query string, header http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		env.URL+"/api/v1/events/stream?"+query, nil)
	require.NoError(t, err)
	maps.Copy(req.Header, header)
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := env.HTTP.Do(req) //nolint:gosec // G704: test server URL, not user-controlled
	require.NoError(t, err)
	return resp
}

func TestSSE_AcceptNegotiation(t *testing.T) {
	env := testenv.New(t)

	// Missing Accept → 406. envDoRaw doesn't add an Accept header on its own,
	// so this exercises the missing-header path.
	resp, bs := envDoRaw(t, env, http.MethodGet, "/api/v1/events/stream", nil, nil)
	assertAPIError(t, resp.StatusCode, bs, 406, "not_acceptable")

	// Wrong Accept → 406
	resp, _ = envDoRaw(t, env, http.MethodGet, "/api/v1/events/stream", nil,
		map[string]string{"Accept": "application/json"})
	assert.Equal(t, 406, resp.StatusCode)

	// Right Accept → 200
	sseResp := openSSE(t, env, "", http.Header{"Accept": []string{"text/event-stream"}})
	defer func() { _ = sseResp.Body.Close() }()
	assert.Equal(t, 200, sseResp.StatusCode)
	assert.Equal(t, "text/event-stream", sseResp.Header.Get("Content-Type"))

	// */* → 200
	sseResp2 := openSSE(t, env, "", http.Header{"Accept": []string{"*/*"}})
	defer func() { _ = sseResp2.Body.Close() }()
	assert.Equal(t, 200, sseResp2.StatusCode)
}

func TestSSE_CursorConflict(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envDoRaw(t, env, http.MethodGet, "/api/v1/events/stream?after_id=5", nil,
		map[string]string{"Accept": "text/event-stream", "Last-Event-ID": "10"})
	assertAPIError(t, resp.StatusCode, bs, 400, "cursor_conflict")
}

// TestSSE_CursorConflictPresenceBased pins the rule that detection is on
// query/header *key presence*, not on a non-empty value. A request with both
// Last-Event-ID and a present-but-empty ?after_id= must surface
// cursor_conflict, not silently win for the header.
func TestSSE_CursorConflictPresenceBased(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envDoRaw(t, env, http.MethodGet, "/api/v1/events/stream?after_id=", nil,
		map[string]string{"Accept": "text/event-stream", "Last-Event-ID": "5"})
	assertAPIError(t, resp.StatusCode, bs, 400, "cursor_conflict")
}

// TestSSE_NonGETReturnsAllowHeader pins that 405 responses include `Allow: GET`
// so a misrouted client can recover without scraping the message.
func TestSSE_NonGETReturnsAllowHeader(t *testing.T) {
	env := testenv.New(t)
	for _, method := range []string{
		http.MethodPost,
		http.MethodPut,
		http.MethodDelete,
		http.MethodConnect,
		http.MethodTrace,
		"BREW",
	} {
		resp, _ := envDoRaw(t, env, method, "/api/v1/events/stream", nil, nil)
		assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, "method=%s", method)
		assert.Equal(t, http.MethodGet, resp.Header.Get("Allow"), "method=%s", method)
	}
}

func TestSSE_HandshakeWritesConnectedComment(t *testing.T) {
	env := testenv.New(t)
	resp := openSSE(t, env, "", nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
	assert.Equal(t, "private, no-cache", resp.Header.Get("Cache-Control"))
	assert.Equal(t, "keep-alive", resp.Header.Get("Connection"))
	// Read first 16 bytes; should contain ": connected\n\n".
	buf := make([]byte, 16)
	_, err := resp.Body.Read(buf)
	require.NoError(t, err)
	assert.Contains(t, string(buf), ": connected")
}

func TestSSE_DrainEmitsExistingEventsInOrder(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "first")
	mkIssue(t, env, pid, "second")
	mkIssue(t, env, pid, "third")

	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, 200, resp.StatusCode)

	frames := readSSEFramesUntilN(t, resp.Body, 4, 2*time.Second)
	require.Len(t, frames, 4)
	assert.Equal(t, "1", frames[0].id)
	assert.Equal(t, "project.created", frames[0].event)
	assert.Equal(t, "2", frames[1].id)
	assert.Equal(t, "issue.created", frames[1].event)
	assert.Equal(t, "4", frames[3].id)
}

func TestSSE_DrainOmitsTokenEvents(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "first")
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)

	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, 200, resp.StatusCode)
	framer := newSSEFramer(resp.Body)

	first, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "project frame should arrive")
	assert.Equal(t, "project.created", first.event)
	second, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "issue frame should arrive")
	assert.Equal(t, "issue.created", second.event)
	_, ok = framer.Next(t, 150*time.Millisecond) //nolint:kennlint // deadlinetest: bounded absence checks that token creation produces no replay frame
	assert.False(t, ok, "token.created must not be emitted as a drain frame")
}

func TestSSE_PerProjectFilterExcludesOtherProjects(t *testing.T) {
	env := testenv.New(t)
	pa := mkProject(t, env, "github.com/test/a", "a")
	pb := mkProject(t, env, "github.com/test/b", "b")
	mkIssue(t, env, pa, "a1")
	mkIssue(t, env, pb, "b1")

	resp := openSSE(t, env, "project_id="+strconv.FormatInt(pa, 10)+"&after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()
	frames := readSSEFramesUntilN(t, resp.Body, 2, 2*time.Second)
	require.Len(t, frames, 2)
	assert.Equal(t, "1", frames[0].id)
	assert.Equal(t, "3", frames[1].id, "should see only project A events")
}

func TestSSE_ResetWhenCursorInsidePurgeGap(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	is := mkIssue(t, env, pid, "doomed")
	_, err := env.DB.PurgeIssue(t.Context(), is.ID, "tester", nil)
	require.NoError(t, err)

	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()

	frames := readSSEFramesUntilN(t, resp.Body, 1, 2*time.Second)
	require.Len(t, frames, 1)
	assert.Equal(t, "sync.reset_required", frames[0].event)
	assert.NotEmpty(t, frames[0].id)
	assert.Contains(t, frames[0].data, `"reset_after_id":`+frames[0].id)
}

func TestSSE_DrainFollowedByLiveBroadcast(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	mkIssue(t, env, pid, "first")

	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()
	framer := newSSEFramer(resp.Body)

	// Wait for the drain frame BEFORE creating the second issue. Otherwise
	// the second issue's commit could land before the SSE handler queries
	// EventsAfter, putting both events in the drain phase and not exercising
	// the live broadcast path.
	first, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "project drain frame should arrive")
	assert.Equal(t, "1", first.id)
	assert.Equal(t, "project.created", first.event)
	second, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "issue drain frame should arrive")
	assert.Equal(t, "2", second.id)
	assert.Equal(t, "issue.created", second.event)

	// Now create a second issue via HTTP so the handler fires a live broadcast.
	envPostJSON(t, env, projectPath(pid)+"/issues",
		map[string]string{"title": "second", "actor": "tester"}, nil)

	third, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "live frame should arrive after the broadcast")
	assert.Equal(t, "3", third.id)
	assert.Equal(t, "issue.created", third.event)
}

func TestProjectCreateBroadcastsLiveEvent(t *testing.T) {
	env := testenv.New(t)
	sub := env.Broadcaster.Subscribe(daemon.SubFilter{})
	defer sub.Unsub()

	envPostJSON(t, env, "/api/v1/projects", map[string]string{
		"name": "example-project", "actor": "user-a",
	}, nil)

	message := receiveMsg(t, sub.Ch, 2*time.Second, "project create")
	require.NotNil(t, message.Event)
	assert.Equal(t, "project.created", message.Event.Type)
	assert.Equal(t, "user-a", message.Event.Actor)
}

func TestProjectRenameBroadcastsLiveEvent(t *testing.T) {
	env := testenv.New(t)
	projectID := mkProject(t, env, "", "example-project")
	sub := env.Broadcaster.Subscribe(daemon.SubFilter{ProjectID: projectID})
	defer sub.Unsub()

	resp, body := envDoRaw(t, env, http.MethodPatch,
		projectPath(projectID), map[string]string{"name": "example-workspace", "actor": "user-a"}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	message := receiveMsg(t, sub.Ch, 2*time.Second, "project rename")
	require.NotNil(t, message.Event)
	assert.Equal(t, "project.renamed", message.Event.Type)
	assert.Equal(t, "user-a", message.Event.Actor)
}

func TestProjectMergeBroadcastsLiveEvent(t *testing.T) {
	env := testenv.New(t)
	targetID := mkProject(t, env, "", "example-project")
	sourceID := mkProject(t, env, "", "example-workspace")
	targetSub := env.Broadcaster.Subscribe(daemon.SubFilter{ProjectID: targetID})
	defer targetSub.Unsub()
	sourceSub := env.Broadcaster.Subscribe(daemon.SubFilter{ProjectID: sourceID})
	defer sourceSub.Unsub()

	envPostJSON(t, env, projectPath(targetID)+"/merge", map[string]any{
		"source_project_id": sourceID, "actor": "user-a",
	}, nil)

	message := receiveMsg(t, targetSub.Ch, 2*time.Second, "target project merge")
	require.NotNil(t, message.Event)
	assert.Equal(t, "project.merged", message.Event.Type)
	assert.Equal(t, "user-a", message.Event.Actor)

	reset := receiveMsg(t, sourceSub.Ch, 2*time.Second, "source project reset")
	assert.Equal(t, daemon.StreamKindReset, reset.Kind)
	assert.Equal(t, message.Event.ID, reset.ResetID)
	assert.Equal(t, sourceID, reset.ProjectID)
}

func TestSSE_ProjectMergeBetweenValidationAndSubscriptionResetsAndCloses(t *testing.T) {
	var gated *projectLookupGateStorage
	env := testenv.New(t, func(cfg *daemon.ServerConfig) {
		gated = &projectLookupGateStorage{
			Storage: cfg.DB,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		cfg.DB = gated
	})
	targetID := mkProject(t, env, "", "example-project")
	sourceID := mkProject(t, env, "", "example-workspace")
	gated.projectID = sourceID
	maxID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	response := openSSE(t, env,
		"project_id="+strconv.FormatInt(sourceID, 10)+"&after_id="+strconv.FormatInt(maxID, 10), nil)
	defer func() { _ = response.Body.Close() }()
	select {
	case <-gated.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not reach its post-subscription project existence check")
	}

	envPostJSON(t, env, projectPath(targetID)+"/merge", map[string]any{
		"source_project_id": sourceID, "actor": "user-a",
	}, nil)
	close(gated.release)

	framer := newSSEFramer(response.Body)
	reset, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "source stream should receive a terminal reset")
	assert.Equal(t, "sync.reset_required", reset.event)
	select {
	case <-framer.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("source stream remained open after its project merged")
	}
}

func TestSSE_LivePhaseOmitsTokenEvents(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")

	resp := openSSE(t, env, "after_id=1", nil)
	defer func() { _ = resp.Body.Close() }()
	framer := newSSEFramer(resp.Body)

	sys, err := env.DB.SystemProject(t.Context())
	require.NoError(t, err)
	_, tokenEvt, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: "secret-token",
		Actor:          "wesm",
		AdminActor:     db.BootstrapActor,
	})
	require.NoError(t, err)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(sys.ID, tokenEvt))
	_, ok := framer.Next(t, 150*time.Millisecond) //nolint:kennlint // deadlinetest: bounded absence checks that token creation produces no live frame
	assert.False(t, ok, "token.created must not be emitted as a live frame")

	envPostJSON(t, env, projectPath(pid)+"/issues",
		map[string]string{"title": "visible", "actor": "tester"}, nil)
	visible, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "normal live event should still arrive")
	assert.Equal(t, "issue.created", visible.event)
}

func TestSSE_UnscopedDBTokenExpiryClosesStream(t *testing.T) {
	env := testenv.New(t, testenv.WithRequireTokenIdentity())
	projectID := mkProject(t, env, "example-project", "example-project")
	token := strings.Repeat("x", 64)
	expiresAt := time.Now().UTC().Add(750 * time.Millisecond)
	_, _, err := env.DB.CreateAPIToken(t.Context(), db.CreateAPITokenParams{
		PlaintextToken: token, Actor: "worker", AdminActor: db.BootstrapActor,
		ExpiresAt: &expiresAt,
	})
	require.NoError(t, err)
	afterID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)

	resp := openSSE(t, env, "after_id="+strconv.FormatInt(afterID, 10),
		http.Header{"Authorization": {"Bearer " + token}})
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	framer := newSSEFramer(resp.Body)

	expiryWait := time.NewTimer(time.Until(expiresAt) + 10*time.Millisecond)
	defer expiryWait.Stop()
	<-expiryWait.C
	_, event, err := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: projectID, Title: "after expiry", Author: "worker",
	})
	require.NoError(t, err)
	env.Broadcaster.Broadcast(daemon.NewEventMsg(projectID, event))

	select {
	case <-framer.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("event stream stayed open after its database token expired")
	}
	_, ok := framer.Next(t, time.Second)
	assert.False(t, ok, "the expired token must not receive the event broadcast after expiry")
}

func TestSSE_SettingsResetKeepsStreamCursor(t *testing.T) {
	env := testenv.New(t)
	_, _, framer := setupLiveSSE(t, env)
	cursor, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	require.Positive(t, cursor)

	env.Broadcaster.Broadcast(daemon.NewResetMsg(0, 0))
	reset, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok)
	assert.Equal(t, "sync.reset_required", reset.event)
	assert.Equal(t, strconv.FormatInt(cursor, 10), reset.id)
	assert.Contains(t, reset.data, `"reset_after_id":`+strconv.FormatInt(cursor, 10))
}

func TestSSE_LiveResetClosesStream(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	is := mkIssue(t, env, pid, "doomed")

	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()
	framer := newSSEFramer(resp.Body)

	// Wait for the drain frame to be observed BEFORE issuing the purge.
	// Otherwise the purge cascade might delete the issue.created event row
	// before the drain query runs, so drain returns empty and the test only
	// sees the reset frame instead of the documented {drain, reset} pair.
	first, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "project drain frame should arrive")
	assert.Equal(t, "project.created", first.event)
	second, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "issue drain frame should arrive")
	assert.Equal(t, "issue.created", second.event)

	project, perr := env.DB.ProjectByID(t.Context(), pid)
	require.NoError(t, perr)
	purgeResp, _ := envDoRaw(t, env, http.MethodPost,
		issuePathRef(pid, is.ShortID, "actions/purge"),
		map[string]string{"actor": "tester"},
		map[string]string{"X-Kata-Confirm": "PURGE " + project.Name + "#" + is.ShortID})
	require.Equal(t, 200, purgeResp.StatusCode)

	reset, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok, "reset frame should arrive after purge")
	assert.Equal(t, "sync.reset_required", reset.event)

	// Reset frames are terminal: the handler returns and the body must EOF.
	// Without this assertion, a regression that keeps the SSE connection open
	// after sync.reset_required would still pass.
	select {
	case <-framer.doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not close after reset frame")
	}
}

func TestSSE_ParentReplaceEmitsTwoFrames(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "github.com/test/a", "a")
	first := mkIssue(t, env, pid, "first")   // initial parent
	second := mkIssue(t, env, pid, "second") // replacement parent
	child := mkIssue(t, env, pid, "child")

	// Initial parent link child → first.
	envPostJSON(t, env, issuePathRef(pid, child.ShortID, "links"),
		map[string]any{"actor": "tester", "type": "parent", "to_ref": first.ShortID}, nil)

	// Subscribe AFTER the initial link so we don't see its frame in the drain.
	maxID, err := env.DB.MaxEventID(t.Context())
	require.NoError(t, err)
	sseResp := openSSE(t, env, "after_id="+strconv.FormatInt(maxID, 10), nil)
	defer func() { _ = sseResp.Body.Close() }()

	// Re-parent child → second with replace.
	envPostJSON(t, env, issuePathRef(pid, child.ShortID, "links"),
		map[string]any{"actor": "tester", "type": "parent", "to_ref": second.ShortID, "replace": true}, nil)

	// Live phase delivers two frames in order: issue.unlinked then issue.linked.
	frames := readSSEFramesUntilN(t, sseResp.Body, 2, 2*time.Second)
	require.Len(t, frames, 2)
	assert.Equal(t, "issue.unlinked", frames[0].event)
	assert.Equal(t, "issue.linked", frames[1].event)
}

func TestSSE_UnknownProjectIDReturns404(t *testing.T) {
	env := testenv.New(t)
	resp, bs := envDoRaw(t, env, http.MethodGet, "/api/v1/events/stream?project_id=99999", nil,
		map[string]string{"Accept": "text/event-stream"})
	assertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

func TestSSE_SystemProjectIDReturns404(t *testing.T) {
	env := testenv.New(t)
	sys, err := env.DB.SystemProject(t.Context())
	require.NoError(t, err)
	resp, bs := envDoRaw(t, env, http.MethodGet,
		"/api/v1/events/stream?project_id="+strconv.FormatInt(sys.ID, 10), nil,
		map[string]string{"Accept": "text/event-stream"})
	assertAPIError(t, resp.StatusCode, bs, 404, "not_found")
}

func TestSSE_LiveHeartbeatKeepsConnectionAlive(t *testing.T) {
	// Connection should stay open for >100ms with empty DB and no events.
	// We don't wait for a 25s heartbeat; we only verify the stream isn't
	// immediately torn down.
	env := testenv.New(t)
	resp := openSSE(t, env, "after_id=0", nil)
	defer func() { _ = resp.Body.Close() }()

	// Read the : connected\n\n preamble.
	buf := make([]byte, 16)
	_, err := resp.Body.Read(buf)
	require.NoError(t, err)

	// No frames should arrive in 100ms with an empty DB.
	frames := readSSEFramesUntilN(t, resp.Body, 1, 100*time.Millisecond) //nolint:kennlint // deadlinetest: bounded absence checks that an empty database produces no SSE frames
	assert.Len(t, frames, 0)
}

type storageOnlyWrapper struct{ db.Storage }

func TestSSE_CursorAheadOfHeadResetsAndCloses(t *testing.T) {
	t.Run("non_empty_history", func(t *testing.T) {
		env := testenv.New(t)
		pid := mkProject(t, env, "https://github.com/example/a.git", "a")
		mkIssue(t, env, pid, "existing")
		head, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Positive(t, head)

		resp := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(head+1000, 10)},
		})
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		framer := newSSEFramer(resp.Body)
		reset, ok := framer.Next(t, 2*time.Second)
		require.True(t, ok, "ahead-of-head cursor must receive sync.reset_required")
		assert.Equal(t, "sync.reset_required", reset.event)
		assert.Equal(t, strconv.FormatInt(head, 10), reset.id)
		assert.Contains(t, reset.data, `"reset_after_id":`+strconv.FormatInt(head, 10))
		select {
		case <-framer.doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not close after ahead-of-head reset frame")
		}

		// Reconnecting at the returned reset cursor stays live and receives new events.
		resp2 := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(head, 10)},
		})
		defer func() { _ = resp2.Body.Close() }()
		framer2 := newSSEFramer(resp2.Body)
		envPostJSON(t, env, projectPath(pid)+"/issues",
			map[string]string{"title": "probe", "actor": "tester"}, nil)
		live, ok := framer2.Next(t, 2*time.Second)
		require.True(t, ok, "live event should arrive after reconnecting at reset cursor")
		assert.Equal(t, "issue.created", live.event)
		assert.Equal(t, strconv.FormatInt(head+1, 10), live.id)
	})

	t.Run("empty_database", func(t *testing.T) {
		env := testenv.New(t)
		resp := openSSE(t, env, "after_id=1000", nil)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		framer := newSSEFramer(resp.Body)
		reset, ok := framer.Next(t, 2*time.Second)
		require.True(t, ok, "ahead-of-head cursor on empty database must receive sync.reset_required")
		assert.Equal(t, "sync.reset_required", reset.event)
		assert.Equal(t, "0", reset.id)
		assert.Contains(t, reset.data, `"reset_after_id":0`)
		select {
		case <-framer.doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not close after empty-database ahead-of-head reset")
		}
	})

	t.Run("after_purge_resets_to_reserved_cursor_without_loop", func(t *testing.T) {
		env := testenv.New(t)
		pid := mkProject(t, env, "https://github.com/example/a.git", "a")
		doomed := mkIssue(t, env, pid, "doomed")
		purgeLog, err := env.DB.PurgeIssue(t.Context(), doomed.ID, "tester", nil)
		require.NoError(t, err)
		require.NotNil(t, purgeLog.PurgeResetAfterEventID)
		purgeCursor := *purgeLog.PurgeResetAfterEventID
		maxEventID, err := env.DB.MaxEventID(t.Context())
		require.NoError(t, err)
		require.Greater(t, purgeCursor, maxEventID, "precondition: purge reset cursor sits above max event row")

		resp := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(purgeCursor+1000, 10)},
		})
		defer func() { _ = resp.Body.Close() }()
		framer := newSSEFramer(resp.Body)
		reset, ok := framer.Next(t, 2*time.Second)
		require.True(t, ok, "ahead-of-head cursor after purge must receive sync.reset_required")
		assert.Equal(t, "sync.reset_required", reset.event)
		assert.Equal(t, strconv.FormatInt(purgeCursor, 10), reset.id)
		assert.Contains(t, reset.data, `"reset_after_id":`+strconv.FormatInt(purgeCursor, 10))
		select {
		case <-framer.doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("stream did not close after post-purge ahead-of-head reset")
		}

		// Reconnecting at purgeCursor must not trigger another reset and must deliver new events.
		resp2 := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(purgeCursor, 10)},
		})
		defer func() { _ = resp2.Body.Close() }()
		framer2 := newSSEFramer(resp2.Body)
		envPostJSON(t, env, projectPath(pid)+"/issues",
			map[string]string{"title": "after-purge", "actor": "tester"}, nil)
		live, ok := framer2.Next(t, 2*time.Second)
		require.True(t, ok, "live event should arrive after reconnecting at purge reset cursor")
		assert.Equal(t, "issue.created", live.event)
		assert.Equal(t, strconv.FormatInt(purgeCursor+1, 10), live.id)
	})

	t.Run("storage_without_ui_store_respects_purge_head", func(t *testing.T) {
		env := testenv.New(t, func(cfg *daemon.ServerConfig) {
			cfg.DB = storageOnlyWrapper{Storage: cfg.DB}
			cfg.UIStore = nil
		})
		pid := mkProject(t, env, "https://github.com/example/a.git", "a")
		doomed := mkIssue(t, env, pid, "doomed")
		purgeLog, err := env.DB.PurgeIssue(t.Context(), doomed.ID, "tester", nil)
		require.NoError(t, err)
		require.NotNil(t, purgeLog.PurgeResetAfterEventID)
		purgeCursor := *purgeLog.PurgeResetAfterEventID

		resp := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(purgeCursor+1000, 10)},
		})
		defer func() { _ = resp.Body.Close() }()
		framer := newSSEFramer(resp.Body)
		reset, ok := framer.Next(t, 2*time.Second)
		require.True(t, ok)
		assert.Equal(t, "sync.reset_required", reset.event)
		assert.Equal(t, strconv.FormatInt(purgeCursor, 10), reset.id)

		resp2 := openSSE(t, env, "project_id="+strconv.FormatInt(pid, 10), http.Header{
			"Last-Event-ID": {strconv.FormatInt(purgeCursor, 10)},
		})
		defer func() { _ = resp2.Body.Close() }()
		framer2 := newSSEFramer(resp2.Body)
		envPostJSON(t, env, projectPath(pid)+"/issues",
			map[string]string{"title": "probe", "actor": "tester"}, nil)
		live, ok := framer2.Next(t, 2*time.Second)
		require.True(t, ok)
		assert.Equal(t, "issue.created", live.event)
	})
}

func TestEventTypeFiltersRejectInvalidPrefixes(t *testing.T) {
	env := testenv.New(t)
	pid := mkProject(t, env, "", "example-project")
	for _, query := range []string{"type=", "exclude_type=", "type=issue.&type=", "exclude_type=&exclude_type=cron.", "type=%20", "exclude_type=%00", "type=%FF", "type=%ZZ"} {
		for _, path := range []string{"/api/v1/events", projectPath(pid) + "/events", "/api/v1/events/stream"} {
			t.Run(path+"?"+query, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, env.URL+path+"?"+query, nil)
				require.NoError(t, err)
				req.Header.Set("Accept", "*/*")
				resp, err := env.HTTP.Do(req) //nolint:gosec // loopback test server
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Contains(t, string(body), `"validation"`)
			})
		}
	}
}

func TestSSE_TypeFiltersReplayAndLive(t *testing.T) {
	env, pid, observe := eventFilterFixture(t)
	observe()
	issue := mkIssue(t, env, pid, "Work")
	resp := openSSE(t, env, "type=cron.run.&type=issue.&exclude_type=project.&exclude_type=cron.run.", nil)
	defer func() { _ = resp.Body.Close() }()
	framer := newSSEFramer(resp.Body)
	first, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok)
	require.Equal(t, "issue.created", first.event)

	observe()
	envPostJSON(t, env, issuePathRef(pid, issue.ShortID, "comments"), map[string]string{"actor": "tester", "body": "Progress"}, nil)
	next, ok := framer.Next(t, 2*time.Second)
	require.True(t, ok)
	require.Equal(t, "issue.commented", next.event)
}
