package federation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/activity"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/federationcoord"
	"go.kenn.io/kata/internal/testenv"
	katauid "go.kenn.io/kata/internal/uid"
)

func TestSyncFederationOncePullsAndAdvancesCursor(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	hubIssue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "from hub",
		Author:    "tester",
		Labels:    []string{"area:db"},
	})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: hubIssue.ID,
		Author:  "tester",
		Body:    "baseline note",
	})
	require.NoError(t, err)

	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "pull-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         meta.ProjectUID,
		"project_name":            meta.ProjectName,
		"replay_horizon_event_id": meta.ReplayHorizonEventID,
		"actor":                   "tester",
	}, &replica)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	})
	require.NoError(t, err)

	mirrored, err := spoke.DB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	syncStatus := requireFederationSyncStatus(t, spoke.DB, replica.Project.ID)
	assertStatusTimeSet(t, syncStatus.LastPullStartedAt)
	assertStatusTimeSet(t, syncStatus.LastPullSuccessAt)
	assert.Nil(t, syncStatus.LastErrorAt)
	assert.Nil(t, syncStatus.LastError)
	assert.Equal(t, "from hub", mirrored.Title)
	assertFoldedIssuesMatch(t, hub.DB, spoke.DB, hubProject.ID, replica.Project.ID, meta.ReplayHorizonEventID-1)

	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: hubIssue.ID,
		Author:  "tester",
		Body:    "after cursor",
	})
	require.NoError(t, err)
	beforeSecondSync, err := spoke.DB.MaxEventID(ctx)
	require.NoError(t, err)
	binding, err = spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	})
	require.NoError(t, err)
	afterSecondSync, err := spoke.DB.MaxEventID(ctx)
	require.NoError(t, err)
	assert.Equal(t, beforeSecondSync+1, afterSecondSync, "second sync should pull only the new hub event")
}

func TestClientOptsForCredentialPreservesAllowInsecureOptIn(t *testing.T) {
	opts := clientOptsForCredential(clientpkg.Opts{}, config.FederationCredential{
		AllowInsecure: true,
	})

	assert.True(t, opts.AllowInsecure)
	assert.Equal(t, defaultFederationClientTimeout, opts.Timeout)
}

func TestFederationRunnerUsesBindingEndpointWithStaleCredentialMetadata(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)

	var oldHubRequests atomic.Int64
	oldHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldHubRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	t.Cleanup(oldHub.Close)
	var targetHubRequests atomic.Int64
	targetHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHubRequests.Add(1)
		assert.Equal(t, "/api/v1/projects/42/federation/events", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"events":[],"next_after_id":0}`))
	}))
	t.Cleanup(targetHub.Close)

	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke,
		HubURL: targetHub.URL, HubProjectID: 42, HubProjectUID: project.UID,
		ReplayHorizonEventID: 1, AllowInsecure: true, Enabled: true,
	})
	require.NoError(t, err)
	credential := config.FederationCredential{
		HubURL: oldHub.URL, HubProjectID: 41, Token: "enrollment-token",
		AllowInsecure: true,
	}

	require.NoError(t, config.WriteFederationCredential(project.UID, credential))
	require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))
	assert.Zero(t, oldHubRequests.Load(), "sync used the stale credential endpoint")
	assert.Equal(t, int64(1), targetHubRequests.Load())
}

func TestFederationRunnerMakesParentDrainAvailableToPulledEventSink(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, _, err = hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "from hub",
		Author:    "tester",
	})
	require.NoError(t, err)
	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "runner-pull-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))

	var acquired atomic.Int32
	var released atomic.Int32
	var childReleased atomic.Int32
	var delivered atomic.Bool
	runner := &Runner{
		DB: spoke.DB,
		DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
			acquired.Add(1)
			return activity.NewLease(func() { released.Add(1) }, func() (*activity.Lease, bool) {
				return activity.NewLease(func() { childReleased.Add(1) }, nil), true
			}), true, nil
		},
		OnPulledEventsFrom: func(projectID int64, events []db.Event, fork activity.Admission) {
			require.Equal(t, spokeProject.ID, projectID)
			require.NotEmpty(t, events)
			require.NotNil(t, fork)
			child, admitted := fork()
			require.True(t, admitted)
			child.Release()
			delivered.Store(true)
		},
	}

	require.NoError(t, runner.RunOnce(ctx))
	assert.True(t, delivered.Load())
	assert.Equal(t, int32(3), acquired.Load(), "scan, sweep, and spoke pass should each acquire a lease")
	assert.Equal(t, acquired.Load(), released.Load())
	assert.Equal(t, int32(1), childReleased.Load())
}

func TestSyncFederationOnceDuplicateOnlyPullMaterializesStaleProjection(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	hubIssue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "from hub",
		Author:    "tester",
	})
	require.NoError(t, err)
	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "duplicate-pull-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         meta.ProjectUID,
		"project_name":            meta.ProjectName,
		"replay_horizon_event_id": meta.ReplayHorizonEventID,
		"actor":                   "tester",
	}, &replica)

	staleBinding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	creds := config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}
	var delivered []db.Event
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
	require.Error(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, staleBinding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	assert.Empty(t, delivered)
	_, err = spoke.DB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, staleBinding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	mirrored, err := spoke.DB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "from hub", mirrored.Title)
	var foundIssueEvent bool
	for _, event := range delivered {
		if event.IssueUID != nil && *event.IssueUID == hubIssue.UID {
			foundIssueEvent = true
		}
	}
	assert.NotEmpty(t, delivered, "retry of unadvanced duplicate page must deliver pulled events")
	assert.True(t, foundIssueEvent, "delivered events should include the recovered issue event")
}

func TestSyncFederationOnceReportsFreshPulledEvents(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	hubIssue, hubEvent, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "from hub",
		Author:    "tester",
	})
	require.NoError(t, err)
	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "pull-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	var delivered []db.Event

	err = SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}, clientpkg.Opts{}, func(projectID int64, events []db.Event) {
		require.Equal(t, spokeProject.ID, projectID)
		delivered = append(delivered, events...)
	})

	require.NoError(t, err)
	require.NotEmpty(t, delivered)
	var foundCreate bool
	for _, event := range delivered {
		if event.UID == hubEvent.UID {
			foundCreate = true
			require.NotNil(t, event.IssueUID)
			assert.Equal(t, hubIssue.UID, *event.IssueUID)
		}
	}
	assert.True(t, foundCreate, "fresh pulled events should include the hub issue creation")

	binding, err = spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)
	delivered = nil
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	assert.Empty(t, delivered, "duplicate/no-op pulls should not be delivered again")
}

func TestSyncFederationOnceAdvancesAcrossIncompleteBaselineLinkPage(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	hubProjectUID := mustTestUID(t)
	sourceUID := mustTestUID(t)
	targetUID := mustTestUID(t)
	project, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProjectUID)
	require.NoError(t, err)

	sourcePayload := `{
		"uid":"` + sourceUID + `",
		"short_id":"` + shortIDForSyncTest(sourceUID) + `",
		"title":"source",
		"body":"",
		"author":"hub",
		"status":"open",
		"metadata":{},
		"links":[{"type":"related","to_issue_uid":"` + targetUID + `"}],
		"created_at":"2026-05-23T12:00:00.000Z"
	}`
	targetPayload := `{
		"uid":"` + targetUID + `",
		"short_id":"` + shortIDForSyncTest(targetUID) + `",
		"title":"target",
		"body":"",
		"author":"hub",
		"status":"open",
		"metadata":{},
		"created_at":"2026-05-23T12:00:01.000Z"
	}`
	page1 := []api.EventEnvelope{
		syncTestEnvelope(t, 1, hubProjectUID, "hub", nil, nil, "project.federation_enabled",
			`{"project_uid":"`+hubProjectUID+`","project_name":"hub","metadata":{}}`),
		syncTestEnvelope(t, 2, hubProjectUID, "hub", &sourceUID, nil, "issue.snapshot", sourcePayload),
	}
	page2 := []api.EventEnvelope{
		syncTestEnvelope(t, 3, hubProjectUID, "hub", &targetUID, nil, "issue.snapshot", targetPayload),
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/42/federation/events", r.URL.Path)
		switch r.URL.Query().Get("after_id") {
		case "0":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{Events: page1, NextAfterID: 2}))
		case "2":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{Events: page2, NextAfterID: 3}))
		default:
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{Events: []api.EventEnvelope{}, NextAfterID: 3}))
		}
	}))
	t.Cleanup(hub.Close)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         42,
		HubProjectUID:        hubProjectUID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	}))
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), binding.PullCursorEventID)

	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	}))
	var linkCount int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM links
		 WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
		   AND type = 'related'`,
		project.ID).Scan(&linkCount))
	assert.Equal(t, 1, linkCount)
}

func TestSyncFederationOnceHandlesResetRequired(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		Enabled:              true,
	})
	require.NoError(t, err)

	polls := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			polls++
			if polls == 1 {
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					ResetRequired: true,
					ResetAfterID:  90,
					Events:        []api.EventEnvelope{},
					NextAfterID:   90,
				}))
				return
			}
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{},
				NextAfterID: 90,
			}))
		case "/api/v1/projects/42/federation/metadata":
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   91,
				BaselineThroughEventID: 91,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, polls, "reset should refresh metadata and re-poll from the new horizon")
	status := requireFederationSyncStatus(t, spoke.DB, project.ID)
	assertStatusTimeSet(t, status.LastPullStartedAt)
	assertStatusTimeSet(t, status.LastPullSuccessAt)
	assertStatusTimeSet(t, status.LastResetAt)
	assert.Nil(t, status.LastErrorAt)
	assert.Nil(t, status.LastError)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(90), binding.PullCursorEventID)
	assert.Equal(t, int64(91), binding.ReplayHorizonEventID)
}

func TestFormerLeaderLeavesHubAnswerUnrecorded(t *testing.T) {
	const events = "/api/v1/projects/42/federation/events"
	type hubAnswer func(w http.ResponseWriter, r *http.Request, project db.Project, pending db.Event, loseLease func())
	for _, tc := range []struct {
		name string
		push bool
		hub  hubAnswer
	}{
		{name: "conflicting push", push: true, hub: func(w http.ResponseWriter, _ *http.Request, _ db.Project, _ db.Event, loseLease func()) {
			loseLease()
			http.Error(w, "refused", http.StatusConflict)
		}},
		{name: "push with every event refused", push: true, hub: func(w http.ResponseWriter, _ *http.Request, _ db.Project, pending db.Event, loseLease func()) {
			loseLease()
			assert.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				RefusedEvents: []api.FederationIngestRefusedEvent{{
					EventID: pending.ID, EventUID: pending.UID, Code: db.FederationProjectNotEnrolledCode, Message: "not enrolled",
				}},
			}))
		}},
		{name: "failed pull", hub: func(w http.ResponseWriter, _ *http.Request, _ db.Project, _ db.Event, loseLease func()) {
			loseLease()
			http.Error(w, "refused", http.StatusBadRequest)
		}},
		{name: "pull after a reset", hub: func(w http.ResponseWriter, r *http.Request, project db.Project, _ db.Event, loseLease func()) {
			switch {
			case r.URL.Path != events:
				assert.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
					ProjectID: 42, ProjectUID: project.UID, ProjectName: project.Name,
					ReplayHorizonEventID: 91, BaselineThroughEventID: 91,
				}))
			case r.URL.Query().Get("after_id") == "49":
				assert.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					ResetRequired: true, ResetAfterID: 90, Events: []api.EventEnvelope{}, NextAfterID: 90,
				}))
			default:
				loseLease()
				assert.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{Events: []api.EventEnvelope{}, NextAfterID: 90}))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, err := spoke.DB.CreateProject(ctx, "hub")
			require.NoError(t, err)
			binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            project.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               "http://127.0.0.1:1",
				HubProjectID:         42,
				HubProjectUID:        project.UID,
				ReplayHorizonEventID: 50,
				PullCursorEventID:    49,
				PushEnabled:          tc.push,
				Actor:                "tester",
				Enabled:              true,
			})
			require.NoError(t, err)
			var pending db.Event
			if tc.push {
				_, pending, err = spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
					ProjectID: project.ID, Title: "pending local", Author: "tester",
				})
				require.NoError(t, err)
			}

			var leaseLost atomic.Bool
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.hub(w, r, project, pending, func() { leaseLost.Store(true) })
			}))
			t.Cleanup(hub.Close)

			_, _, err = syncFederationOnceWithFence(ctx, spoke.DB, binding, config.FederationCredential{
				HubURL:       hub.URL,
				HubProjectID: 42,
				Token:        "token",
			}, tc.push, clientOptsWithDefault(clientpkg.Opts{}), nil, func(context.Context) error {
				if leaseLost.Load() {
					return errTestFederationLeaseLost
				}
				return nil
			})

			assert.ErrorIs(t, err, errTestFederationLeaseLost)
			_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
			assert.ErrorIs(t, err, db.ErrNotFound, "a former leader must not block its successor's pushes")
			status, err := spoke.DB.FederationSyncStatusByProject(ctx, project.ID)
			require.NoError(t, err)
			assert.Nil(t, status.LastError, "a former leader must not overwrite its successor's status")
			assert.Nil(t, status.LastResetAt, "a former leader must not move its successor's reset time")
		})
	}
}

func TestPullDoesNotResetProjectAfterLeaseLoss(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		Enabled:              true,
	})
	require.NoError(t, err)

	var leaseLost atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			assert.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				ResetRequired: true,
				ResetAfterID:  90,
				Events:        []api.EventEnvelope{},
				NextAfterID:   90,
			}))
		case "/api/v1/projects/42/federation/metadata":
			leaseLost.Store(true)
			assert.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   91,
				BaselineThroughEventID: 91,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	_, _, err = syncFederationOnceWithFence(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
	}, false, clientOptsWithDefault(clientpkg.Opts{}), nil, func(context.Context) error {
		if leaseLost.Load() {
			return errTestFederationLeaseLost
		}
		return nil
	})

	require.ErrorIs(t, err, errTestFederationLeaseLost)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(49), binding.PullCursorEventID, "a former leader must leave the reset to its successor")
	assert.Equal(t, int64(50), binding.ReplayHorizonEventID)
}

func TestSyncFederationOnceErrorsWhenResetStillRequiredAfterRefresh(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		Enabled:              true,
	})
	require.NoError(t, err)

	polls := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			polls++
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				ResetRequired: true,
				ResetAfterID:  90,
				Events:        []api.EventEnvelope{},
				NextAfterID:   90,
			}))
		case "/api/v1/projects/42/federation/metadata":
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   91,
				BaselineThroughEventID: 91,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
	})

	require.ErrorIs(t, err, ErrFederationResetRequired)
	assert.Equal(t, 2, polls)
	status := requireFederationSyncStatus(t, spoke.DB, project.ID)
	assertStatusTimeSet(t, status.LastPullStartedAt)
	assert.Nil(t, status.LastPullSuccessAt)
	assert.Nil(t, status.LastResetAt)
	assertStatusTimeSet(t, status.LastErrorAt)
	require.NotNil(t, status.LastError)
	assert.Contains(t, *status.LastError, ErrFederationResetRequired.Error())
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(90), binding.PullCursorEventID, "cursor stays at replay-horizon-1 instead of advancing to a still-reset poll response")
}

func TestSyncFederationOnceRecordsPullErrorStatus(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "hub unavailable", http.StatusBadGateway)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	status := requireFederationSyncStatus(t, spoke.DB, project.ID)
	assertStatusTimeSet(t, status.LastPullStartedAt)
	assert.Nil(t, status.LastPullSuccessAt)
	assertStatusTimeSet(t, status.LastErrorAt)
	require.NotNil(t, status.LastError)
	assert.Contains(t, *status.LastError, "returned 502")
}

func TestSyncFederationOnceRecordsClientConstructionErrorStatus(t *testing.T) {
	for _, futureClock := range []bool{false, true} {
		t.Run(fmt.Sprintf("future-clock=%t", futureClock), func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, err := spoke.DB.CreateProject(ctx, "hub")
			require.NoError(t, err)
			binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
				ProjectID:            project.ID,
				Role:                 db.FederationRoleSpoke,
				HubURL:               "http://example.com",
				HubProjectID:         42,
				HubProjectUID:        project.UID,
				ReplayHorizonEventID: 1,
				Enabled:              true,
			})
			require.NoError(t, err)

			var previousStart, previousSuccess time.Time
			if futureClock {
				previousSuccess = time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
				previousStart = previousSuccess.Add(time.Millisecond)
				require.NoError(t, spoke.DB.RecordFederationSyncPullSuccess(ctx, project.ID, previousSuccess))
				require.NoError(t, spoke.DB.RecordFederationSyncPullStarted(ctx, project.ID, previousStart))
			}

			err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
				Token: "token",
			})

			require.Error(t, err)
			status := requireFederationSyncStatus(t, spoke.DB, project.ID)
			assertStatusTimeSet(t, status.LastPullStartedAt)
			if futureClock {
				require.NotNil(t, status.LastPullSuccessAt)
				assert.Equal(t, previousSuccess, *status.LastPullSuccessAt)
			} else {
				assert.Nil(t, status.LastPullSuccessAt)
			}
			assertStatusTimeSet(t, status.LastErrorAt)
			require.NotNil(t, status.LastError)
			assert.Contains(t, *status.LastError, "http://example.com")
			if futureClock {
				assert.True(t, status.LastPullStartedAt.After(previousStart), "failed attempts must preserve monotonic recovery status")
				assert.False(t, status.LastErrorAt.Before(*status.LastPullStartedAt), "the failure must belong to the recorded attempt")
			}
		})
	}
}

func TestSyncFederationOncePushPoisonLeavesCursorUnchanged(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	localIssue, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	polled := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			http.Error(w, "poison batch", http.StatusConflict)
		case "/api/v1/projects/42/federation/events":
			polled = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"reset_required":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.ErrorIs(t, err, ErrFederationResetBlockedByQuarantine)
	require.True(t, polled, "a quarantined push still pulls")
	status, err := spoke.DB.FederationSyncStatusByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NotNil(t, status.LastError)
	require.Contains(t, *status.LastError, ErrFederationResetBlockedByQuarantine.Error())
	unchanged, err := spoke.DB.IssueByUID(ctx, localIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, localIssue.Title, unchanged.Title)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID)
	assert.Equal(t, int64(49), binding.PullCursorEventID)
	assert.Equal(t, int64(50), binding.ReplayHorizonEventID)
	pending, err := spoke.DB.PendingFederationPushEvents(ctx, project.ID, spoke.DB.InstanceUID(), 0, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, localEvent.ID, pending[0].ID)
}

func TestSyncFederationOncePushPoisonRecordsQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	issue, firstEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, secondEvent, err := spoke.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "tester",
		Body:    "second local event",
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/42/federation/events:ingest" {
			http.Error(w, "poison batch", http.StatusConflict)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	q, err := spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	assert.Equal(t, firstEvent.ID, q.FirstEventID)
	assert.Equal(t, secondEvent.ID, q.LastEventID)
	assert.Equal(t, []string{firstEvent.UID, secondEvent.UID}, q.EventUIDs)
	assert.Contains(t, q.Error, "returned 409")
}

func TestSyncFederationOnceValidationBadRequestRecordsQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/42/federation/events:ingest" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			require.NoError(t, json.NewEncoder(w).Encode(api.ErrorEnvelope{
				Status: http.StatusBadRequest,
				Error: api.ErrorBody{
					Code:    "validation",
					Message: "invalid federation batch",
				},
			}))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	q, err := spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
	assert.Equal(t, localEvent.ID, q.FirstEventID)
	assert.Equal(t, localEvent.ID, q.LastEventID)
	assert.Contains(t, q.Error, "returned 400")
}

func TestSyncFederationOnceUnsupportedSchemaDoesNotQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects/42/federation/events:ingest" {
			requests++
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, 30, body.SchemaVersion)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			require.NoError(t, json.NewEncoder(w).Encode(api.ErrorEnvelope{
				Status: http.StatusBadRequest,
				Error: api.ErrorBody{
					Code: "unsupported_federation_schema",
					Message: fmt.Sprintf("federation ingest schema_version %d is newer than hub schema_version %d",
						body.SchemaVersion, db.CurrentSchemaVersion()-1),
				},
			}))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	assert.Equal(t, 1, requests)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID)
	pending, err := spoke.DB.PendingFederationPushEvents(ctx, project.ID, spoke.DB.InstanceUID(), 0, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, localEvent.ID, pending[0].ID)
}

func TestSyncFederationOnceAutoRetriesLegacySchemaSkewQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: localEvent.ID,
		LastEventID:  localEvent.ID,
		EventUIDs:    []string{localEvent.UID},
		Error: `hub /api/v1/projects/42/federation/events:ingest returned 400: ` +
			`{"status":400,"error":{"code":"unsupported_federation_schema","message":"federation ingest schema_version 17 is newer than hub schema_version 14"}}`,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			requests++
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Len(t, body.Events, 1)
			assert.Equal(t, localEvent.ID, body.Events[0].EventID)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          1,
				PushCursorEventID: localEvent.ID,
			}))
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: 49}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.NoError(t, err)
	assert.Equal(t, 1, requests)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, localEvent.ID, binding.PushCursorEventID)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	var skipReason string
	require.NoError(t, spoke.DB.QueryRowContext(t.Context(), `
		SELECT skip_reason
		  FROM federation_quarantine
		 WHERE project_id = ?`,
		project.ID).Scan(&skipReason))
	assert.Equal(t, "retry: auto-retry after transient schema skew", skipReason)
}

func TestSyncFederationOnceAutoRetriesFormerPeerReferenceQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	localIssue, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	peerProject, err := spoke.DB.CreateProject(ctx, "peer-project")
	require.NoError(t, err)
	peerIssue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: peerProject.ID,
		Title:     "pending peer",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, linkEvent, err := spoke.DB.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: localIssue.ID,
		ToIssueID:   peerIssue.ID,
		Type:        "blocks",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: localIssue.ID,
		FromShortID:  localIssue.ShortID,
		FromUID:      localIssue.UID,
		ToShortID:    peerIssue.ShortID,
		ToUID:        peerIssue.UID,
		Actor:        "tester",
	})
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, err = spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: localEvent.ID,
		LastEventID:  linkEvent.ID,
		EventUIDs:    []string{localEvent.UID, linkEvent.UID},
		Error: `hub /api/v1/projects/42/federation/events:ingest returned 400: ` +
			`{"status":400,"error":{"code":"validation","message":` +
			`"federation ingest validation: event ` + linkEvent.UID +
			` references unknown issue ` + peerIssue.UID + `"}}`,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	ingestRequests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			ingestRequests++
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Len(t, body.Events, 2)
			assert.Equal(t, localEvent.ID, body.Events[0].EventID)
			assert.Equal(t, linkEvent.ID, body.Events[1].EventID)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          2,
				PushCursorEventID: linkEvent.ID,
			}))
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: 49}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.NoError(t, err)
	assert.Equal(t, 1, ingestRequests)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, linkEvent.ID, binding.PushCursorEventID)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	var skipReason string
	require.NoError(t, spoke.DB.QueryRowContext(t.Context(), `
		SELECT skip_reason
		  FROM federation_quarantine
		 WHERE project_id = ?`,
		project.ID).Scan(&skipReason))
	assert.Equal(t, "retry: auto-retry after deferred link peer fix", skipReason)
}

func TestAutoRetryFederationQuarantineRequiresExactFormerPeerMessage(t *testing.T) {
	legacyMessage := "federation ingest validation: event " +
		"01HZNQ7VFPK1XGD8R5MABCD4EA references unknown issue " +
		"01HZNQ7VFPK1XGD8R5MABCD4EB"
	for _, message := range []string{
		"additional validation: " + legacyMessage,
		legacyMessage + "; primary issue also missing",
	} {
		body, err := json.Marshal(api.ErrorEnvelope{
			Status: http.StatusBadRequest,
			Error: api.ErrorBody{
				Code:    "validation",
				Message: message,
			},
		})
		require.NoError(t, err)

		retry, reason := autoRetryFederationQuarantine(db.FederationQuarantine{
			Direction: db.FederationQuarantineDirectionPush,
			Error: "hub /api/v1/projects/42/federation/events:ingest returned 400: " +
				string(body),
		}, nil, "tester")

		assert.False(t, retry)
		assert.Empty(t, reason)
	}
}

func TestSyncFederationOnceNonLinkSecondaryReferenceQuarantineStillStopsBeforePush(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	unknownPeerUID := "01HZNQ7VFPK1XGD8R5MABCD4EB"
	_, err = spoke.DB.ExecContext(ctx,
		`UPDATE events SET related_issue_uid = ? WHERE id = ?`, unknownPeerUID, localEvent.ID)
	require.NoError(t, err)
	_, err = spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: localEvent.ID,
		LastEventID:  localEvent.ID,
		EventUIDs:    []string{localEvent.UID},
		Error: `hub /api/v1/projects/42/federation/events:ingest returned 400: ` +
			`{"status":400,"error":{"code":"validation","message":"federation ingest validation: event ` +
			localEvent.UID + ` references unknown issue ` + unknownPeerUID + `"}}`,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events:ingest") {
			requests++
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.ErrorIs(t, err, ErrFederationPushQuarantined)
	assert.Equal(t, 0, requests)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
}

func TestSyncFederationOnceUnknownPrimaryQuarantineStillStopsBeforePush(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: localEvent.ID,
		LastEventID:  localEvent.ID,
		EventUIDs:    []string{localEvent.UID},
		Error: `hub /api/v1/projects/42/federation/events:ingest returned 400: ` +
			`{"status":400,"error":{"code":"validation","message":` +
			`"federation ingest validation: issue.updated references unknown issue 01HZNQ7VFPK1XGD8R5MABCD4EB"}}`,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events:ingest") {
			requests++
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.ErrorIs(t, err, ErrFederationPushQuarantined)
	assert.Equal(t, 0, requests)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	require.NoError(t, err)
}

func TestSyncFederationOnceAfterQuarantineRetryPushesAgain(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending local",
		Author:    "tester",
	})
	require.NoError(t, err)
	recorded, err := spoke.DB.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID:    project.ID,
		Direction:    db.FederationQuarantineDirectionPush,
		FirstEventID: localEvent.ID,
		LastEventID:  localEvent.ID,
		EventUIDs:    []string{localEvent.UID},
		Error:        "hub rejected batch",
		CreatedAt:    time.Now().UTC(),
	})
	require.NoError(t, err)
	_, err = spoke.DB.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
		ID:        recorded.ID,
		ProjectID: project.ID,
		Actor:     "operator",
		Reason:    "hub upgraded",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			requests++
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Len(t, body.Events, 1)
			assert.Equal(t, localEvent.ID, body.Events[0].EventID)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          1,
				PushCursorEventID: localEvent.ID,
			}))
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: 49}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.NoError(t, err)
	assert.Equal(t, 1, requests)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, localEvent.ID, binding.PushCursorEventID)
}

func TestSyncFederationOnceResetBlockedByLocalEventCreatedDuringMetadataRefresh(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    0,
		Enabled:              true,
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				ResetRequired: true,
				ResetAfterID:  90,
				Events:        []api.EventEnvelope{},
				NextAfterID:   90,
			}))
		case "/api/v1/projects/42/federation/metadata":
			_, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
				ProjectID: project.ID,
				Title:     "created during reset",
				Author:    "tester",
			})
			require.NoError(t, err)
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   91,
				BaselineThroughEventID: 91,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.ErrorIs(t, err, ErrFederationResetBlockedByPendingPush)
	status := requireFederationSyncStatus(t, spoke.DB, project.ID)
	assertStatusTimeSet(t, status.LastPullStartedAt)
	assert.Nil(t, status.LastPullSuccessAt)
	assert.Nil(t, status.LastResetAt)
	assertStatusTimeSet(t, status.LastErrorAt)
	require.NotNil(t, status.LastError)
	assert.Contains(t, *status.LastError, ErrFederationResetBlockedByPendingPush.Error())
	_, err = spoke.DB.IssueByUID(ctx, mustIssueUIDByTitle(t, spoke.DB, "created during reset"), db.IncludeDeletedNo)
	require.NoError(t, err)
}

// A caller reads the binding before it waits for its sync turn, and an intent
// change can turn push on while it waits. The turn must guard its reset with
// the binding stored when the turn starts; the caller's read-only copy would
// reset without checking for local changes.
func TestSyncFederationPullOnlyOnceGuardsResetWithBindingStoredAtTurnStart(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	stored := db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 50,
		PullCursorEventID:    49,
		PushEnabled:          false,
		Actor:                "tester",
		Enabled:              true,
	}
	callerCopy, err := spoke.DB.UpsertFederationBinding(ctx, stored)
	require.NoError(t, err)
	stored.PushEnabled = true
	_, err = spoke.DB.UpsertFederationBinding(ctx, stored)
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "created after writes turned on",
		Author:    "tester",
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				ResetRequired: true,
				ResetAfterID:  90,
				Events:        []api.EventEnvelope{},
				NextAfterID:   90,
			}))
		case "/api/v1/projects/42/federation/metadata":
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   91,
				BaselineThroughEventID: 91,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationPullOnlyOnce(ctx, spoke.DB, callerCopy, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.ErrorIs(t, err, ErrFederationResetBlockedByPendingPush)
	_, err = spoke.DB.IssueByUID(ctx, mustIssueUIDByTitle(t, spoke.DB, "created after writes turned on"), db.IncludeDeletedNo)
	require.NoError(t, err)
}

func TestFederationMultiProjectEnrollmentSyncMatrix(t *testing.T) {
	type scenario struct {
		firstTaskBeforeEnrollment bool
		peerTaskBeforeEnrollment  bool
		eagerSync                 bool
		peerSyncsFirst            bool
	}
	var scenarios []scenario
	for _, firstBefore := range []bool{false, true} {
		for _, peerBefore := range []bool{false, true} {
			for _, eager := range []bool{false, true} {
				for _, peerFirst := range []bool{false, true} {
					scenarios = append(scenarios, scenario{firstBefore, peerBefore, eager, peerFirst})
				}
			}
		}
	}
	require.Len(t, scenarios, 16)

	for _, tc := range scenarios {
		name := fmt.Sprintf("first_before=%t/peer_before=%t/eager=%t/peer_first=%t",
			tc.firstTaskBeforeEnrollment, tc.peerTaskBeforeEnrollment, tc.eagerSync, tc.peerSyncsFirst)
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			hub := testenv.New(t)
			spoke := testenv.New(t)
			firstHub := matrixCreateHubProject(t, hub, "spoke-project")
			peerHub := matrixCreateHubProject(t, hub, "peer-project")
			firstLocal, err := spoke.DB.CreateProject(ctx, firstHub.Name)
			require.NoError(t, err)
			peerLocal, err := spoke.DB.CreateProject(ctx, peerHub.Name)
			require.NoError(t, err)
			firstEnrollment := matrixCreateEnrollment(t, hub, spoke, firstHub, "first-matrix-token")
			peerEnrollment := matrixCreateEnrollment(t, hub, spoke, peerHub, "peer-matrix-token")
			first := &matrixFederationProject{tag: "first", hub: firstHub, local: firstLocal,
				credential: matrixCredential(hub.URL, firstHub.ID, firstEnrollment.Token),
				before:     tc.firstTaskBeforeEnrollment}
			peer := &matrixFederationProject{tag: "peer", hub: peerHub, local: peerLocal,
				credential: matrixCredential(hub.URL, peerHub.ID, peerEnrollment.Token),
				before:     tc.peerTaskBeforeEnrollment}
			projects := []*matrixFederationProject{first, peer}
			syncOrder := []*matrixFederationProject{first, peer}
			if tc.peerSyncsFirst {
				syncOrder[0], syncOrder[1] = syncOrder[1], syncOrder[0]
			}

			for _, project := range projects {
				if project.before {
					project.issue = matrixCreateInitialState(t, spoke.DB, project.local, project.tag)
				}
			}
			linked := false
			if first.issue.ID != 0 && peer.issue.ID != 0 {
				matrixCreateCrossProjectLink(t, spoke.DB, first.issue, peer.issue)
				linked = true
			}
			syncEligible := func() {
				credentials := newMoveCredentialStore()
				for _, project := range projects {
					if project.enrolled {
						credentials[project.hub.UID] = project.credential
					}
				}
				for _, project := range syncOrder {
					if project.enrolled {
						matrixSyncProject(t, spoke.DB, project, credentials)
					}
				}
			}
			for _, project := range syncOrder {
				matrixAdoptProject(t, hub.DB, spoke.DB, hub.URL, project)
				if !project.before {
					project.issue = matrixCreateInitialState(t, spoke.DB, project.local, project.tag)
				}
				if !linked && first.enrolled && peer.enrolled && first.issue.ID != 0 && peer.issue.ID != 0 {
					matrixCreateCrossProjectLink(t, spoke.DB, first.issue, peer.issue)
					linked = true
				}
				if tc.eagerSync {
					syncEligible()
					if tc.peerSyncsFirst && project == peer && !first.enrolled && linked {
						matrixAssertLinkCount(t, spoke.DB, first.issue.UID, peer.issue.UID, 1)
					}
				}
			}
			require.True(t, linked)
			for _, project := range projects {
				project.issue = matrixApplyPostEnrollmentState(t, spoke.DB, project.issue, project.tag)
				if tc.eagerSync {
					syncEligible()
				}
			}
			syncEligible()
			syncEligible()

			for _, project := range projects {
				matrixAssertPortableState(t, hub.DB, project.hub.ID, project.issue.UID, project.tag)
				matrixAssertPushDrained(t, spoke.DB, project.local.ID)
			}
			matrixAssertLinkCount(t, hub.DB, first.issue.UID, peer.issue.UID, 1)
			matrixApplyHubFollowup(t, hub.DB, first, peer)
			syncEligible()
			matrixAssertPulledFollowup(t, spoke.DB, first, peer)
			matrixAssertPullCursors(t, hub.DB, spoke.DB, projects)

			beforeRepeat, err := spoke.DB.MaxEventID(ctx)
			require.NoError(t, err)
			syncEligible()
			afterRepeat, err := spoke.DB.MaxEventID(ctx)
			require.NoError(t, err)
			assert.Equal(t, beforeRepeat, afterRepeat)
			matrixAssertLinkCount(t, hub.DB, first.issue.UID, peer.issue.UID, 1)
		})
	}
}

func TestSyncFederationOncePushesAndAdvancesCursor(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "push-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	localIssue, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID,
		Title:     "from spoke",
		Author:    "tester",
	})
	require.NoError(t, err)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	})
	require.NoError(t, err)

	pushed, err := hub.DB.IssueByUID(ctx, localIssue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "from spoke", pushed.Title)
	binding, err = spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)
	assert.Equal(t, localEvent.ID, binding.PushCursorEventID)
	status := requireFederationSyncStatus(t, spoke.DB, spokeProject.ID)
	assertStatusTimeSet(t, status.LastPushStartedAt)
	assertStatusTimeSet(t, status.LastPushSuccessAt)
	assertStatusTimeSet(t, status.LastPullStartedAt)
	assertStatusTimeSet(t, status.LastPullSuccessAt)
	assert.Nil(t, status.LastErrorAt)
	assert.Nil(t, status.LastError)
}

func TestSyncAdoptionCloseHistoryDoesNotDeliverHooks(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	target := createFederatedHubForPush(t, hub)
	enrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &target.ID, Capabilities: "pull,push", Actor: "tester", AllowAdoptionSnapshotAuthors: true})
	require.NoError(t, err)
	project, err := spoke.DB.CreateProject(ctx, "local")
	require.NoError(t, err)
	former, err := spoke.DB.CreateProject(ctx, "former")
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: former.ID, Title: "Completed", Author: "tester"})
	require.NoError(t, err)
	issue, closed, _, err := spoke.DB.CloseIssue(ctx, issue.ID, "done", "alice", "Verified", []db.Evidence{{Type: "commit", SHA: "abc1234"}})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: former.ID, ToProjectID: project.ID, IfMatchRev: issue.Revision, Actor: "tester"})
	require.NoError(t, err)
	adopted, err := spoke.DB.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{ProjectID: project.ID, HubURL: hub.URL, HubProjectID: target.ID, HubProjectUID: target.UID, HubEventFeatures: db.SupportedEventFeatures, ReplayHorizonEventID: 1, Actor: "tester"})
	require.NoError(t, err)
	err = SyncFederationOnceWithPulledEvents(ctx, spoke.DB, adopted.Binding, config.FederationCredential{HubURL: hub.URL, HubProjectID: target.ID, Token: enrollment.Token}, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		for _, event := range events {
			assert.NotEqual(t, "issue.closed", event.Type)
		}
	})
	require.NoError(t, err)
	rows, err := spoke.DB.EventsByUIDs(ctx, former.ID, []string{closed.UID})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "alice", rows[0].Actor)
}

func TestSyncFederationOncePushEchoDoesNotDeliverPulledLocalEvent(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "push-echo-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	hubMaxEventID, err := hub.DB.MaxEventID(ctx)
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PullCursorEventID:    hubMaxEventID,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	localIssue, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID,
		Title:     "from spoke",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = spoke.DB.ExecContext(ctx, `UPDATE issues SET title='projection-only' WHERE id=?`, localIssue.ID)
	require.NoError(t, err)
	var delivered []db.Event

	observed := &pullMaterializationCounter{Store: spoke.DB}
	err = SyncFederationOnceWithPulledEvents(ctx, observed, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	})

	require.NoError(t, err)
	for _, event := range delivered {
		assert.NotEqual(t, localEvent.UID, event.UID, "push echo should not redeliver local-origin event")
	}
	assert.Empty(t, delivered, "push echo was the only unadvanced pull event")
	assert.Zero(t, observed.fullFolds, "ordinary local echoes must not refold the project")
	retained, err := spoke.DB.IssueByID(ctx, localIssue.ID)
	require.NoError(t, err)
	assert.Equal(t, "projection-only", retained.Title, "an echo must not run a fold inside the fast path either")
}

func TestSyncFederationOnceRejectsLocalPushEchoHashMismatch(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "from spoke",
		Author:    "tester",
	})
	require.NoError(t, err)
	envelope := eventEnvelopeForSyncTest(localEvent, 100)
	envelope.Payload = jsontext.Value(strings.Replace(string(envelope.Payload), `"title":"from spoke"`, `"title":"from hub"`, 1))
	rehashEventEnvelope(t, &envelope)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 100,
		PullCursorEventID:    99,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			require.Equal(t, "99", r.URL.Query().Get("after_id"))
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{envelope},
				NextAfterID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrRemoteEventConflict)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(99), binding.PullCursorEventID)
}

func TestSyncFederationOnceCanonicalizesLocalAdoptionPushEcho(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "adopted issue",
		Author:    "historical-author",
	})
	require.NoError(t, err)
	_, err = spoke.DB.AdoptProjectIntoFederation(ctx, db.AdoptProjectIntoFederationParams{
		ProjectID:            project.ID,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 100,
		Actor:                "agent",
	})
	require.NoError(t, err)
	events, err := spoke.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, Limit: 10})
	require.NoError(t, err)
	var snapshot db.Event
	for _, ev := range events {
		if ev.Type == "issue.snapshot" && ev.IssueUID != nil && *ev.IssueUID == issue.UID {
			snapshot = ev
			break
		}
	}
	require.NotEmpty(t, snapshot.UID)
	assert.Contains(t, snapshot.Payload, `"author":"historical-author"`)
	envelope := eventEnvelopeForSyncTest(snapshot, 100)
	envelope.Payload = jsontext.Value(strings.Replace(string(envelope.Payload), `"author":"historical-author"`, `"author":"agent"`, 1))
	rehashEventEnvelope(t, &envelope)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			require.Equal(t, "99", r.URL.Query().Get("after_id"))
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{envelope},
				NextAfterID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	require.NoError(t, spoke.DB.AdvanceFederationPushCursor(ctx, project.ID, snapshot.ID))
	binding, err := spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	binding.PushEnabled = false

	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	// The previous implementation could commit the canonical payload/hash,
	// then stop at this failpoint before repairing its projection.
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
	require.Error(t, SyncFederationOnce(ctx, spoke.DB, binding, creds))
	// Seed the retained projection state from before the interrupted repair.
	_, err = spoke.DB.ExecContext(ctx, `UPDATE issues SET author='historical-author' WHERE id=?`, issue.ID)
	require.NoError(t, err)
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
	var delivered []db.Event
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	assert.Empty(t, delivered, "repairing an acknowledged snapshot must not repeat notifications")

	events, err = spoke.DB.EventsByUIDs(ctx, project.ID, []string{snapshot.UID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, envelope.ContentHash, events[0].ContentHash)
	assert.Contains(t, events[0].Payload, `"author":"agent"`)
	materialized, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "agent", materialized.Author)
}

func TestSyncFederationOnceResetRetryDeliversReplayedLocalOriginEvent(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	issue, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "acked before reset",
		Author:    "tester",
	})
	require.NoError(t, err)
	envelope := eventEnvelopeForSyncTest(localEvent, 100)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 51,
		PullCursorEventID:    50,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    localEvent.ID,
		Enabled:              true,
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				Duplicates:        len(body.Events),
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			switch r.URL.Query().Get("after_id") {
			case "50":
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					ResetRequired: true,
					ResetAfterID:  99,
					NextAfterID:   99,
				}))
			case "99":
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					Events:      []api.EventEnvelope{envelope},
					NextAfterID: 100,
				}))
			default:
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: 100}))
			}
		case "/api/v1/projects/42/federation/metadata":
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   100,
				BaselineThroughEventID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	var delivered []db.Event
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
	require.Error(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	assert.Empty(t, delivered)
	_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)

	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))

	mirrored, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "acked before reset", mirrored.Title)
	require.NotEmpty(t, delivered)
	assert.Equal(t, localEvent.UID, delivered[0].UID)
	assert.Greater(t, delivered[0].ID, localEvent.ID)
}

func TestSyncFederationOnceResetRetryDeliversReplayedLocalProjectEvent(t *testing.T) {
	testResetRetryLocalProjectEvent(t, false)
}

func TestSyncFederationOnceResetRetryRepairsAcknowledgedLocalProjectEvent(t *testing.T) {
	testResetRetryLocalProjectEvent(t, true)
}

func testResetRetryLocalProjectEvent(t *testing.T, acknowledged bool) {
	t.Helper()
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	metaOut, err := spoke.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  project.ID,
		IfMatchRev: new(project.Revision),
		Actor:      "tester",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"ops"`),
		},
	})
	require.NoError(t, err)
	localEvent := metaOut.Event
	require.Nil(t, localEvent.IssueID)
	require.Nil(t, localEvent.IssueUID)
	envelope := eventEnvelopeForSyncTest(localEvent, 100)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 51,
		PullCursorEventID:    50,
		PushEnabled:          true,
		Actor:                "tester",
		PushCursorEventID:    localEvent.ID,
		Enabled:              true,
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				Duplicates:        len(body.Events),
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			switch r.URL.Query().Get("after_id") {
			case "50":
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					ResetRequired: true,
					ResetAfterID:  99,
					NextAfterID:   99,
				}))
			case "99":
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
					Events:      []api.EventEnvelope{envelope},
					NextAfterID: 100,
				}))
			default:
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: 100}))
			}
		case "/api/v1/projects/42/federation/metadata":
			require.NoError(t, json.NewEncoder(w).Encode(api.ProjectFederationBody{
				ProjectID:              42,
				ProjectUID:             project.UID,
				ProjectName:            project.Name,
				ReplayHorizonEventID:   100,
				BaselineThroughEventID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	var delivered []db.Event
	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "during_spoke_pull_apply_before_materialize=unexpected")
	require.Error(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))
	assert.Empty(t, delivered)
	// Replay delivery needs the reset to land after the event at millisecond precision, and Windows clocks can tick slower than that.
	require.NoError(t, spoke.DB.RecordFederationSyncReset(ctx, project.ID, localEvent.CreatedAt.Add(time.Millisecond)))
	if acknowledged {
		replayed, err := spoke.DB.EventsByUIDs(ctx, project.ID, []string{localEvent.UID})
		require.NoError(t, err)
		require.Len(t, replayed, 1)
		// A subsequent interrupted turn may acknowledge the replayed event's new
		// local ID before projecting this still-unadvanced pull page.
		require.NoError(t, spoke.DB.AdvanceFederationPushCursor(ctx, project.ID, replayed[0].ID))
		_, err = spoke.DB.ExecContext(ctx, `UPDATE projects SET metadata='{}' WHERE id=?`, project.ID)
		require.NoError(t, err)
	}

	t.Setenv("KATA_TEST_FEDERATION_FAILPOINTS", "")
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))

	if acknowledged {
		require.Empty(t, delivered, "acknowledged replay repairs must not repeat notifications")
	} else {
		require.NotEmpty(t, delivered)
		assert.Equal(t, localEvent.UID, delivered[0].UID)
		assert.Greater(t, delivered[0].ID, localEvent.ID)
	}
	repaired, err := spoke.DB.ProjectByID(ctx, project.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"area":"ops"}`, string(repaired.Metadata))
}

func TestSyncFederationOnceRecoveredResetDoesNotDeliverLocalProjectPushEcho(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 100,
		PullCursorEventID:    99,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	resetAt := time.Date(2026, 5, 24, 1, 0, 0, 0, time.UTC)
	require.NoError(t, spoke.DB.RecordFederationSyncReset(ctx, project.ID, resetAt))
	require.NoError(t, spoke.DB.RecordFederationSyncPullSuccess(ctx, project.ID, resetAt.Add(time.Second)))

	metaOut, err := spoke.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  project.ID,
		IfMatchRev: new(project.Revision),
		Actor:      "tester",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"ops"`),
		},
	})
	require.NoError(t, err)
	localEvent := metaOut.Event
	envelope := eventEnvelopeForSyncTest(localEvent, 100)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			require.Equal(t, "99", r.URL.Query().Get("after_id"))
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{envelope},
				NextAfterID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	var delivered []db.Event
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	}, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))

	assert.Empty(t, delivered, "local project metadata push echo should not redeliver pulled side effects after reset recovery")
}

func TestSyncFederationOncePendingResetDoesNotDeliverPostResetLocalProjectPushEcho(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 100,
		PullCursorEventID:    99,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	resetAt := time.Now().UTC().Add(-time.Hour)
	require.NoError(t, spoke.DB.RecordFederationSyncReset(ctx, project.ID, resetAt))

	metaOut, err := spoke.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  project.ID,
		IfMatchRev: new(project.Revision),
		Actor:      "tester",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"ops"`),
		},
	})
	require.NoError(t, err)
	localEvent := metaOut.Event
	require.True(t, localEvent.CreatedAt.After(resetAt), "test event must be created after reset marker")
	envelope := eventEnvelopeForSyncTest(localEvent, 100)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			require.Equal(t, "99", r.URL.Query().Get("after_id"))
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{envelope},
				NextAfterID: 100,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	var delivered []db.Event
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	}, clientpkg.Opts{}, func(_ int64, events []db.Event) {
		delivered = append(delivered, events...)
	}))

	assert.Empty(t, delivered, "post-reset local project metadata push echo should not be treated as reset replay")
}

func TestSyncFederationOncePushRetryDuplicateAdvancesCursor(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "retry-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID,
		Title:     "from spoke",
		Author:    "tester",
	})
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	require.NoError(t, spoke.DB.AdvanceFederationPushCursor(ctx, spokeProject.ID, 0))
	binding, err = spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	})
	require.NoError(t, err)
	binding, err = spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)
	assert.Equal(t, localEvent.ID, binding.PushCursorEventID)
}

func TestSyncFederationOnceRejectsPushAckBeyondSubmittedBatch(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	_, localEvent, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending",
		Author:    "tester",
	})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          1,
				Duplicates:        0,
				PushCursorEventID: localEvent.ID + 1,
			}))
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{},
				NextAfterID: 1,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "beyond submitted batch")
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Zero(t, binding.PushCursorEventID)
}

func TestFederationPushOfflineReconnect(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "offline-reconnect-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	project, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "offline first",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, secondEvent, err := spoke.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "tester",
		Body:    "offline second",
	})
	require.NoError(t, err)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       "http://127.0.0.1:1",
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	})
	require.Error(t, err)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID)

	creds := config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}
	err = SyncFederationOnce(ctx, spoke.DB, binding, creds)
	require.NoError(t, err)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), 2))
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, secondEvent.ID, binding.PushCursorEventID)

	require.NoError(t, spoke.DB.AdvanceFederationPushCursor(ctx, project.ID, 0))
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, creds)
	require.NoError(t, err)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), 2))
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, secondEvent.ID, binding.PushCursorEventID)

	pushed, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "offline first", pushed.Title)
	rows, err := hub.DB.QueryContext(ctx, `SELECT body FROM comments WHERE issue_id = ? ORDER BY id`, pushed.ID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var comments []string
	for rows.Next() {
		var body string
		require.NoError(t, rows.Scan(&body))
		comments = append(comments, body)
	}
	require.NoError(t, rows.Err())
	require.Len(t, comments, 1)
	assert.Equal(t, "offline second", comments[0])
}

func TestSyncFederationOncePushesAdoptedIssueSnapshotsAndLinks(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "tester",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	localProject, err := spoke.DB.CreateProject(ctx, "shared-foo")
	require.NoError(t, err)
	source, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID,
		Title:     "adopted source",
		Author:    "legacy-source",
	})
	require.NoError(t, err)
	target, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID,
		Title:     "adopted target",
		Author:    "legacy-target",
	})
	require.NoError(t, err)
	deleted, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID,
		Title:     "adopted deleted",
		Author:    "legacy-deleted",
	})
	require.NoError(t, err)
	deleted, _, _, err = spoke.DB.SoftDeleteIssue(ctx, deleted.ID, "tester", "")
	require.NoError(t, err)
	comment, _, err := spoke.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: source.ID,
		Author:  "legacy-commenter",
		Body:    "adopted comment",
	})
	require.NoError(t, err)
	_, err = spoke.DB.CreateLink(ctx, db.CreateLinkParams{
		FromIssueID: source.ID,
		ToIssueID:   target.ID,
		Type:        "related",
		Author:      "tester",
	})
	require.NoError(t, err)

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "tester",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)
	require.Equal(t, int64(3), replica.AdoptionSnapshotCount)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	})
	require.NoError(t, err)

	pushedSource, err := hub.DB.IssueByUID(ctx, source.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "adopted source", pushedSource.Title)
	assert.Equal(t, "legacy-source", pushedSource.Author)
	pushedTarget, err := hub.DB.IssueByUID(ctx, target.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "adopted target", pushedTarget.Title)
	assert.Equal(t, "legacy-target", pushedTarget.Author)
	pushedDeleted, err := hub.DB.IssueByUID(ctx, deleted.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "adopted deleted", pushedDeleted.Title)
	assert.Equal(t, "legacy-deleted", pushedDeleted.Author)
	require.NotNil(t, pushedDeleted.DeletedAt)
	pushedComments, err := hub.DB.CommentsByIssue(ctx, pushedSource.ID)
	require.NoError(t, err)
	require.Len(t, pushedComments, 1)
	assert.Equal(t, comment.UID, pushedComments[0].UID)
	assert.Equal(t, "legacy-commenter", pushedComments[0].Author)
	assert.Equal(t, "adopted comment", pushedComments[0].Body)
	var linkCount int
	require.NoError(t, hub.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM links
		 WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
		   AND from_issue_uid = ? AND to_issue_uid = ? AND type = 'related'`,
		hubProject.ID, source.UID, target.UID).Scan(&linkCount))
	assert.Equal(t, 1, linkCount)
	var quarantineCount int
	require.NoError(t, hub.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM federation_quarantine
		 WHERE project_id = ? AND direction = 'push' AND skipped_at IS NULL`,
		hubProject.ID).Scan(&quarantineCount))
	assert.Zero(t, quarantineCount)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), 3))
}

func TestSyncFederationOncePushesSplitAdoptionSnapshotsWithHistoricalAuthors(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "split-adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "agent",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)
	var requestSizes []int
	var baselineStages []string
	var baselineEndEventIDs []int64
	var baselineLastEventIDs []int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if r.URL.Path == fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", hubProject.ID) {
			requestSizes = append(requestSizes, len(raw))
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.Unmarshal(raw, &body))
			require.NotEmpty(t, body.Events)
			baselineStages = append(baselineStages, body.AdoptionBaseline)
			baselineEndEventIDs = append(baselineEndEventIDs, body.AdoptionBaselineEndEventID)
			baselineLastEventIDs = append(baselineLastEventIDs, body.Events[len(body.Events)-1].EventID)
			for _, ev := range body.Events {
				if ev.Type != "issue.snapshot" {
					continue
				}
				var payload struct {
					UID    string `json:"uid"`
					Author string `json:"author"`
				}
				require.NoError(t, json.Unmarshal(ev.Payload, &payload))
				assert.Equal(t, "historical-author", payload.Author)
			}
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, hub.URL+r.URL.RequestURI(), bytes.NewReader(raw)) //nolint:gosec // test proxy forwards only to the local httptest hub.
		require.NoError(t, err)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // test proxy forwards only to the local httptest hub.
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, err = io.Copy(w, resp.Body)
		require.NoError(t, err)
	}))
	t.Cleanup(proxy.Close)

	localProject, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	largeBody := strings.Repeat("example adopted issue body\n", 1536)
	issues := make([]db.Issue, 0, 40)
	issueUIDs := make([]string, 0, 40)
	for i := range 40 {
		issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: localProject.ID,
			Title:     "adopted issue " + strconv.Itoa(i),
			Body:      largeBody,
			Author:    "historical-author",
		})
		require.NoError(t, err)
		issues = append(issues, issue)
		issueUIDs = append(issueUIDs, issue.UID)
	}
	source := issues[0]
	target := issues[len(issues)-1]
	_, _, err = spoke.DB.CreateLinkAndEvent(ctx, db.CreateLinkParams{
		FromIssueID: source.ID,
		ToIssueID:   target.ID,
		Type:        "related",
		Author:      "historical-linker",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: source.ID,
		FromShortID:  source.ShortID,
		FromUID:      source.UID,
		ToShortID:    target.ShortID,
		ToUID:        target.UID,
		Actor:        "historical-linker",
	})
	require.NoError(t, err)

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 proxy.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "agent",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)
	require.Equal(t, int64(len(issueUIDs)), replica.AdoptionSnapshotCount)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       proxy.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	})
	require.NoError(t, err)
	require.Greater(t, len(requestSizes), 1)
	for _, requestSize := range requestSizes {
		assert.LessOrEqual(t, requestSize, maxFederationPushIngestBodyBytes)
	}
	require.NotEmpty(t, baselineStages)
	for _, stage := range baselineStages[:len(baselineStages)-1] {
		assert.Equal(t, api.FederationAdoptionBaselineOpen, stage)
	}
	assert.Equal(t, api.FederationAdoptionBaselineComplete, baselineStages[len(baselineStages)-1])
	require.Len(t, baselineEndEventIDs, len(baselineStages))
	require.Len(t, baselineLastEventIDs, len(baselineStages))
	terminalEndEventID := baselineLastEventIDs[len(baselineLastEventIDs)-1]
	for _, endEventID := range baselineEndEventIDs {
		assert.Equal(t, terminalEndEventID, endEventID)
	}

	for _, issueUID := range issueUIDs {
		pushed, err := hub.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-author", pushed.Author)
	}
	pullReplica := testenv.New(t)
	pullEnrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "split-adopt-pull-replica-token",
		SpokeInstanceUID: pullReplica.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull",
		Actor:            "replica-agent",
	})
	require.NoError(t, err)
	pullProject, err := pullReplica.DB.CreateProjectWithUID(ctx, "replica-project", hubProject.UID)
	require.NoError(t, err)
	pullBinding, err := pullReplica.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            pullProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		PullCursorEventID:    hubBinding.ReplayHorizonEventID - 1,
		Actor:                "replica-agent",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnce(ctx, pullReplica.DB, pullBinding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        pullEnrollment.Token,
		Capabilities: "pull",
	}))
	for _, issueUID := range issueUIDs {
		pulled, err := pullReplica.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-author", pulled.Author)
	}
	var linkCount int
	require.NoError(t, hub.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM links
		 WHERE from_issue_id IN (SELECT id FROM issues WHERE project_id = ?)
		   AND from_issue_uid = ? AND to_issue_uid = ? AND type = 'related'
		   AND author = 'historical-linker'`,
		hubProject.ID, source.UID, target.UID).Scan(&linkCount))
	assert.Equal(t, 1, linkCount)
	var quarantineCount int
	require.NoError(t, hub.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		  FROM federation_quarantine
		 WHERE project_id = ? AND direction = 'push' AND skipped_at IS NULL`,
		hubProject.ID).Scan(&quarantineCount))
	assert.Zero(t, quarantineCount)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), len(issueUIDs)))
}

func TestSyncFederationOnceResumesSplitAdoptionBaselineAfterFailure(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "resume-split-adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "agent",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	var ingestCount int
	var firstAcceptedCursor int64
	failSecondIngest := true
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		forwardedIngest := r.URL.Path == fmt.Sprintf("/api/v1/projects/%d/federation/events:ingest", hubProject.ID)
		if forwardedIngest {
			ingestCount++
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.Unmarshal(raw, &body))
			require.NotEmpty(t, body.Events)
			for _, ev := range body.Events {
				if ev.Type != "issue.snapshot" {
					continue
				}
				var payload struct {
					UID    string `json:"uid"`
					Author string `json:"author"`
				}
				require.NoError(t, json.Unmarshal(ev.Payload, &payload))
				assert.Equal(t, "historical-author", payload.Author)
			}
			if ingestCount == 1 {
				firstAcceptedCursor = body.Events[len(body.Events)-1].EventID
				assert.Equal(t, api.FederationAdoptionBaselineOpen, body.AdoptionBaseline)
			}
			if failSecondIngest && ingestCount == 2 {
				assert.Equal(t, api.FederationAdoptionBaselineOpen, body.AdoptionBaseline)
				http.Error(w, "temporary proxy failure", http.StatusBadGateway)
				return
			}
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, hub.URL+r.URL.RequestURI(), bytes.NewReader(raw)) //nolint:gosec // test proxy forwards only to the local httptest hub.
		require.NoError(t, err)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // test proxy forwards only to the local httptest hub.
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		for key, values := range resp.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, err = io.Copy(w, resp.Body)
		require.NoError(t, err)
	}))
	t.Cleanup(proxy.Close)

	localProject, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	largeBody := strings.Repeat("example adopted issue body\n", 1536)
	issueUIDs := make([]string, 0, 40)
	for i := range 40 {
		issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: localProject.ID,
			Title:     "adopted issue " + strconv.Itoa(i),
			Body:      largeBody,
			Author:    "historical-author",
		})
		require.NoError(t, err)
		issueUIDs = append(issueUIDs, issue.UID)
	}

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 proxy.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "agent",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	creds := config.FederationCredential{
		HubURL:       proxy.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	}
	err = SyncFederationOnce(ctx, spoke.DB, binding, creds)
	require.Error(t, err)
	require.Positive(t, firstAcceptedCursor)
	binding, err = spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	assert.Equal(t, firstAcceptedCursor, binding.PushCursorEventID)
	authorized, err := hub.DB.AuthorizeFederationToken(ctx, created.Token, hubProject.ID, "push")
	require.NoError(t, err)
	assert.True(t, authorized.AllowAdoptionSnapshotAuthors)

	failSecondIngest = false
	err = SyncFederationOnce(ctx, spoke.DB, binding, creds)
	require.NoError(t, err)
	for _, issueUID := range issueUIDs {
		pushed, err := hub.DB.IssueByUID(ctx, issueUID, db.IncludeDeletedYes)
		require.NoError(t, err)
		assert.Equal(t, "historical-author", pushed.Author)
	}
	authorized, err = hub.DB.AuthorizeFederationToken(ctx, created.Token, hubProject.ID, "push")
	require.NoError(t, err)
	assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), len(issueUIDs)))
}

func TestSyncFederationOncePushesLargeAdoptionMetadataWithHistoricalSnapshots(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "split-metadata-adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "agent",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	localProject, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	metadataValue, err := json.Marshal(strings.Repeat("m", 620<<10))
	require.NoError(t, err)
	metadataOut, err := spoke.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  localProject.ID,
		IfMatchRev: new(localProject.Revision),
		Actor:      "agent",
		Patch: map[string]jsontext.Value{
			"large": metadataValue,
		},
	})
	require.NoError(t, err)
	localProject = metadataOut.Project
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: localProject.ID,
		Title:     "adopted issue",
		Body:      strings.Repeat("example adopted issue body\n", 4096),
		Author:    "historical-author",
	})
	require.NoError(t, err)

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "agent",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)
	require.Equal(t, int64(1), replica.AdoptionSnapshotCount)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	})
	require.NoError(t, err)

	pushed, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, "historical-author", pushed.Author)
	authorized, err := hub.DB.AuthorizeFederationToken(ctx, created.Token, hubProject.ID, "push")
	require.NoError(t, err)
	assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
}

func TestSyncFederationOnceConsumesAdoptionMarkerForMetadataOnlyProject(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "metadata-only-adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "agent",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	localProject, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	metadataOut, err := spoke.DB.PatchProjectMetadata(ctx, db.PatchProjectMetadataIn{
		ProjectID:  localProject.ID,
		IfMatchRev: new(localProject.Revision),
		Actor:      "agent",
		Patch: map[string]jsontext.Value{
			"area": jsontext.Value(`"docs"`),
		},
	})
	require.NoError(t, err)
	localProject = metadataOut.Project

	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "agent",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)
	assert.Equal(t, int64(0), replica.AdoptionSnapshotCount)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	})
	require.NoError(t, err)

	authorized, err := hub.DB.AuthorizeFederationToken(ctx, created.Token, hubProject.ID, "push")
	require.NoError(t, err)
	assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), 1))
}

func TestSyncFederationOnceConsumesAdoptionMarkerForEmptyProject(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:                        "empty-adopt-token",
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &hubProject.ID,
		Capabilities:                 "pull,push",
		Actor:                        "agent",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	hubBinding, err := hub.DB.FederationBindingByProject(ctx, hubProject.ID)
	require.NoError(t, err)

	localProject, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         hubProject.UID,
		"project_name":            localProject.Name,
		"replay_horizon_event_id": hubBinding.ReplayHorizonEventID,
		"token":                   created.Token,
		"capabilities":            "pull,push",
		"actor":                   "agent",
		"push_enabled":            true,
		"adopt_existing":          true,
	}, &replica)
	require.True(t, replica.Adopted)
	assert.Equal(t, int64(0), replica.AdoptionSnapshotCount)

	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push",
	})
	require.NoError(t, err)

	authorized, err := hub.DB.AuthorizeFederationToken(ctx, created.Token, hubProject.ID, "push")
	require.NoError(t, err)
	assert.False(t, authorized.AllowAdoptionSnapshotAuthors)
	require.NoError(t, assertHubOriginEventCount(ctx, hub.DB, hubProject.ID, spoke.DB.InstanceUID(), 1))
}

func TestNextFederationPushIngestBatchRejectsOversizedAdoptionSnapshotBaseline(t *testing.T) {
	projectUID := mustTestUID(t)
	issueUID := mustTestUID(t)
	payload := `{"uid":"` + issueUID + `","short_id":"` + shortIDForSyncTest(issueUID) + `","title":"huge","body":"` +
		strings.Repeat("x", 64<<20) +
		`","author":"historical-author","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`
	for _, prefix := range []bool{false, true} {
		name := "single"
		if prefix {
			name = "after metadata"
		}
		t.Run(name, func(t *testing.T) {
			var events []db.Event
			if prefix {
				events = append(events, syncTestEvent(t, 1, projectUID, "spoke-project", nil, "project.metadata_updated", `{"diff":{"area":{"from":null,"to":"docs"}}}`))
			}
			events = append(events, syncTestEvent(t, int64(len(events)+1), projectUID, "spoke-project", &issueUID, "issue.snapshot", payload))
			_, _, _, err := nextFederationPushIngestBatch(events)
			require.ErrorIs(t, err, ErrFederationAdoptionBaselineTooLarge)
		})
	}
}

func TestNextFederationPushIngestBatchMarksSingleSnapshotBaselineComplete(t *testing.T) {
	projectUID := mustTestUID(t)
	issueUID := mustTestUID(t)
	events := []db.Event{
		syncTestEvent(t, 1, projectUID, "spoke-project", &issueUID, "issue.snapshot",
			`{"uid":"`+issueUID+`","short_id":"`+shortIDForSyncTest(issueUID)+`","title":"terminal","body":"","author":"historical-author","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`),
	}

	batch, adoptionBaseline, adoptionBaselineEndEventID, err := nextFederationPushIngestBatch(events)

	require.NoError(t, err)
	require.Len(t, batch, 1)
	assert.Equal(t, api.FederationAdoptionBaselineComplete, adoptionBaseline)
	assert.Equal(t, int64(1), adoptionBaselineEndEventID)
}

func TestNextFederationPushIngestBatchSplitsGappedSnapshots(t *testing.T) {
	projectUID := mustTestUID(t)
	issueUID := mustTestUID(t)
	secondIssueUID := mustTestUID(t)
	payload := `{"uid":"` + issueUID + `","title":"task","author":"worker","status":"open"}`
	secondPayload := `{"uid":"` + secondIssueUID + `","title":"task","author":"worker","status":"open"}`
	events := []db.Event{
		syncTestEvent(t, 2, projectUID, "spoke-project", &issueUID, "issue.snapshot", payload),
		syncTestEvent(t, 4, projectUID, "spoke-project", &secondIssueUID, "issue.snapshot", secondPayload),
	}
	batch, marker, end, err := nextFederationPushIngestBatch(events)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	assert.Equal(t, api.FederationAdoptionBaselineComplete, marker)
	assert.EqualValues(t, 2, end)
}

func TestSyncFederationOncePushesAllPendingBatchesBeforePull(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	const pageLimit = 3
	for i := range pageLimit + 1 {
		_, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "pending batch " + strconv.Itoa(i),
			Author:    "tester",
		})
		require.NoError(t, err)
	}
	var batchSizes []int
	polled := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			require.False(t, polled, "push batches must drain before pull")
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			batchSizes = append(batchSizes, len(body.Events))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				Duplicates:        0,
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			polled = true
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{},
				NextAfterID: 1,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	store := cappedPendingPushStore{Storage: spoke.DB, t: t, limit: pageLimit}
	err = SyncFederationOnce(ctx, store, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})
	require.NoError(t, err)
	assert.Equal(t, []int{pageLimit, 1}, batchSizes)
}

type cappedPendingPushStore struct {
	db.Storage
	t     *testing.T
	limit int
}

func (s cappedPendingPushStore) PendingFederationPushEvents(
	ctx context.Context, projectID int64, originInstanceUID string, afterEventID int64, limit int,
) ([]db.Event, error) {
	require.Equal(s.t, federationPollLimit, limit)
	return s.Storage.PendingFederationPushEvents(ctx, projectID, originInstanceUID, afterEventID, min(limit, s.limit))
}

func TestSyncFederationOnceSplitsLargePushRequestsBeforePull(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke-project")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "agent",
		Enabled:              true,
	})
	require.NoError(t, err)
	largeBody := strings.Repeat("example issue body\n", 1536)
	for i := range 40 {
		_, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID,
			Title:     "pending issue " + strconv.Itoa(i),
			Body:      largeBody,
			Author:    "agent",
		})
		require.NoError(t, err)
	}
	var batchSizes []int
	var requestSizes []int
	polled := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events:ingest":
			assert.False(t, polled, "push batches must drain before pull")
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			requestSizes = append(requestSizes, len(raw))
			var body api.FederationIngestEventsRequestBody
			require.NoError(t, json.Unmarshal(raw, &body))
			batchSizes = append(batchSizes, len(body.Events))
			require.NotEmpty(t, body.Events)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted:          len(body.Events),
				Duplicates:        0,
				PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
		case "/api/v1/projects/42/federation/events":
			polled = true
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{},
				NextAfterID: 1,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "token",
	})
	require.NoError(t, err)
	require.Greater(t, len(batchSizes), 1)
	pushed := 0
	for _, batchSize := range batchSizes {
		pushed += batchSize
	}
	assert.Equal(t, 40, pushed)
	for _, requestSize := range requestSizes {
		assert.LessOrEqual(t, requestSize, maxFederationPushIngestBodyBytes)
	}
}

func TestFederationRunnerNoBindingsMakesNoRequests(t *testing.T) {
	store, _ := openDaemonclientTestDB(t)
	runner := &Runner{DB: store}

	require.NoError(t, runner.RunOnce(t.Context()))
}

func TestFederationRunnerSkipsSpokeWhenDrainAdmissionIsClosed(t *testing.T) {
	runner := &Runner{
		DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
			return nil, false, nil
		},
	}

	// A denied scan must return before touching even a nil store.
	require.NoError(t, runner.RunOnce(t.Context()))
}

func TestFederationRunnerRetriesImmediatelyWhenDrainAdmissionReopens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, _ := openDaemonclientTestDB(t)
		reopened := make(chan struct{})
		completed := make(chan struct{})
		var attempts atomic.Int32
		runner := &Runner{
			DB:       store,
			Interval: time.Hour,
			DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
				if attempts.Add(1) == 1 {
					return nil, false, reopened
				}
				return activity.NewLease(func() { close(completed) }, nil), true, nil
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()
		defer func() {
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		}()
		synctest.Wait()
		require.Equal(t, int32(1), attempts.Load())

		close(reopened)
		synctest.Wait()
		select {
		case <-completed:
		default:
			t.Fatal("federation scan did not complete after drain admission reopened")
		}
	})
}

func TestFederationRunnerRetriesWhenSpokeAdmissionReopens(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	reopened := make(chan struct{})
	refused := make(chan struct{})
	retried := make(chan struct{})
	var attempts atomic.Int32
	runner := &Runner{
		DB:       spoke.DB,
		Interval: time.Hour,
		DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
			switch attempts.Add(1) {
			case 1, 3:
				return activity.NewLease(func() {}, nil), true, nil // scans
			case 2:
				close(refused)
				return nil, false, reopened // first spoke attempt
			case 4:
				close(retried)
				return nil, false, nil // prove retry without making a request
			default:
				return nil, false, nil
			}
		},
	}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	waitFor := func(reached <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-reached:
		case err := <-done:
			t.Fatalf("runner ended before it %s: %v", what, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("runner never %s", what)
		}
	}
	waitFor(refused, "attempted the spoke")
	close(reopened)
	waitFor(retried, "retried after admission reopened")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestFederationRunnerWaitsForCancellationAfterTerminalDrainDenial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		runner := &Runner{
			Interval: 5 * time.Millisecond,
			DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
				attempts.Add(1)
				return nil, false, nil
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()
		defer func() {
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		}()
		synctest.Wait()
		require.GreaterOrEqual(t, attempts.Load(), int32(1))
		synctest.Sleep(20 * time.Millisecond)
		require.Equal(t, int32(1), attempts.Load(), "terminal denial must not be polled")
	})
}

func TestFederationRunnerNoBindingsNoNetwork(t *testing.T) {
	store, _ := openDaemonclientTestDB(t)
	runner := &Runner{DB: store}
	t.Setenv("KATA_HOME", t.TempDir())
	requested := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested = true
		http.Error(w, "unexpected federation request", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	require.NoError(t, config.WriteFederationCredential("unused-project", config.FederationCredential{
		HubURL:       srv.URL,
		HubProjectID: 42,
		Token:        "unused-token",
	}))

	require.NoError(t, runner.RunOnce(t.Context()))
	require.False(t, requested)
}

func TestFederationRunnerUsesClientTimeout(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	project, err := spoke.DB.CreateProject(ctx, "spoke")
	require.NoError(t, err)
	gaveUp := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			// Answer only after the runner has given up; a runner that never
			// gives up gets a successful response instead of its error.
			select {
			case <-gaveUp:
			case <-time.After(10 * time.Second):
			}
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{
				Events:      []api.EventEnvelope{},
				NextAfterID: 1,
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "runner-timeout-token",
	}))
	runner := &Runner{DB: spoke.DB, Opts: clientpkg.Opts{Timeout: 50 * time.Millisecond}} //nolint:kennlint // deadlinetest: the hub delays its response past the client budget; RunOnce must report timeout

	runCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = runner.RunOnce(runCtx)
	close(gaveUp)

	require.Error(t, err)
	require.NoError(t, runCtx.Err(), "runner must honor its client timeout before the caller deadline")
}

func TestFederationRunnerSkipsArchivedSpokeBindings(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	project, err := spoke.DB.CreateProject(ctx, "archived-spoke")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)
	_, _, err = spoke.DB.RemoveProject(ctx, db.RemoveProjectParams{
		ProjectID: project.ID,
		Actor:     "tester",
		Force:     true,
	})
	require.NoError(t, err)
	requested := false
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested = true
		http.Error(w, "archived binding should not sync", http.StatusTeapot)
	}))
	t.Cleanup(hub.Close)
	require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: 42,
		Token:        "archived-token",
	}))

	require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))
	assert.False(t, requested)
}

func TestFederationRunnerRetriesAfterSyncError(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())
	offlineHubURL := fastFailHubURL(t)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "runner-retry-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               offlineHubURL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       offlineHubURL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID,
		Title:     "retry after outage",
		Author:    "tester",
	})
	require.NoError(t, err)

	wake := NewWakeQueue()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	synced := make(chan struct{}, 1)
	runner := &Runner{
		DB:       spoke.DB,
		Interval: time.Hour,
		Wake:     wake,
		Debounce: time.Millisecond,
		OnSpokeResult: func(_ int64, err error) {
			if err == nil {
				select {
				case synced <- struct{}{}:
				default:
				}
			}
		},
	}
	go func() {
		errCh <- runner.Run(runCtx)
	}()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence window; the offline hub keeps sync failing, and Run must not exit before cancel
	}

	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	binding, err := spoke.DB.FederationBindingByProject(ctx, spokeProject.ID)
	require.NoError(t, err)
	setFederationBindingHubURL(t, spoke.DB, binding, hub.URL)
	wake.WakeAll()
	select {
	case <-synced:
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not sync after the hub came back")
	}
	_, err = hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)

	cancel()
	require.ErrorIs(t, <-errCh, context.Canceled)
}

func TestFederationRunnerRunOnceContinuesAfterBindingError(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", t.TempDir())

	badProject, err := spoke.DB.CreateProject(ctx, "bad")
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            badProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         999,
		HubProjectUID:        badProject.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
	})
	require.NoError(t, err)

	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{ //nolint:gosec // test-only bearer token
		Token:            "runner-continues-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	require.NoError(t, err)
	goodProject, err := spoke.DB.CreateProjectWithUID(ctx, hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            goodProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(goodProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: goodProject.ID,
		Title:     "good binding still syncs",
		Author:    "tester",
	})
	require.NoError(t, err)

	err = (&Runner{DB: spoke.DB}).RunOnce(ctx)

	require.Error(t, err)
	pushed, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	assert.Equal(t, "good binding still syncs", pushed.Title)
}

func TestFederationRunnerRunOnceNoBindingsDoesNotCreateSyncStatus(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)

	require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))

	var rows int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_sync_status`).Scan(&rows))
	assert.Equal(t, 0, rows)
}

func TestFederationRunnerRunOnceMalformedCredentialsRecordsEachSpokeError(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	projectA, err := spoke.DB.CreateProject(ctx, "spoke-a")
	require.NoError(t, err)
	projectB, err := spoke.DB.CreateProject(ctx, "spoke-b")
	require.NoError(t, err)
	for _, project := range []db.Project{projectA, projectB} {
		_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            project.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://127.0.0.1:1",
			HubProjectID:         42,
			HubProjectUID:        project.UID,
			ReplayHorizonEventID: 1,
			Enabled:              true,
		})
		require.NoError(t, err)
	}
	credPath, err := config.FederationCredentialsPath()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(credPath, []byte("[projects\n"), 0o600))

	err = (&Runner{DB: spoke.DB}).RunOnce(ctx)

	require.Error(t, err)
	for _, project := range []db.Project{projectA, projectB} {
		status := requireFederationSyncStatus(t, spoke.DB, project.ID)
		assertStatusTimeSet(t, status.LastErrorAt)
		require.NotNil(t, status.LastError)
		assert.Contains(t, *status.LastError, "parse")
	}
}

func TestPendingClaimRetryResolvesAfterHubReconnectWithFreshTimedTTL(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	hubProject := createFederatedHubForPush(t, hub)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "pending-retry-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, hubProject.Name, hubProject.UID)
	require.NoError(t, err)
	spokeIssue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: spokeProject.ID,
		Title:     "offline issue",
		Author:    "tester",
	})
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.URL,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		Enabled:              true,
		PushEnabled:          true,
		Actor:                "tester",
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(spokeProject.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
		Capabilities: "pull,push,claim",
	}))
	pending, err := spoke.DB.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: spokeProject.ID,
		IssueRef:  spokeIssue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: spoke.DB.InstanceUID(),
			Holder:            "tester",
			ClientKind:        "cli",
		},
		ClaimKind: "timed",
		TTL:       5 * time.Minute,
		Purpose:   "edit",
		Now:       time.Now().UTC().Add(-4*time.Minute - 55*time.Second),
	})
	require.NoError(t, err)

	// The issue must reach the hub before the claim is retried.
	retryStart := time.Now().UTC()
	err = (&Runner{DB: spoke.DB}).RunOnce(ctx)
	require.NoError(t, err)

	var resolvedAt time.Time
	require.NoError(t, spoke.DB.QueryRowContext(ctx,
		`SELECT resolved_at FROM pending_claim_requests WHERE request_uid = ?`, pending.RequestUID).Scan(&resolvedAt))
	status, err := spoke.DB.ClaimStatus(ctx, spokeProject.ID, spokeIssue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held)
	require.NotNil(t, status.Claim)
	require.NotNil(t, status.Claim.ExpiresAt)
	assert.Equal(t, "tester", status.Holder.Holder)
	assert.Equal(t, "cli", status.Holder.ClientKind)
	assert.True(t, status.Claim.ExpiresAt.After(retryStart.Add(299*time.Second)),
		"timed retry must request a fresh TTL at retry time, got %s from retry start %s",
		status.Claim.ExpiresAt, retryStart)
}

func TestPendingClaimRetryResolvesClaimOnlyResponseFromOlderHub(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "legacy-claim-response")
	pending, err := spoke.DB.EnqueuePendingClaim(
		ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "legacy-client"),
	)
	require.NoError(t, err)
	now := time.Now().UTC()
	legacyClaim := &api.IssueClaimOut{
		ClaimUID:          mustTestUID(t),
		ProjectID:         42,
		IssueUID:          issue.UID,
		Holder:            pending.Holder,
		HolderInstanceUID: pending.HolderInstanceUID,
		ClientKind:        pending.ClientKind,
		ClaimKind:         pending.ClaimKind,
		AcquiredAt:        now,
		Revision:          1,
		UpdatedAt:         now,
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/projects/42/issues/"+issue.UID+"/lease/actions/acquire", r.URL.Path)
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{
			Granted: true,
			Claim:   legacyClaim,
		}))
	}))
	t.Cleanup(hub.Close)
	client, err := NewClient(ctx, hub.URL, "token", clientOptsWithDefault(clientpkg.Opts{}))
	require.NoError(t, err)

	_, err = retryPendingClaim(ctx, spoke.DB, client, 42, binding, pending, nil)
	require.NoError(t, err)

	var resolved, rejected int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT resolved_at IS NOT NULL, rejected_at IS NOT NULL
		  FROM pending_claim_requests
		 WHERE request_uid = ?`, pending.RequestUID).Scan(&resolved, &rejected))
	assert.Equal(t, 1, resolved)
	assert.Equal(t, 0, rejected)
	status, err := spoke.DB.ClaimStatusReadOnly(ctx, project.ID, issue.ShortID, now)
	require.NoError(t, err)
	require.True(t, status.Held)
	require.NotNil(t, status.Claim)
	assert.Equal(t, "legacy-client", status.Claim.Holder)
}

func TestPendingClaimRetrySetsAsideExpiredRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		age  time.Duration
	}{
		{"hard", "hard", 25 * time.Hour},
		{"timed", "timed", 6 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "expired-claim")
			params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
			params.ClaimKind = tc.kind
			params.TTL = 5 * time.Minute
			params.Now = time.Now().Add(-tc.age)
			pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			called := false
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(hub.Close)
			client, err := NewClient(ctx, hub.URL, "token", clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			_, err = retryPendingClaim(ctx, spoke.DB, client, 42, binding, pending, nil)
			require.NoError(t, err)
			assert.False(t, called)
			requests, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
			require.NoError(t, err)
			require.Empty(t, requests)
		})
	}
}

func TestRunnerSetsAsideExpiredClaimBeforeCredentialGate(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "claim-expiry-gate")
	params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
	params.Now = time.Now().Add(-25 * time.Hour)
	_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	runner := &Runner{DB: spoke.DB, Credentials: newMoveCredentialStore()}
	require.Error(t, runner.RunOnce(ctx))
	requests, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Empty(t, requests)
	count, err := spoke.DB.CountPendingClaims(ctx, project.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestRunnerCleansUpClaimsSetAsideAtUpgrade(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			store, _ := openPullRaceStore(t, backend)
			project, issue, _ := createPendingClaimRetrySpoke(t, store, "claim-upgrade")
			params := pendingClaimParams(store, project.ID, issue.UID, "client")
			_, err := store.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			require.NoError(t, store.ResetFederatedProject(ctx, project.ID, 1, 0))
			query := store.(interface {
				ExecContext(context.Context, string, ...any) (sql.Result, error)
			})
			_, err = query.ExecContext(ctx, `UPDATE pending_claim_requests SET rejected_at = $1, last_error = 'set aside at upgrade' WHERE project_id = $2`, time.Now().UTC().Format(time.RFC3339Nano), project.ID)
			require.NoError(t, err)
			var resets []db.Event
			runner := &Runner{DB: store, Credentials: newMoveCredentialStore(), OnPulledEvents: func(_ int64, events []db.Event) { resets = append(resets, events...) }}
			require.Error(t, runner.RunOnce(ctx))
			_, err = store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.ErrorIs(t, err, db.ErrNotFound)
			require.Len(t, resets, 1)
			require.Equal(t, db.ProjectScopeResetEventType, resets[0].Type)
			require.Error(t, runner.RunOnce(ctx))
			require.Len(t, resets, 1)
		})
	}
}

func TestStaleClaimSweepPublishesReset(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "claim-sweep-reset")
	params := pendingClaimParams(spoke.DB, project.ID, issue.UID, "client")
	params.Now = time.Now().Add(-25 * time.Hour)
	_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	var resets []db.Event
	var forked bool
	runner := &Runner{DB: spoke.DB, Credentials: newMoveCredentialStore(),
		DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
			return activity.NewLease(func() {}, func() (*activity.Lease, bool) {
				forked = true
				return activity.NewLease(func() {}, nil), true
			}), true, nil
		},
		OnPulledEventsFrom: func(id int64, events []db.Event, fork activity.Admission) {
			require.Equal(t, project.ID, id)
			require.NotNil(t, fork)
			child, admitted := fork()
			require.True(t, admitted)
			child.Release()
			resets = append(resets, events...)
		},
	}
	require.Error(t, runner.RunOnce(ctx))
	require.True(t, forked)
	require.Len(t, resets, 1)
	require.Equal(t, db.ProjectScopeResetEventType, resets[0].Type)
	require.Equal(t, project.ID, resets[0].ProjectID)
}

func TestStaleClaimSweepWaitsForDrainAdmission(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "claim-sweep-denied")
	params := pendingClaimParams(spoke.DB, project.ID, issue.UID, "client")
	params.Now = time.Now().Add(-25 * time.Hour)
	_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	retry := make(chan struct{})
	calls := 0
	runner := &Runner{DB: spoke.DB, Credentials: newMoveCredentialStore(), DrainAdmission: func() (*activity.Lease, bool, <-chan struct{}) {
		calls++
		if calls == 1 {
			return activity.NewLease(func() {}, nil), true, nil
		}
		return nil, false, retry
	}}
	wait, denied, _, err := runner.runOnce(ctx, nil, nil, nil, true)
	require.NoError(t, err)
	require.True(t, denied)
	require.Equal(t, (<-chan struct{})(retry), wait)
	count, err := spoke.DB.CountPendingClaims(ctx, project.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

func TestTargetedSweepOnlySelectedSpoke(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	selected, selectedIssue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "selected-spoke")
	other, otherIssue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "other-spoke")
	for _, item := range []struct {
		project db.Project
		issue   db.Issue
	}{{selected, selectedIssue}, {other, otherIssue}} {
		params := pendingClaimParams(spoke.DB, item.project.ID, item.issue.UID, "client")
		params.Now = time.Now().Add(-25 * time.Hour)
		_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
		require.NoError(t, err)
	}
	runner := &Runner{DB: spoke.DB, Credentials: newMoveCredentialStore()}
	_, _, _, err := runner.runOnce(ctx, nil, map[int64]bool{selected.ID: true}, nil, false)
	require.Error(t, err)
	selectedCount, err := spoke.DB.CountPendingClaims(ctx, selected.ID)
	require.NoError(t, err)
	require.Zero(t, selectedCount)
	otherCount, err := spoke.DB.CountPendingClaims(ctx, other.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, otherCount)
}

func TestStaleClaimSweepAdvancesPastLiveClaims(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, _ := createPendingClaimRetrySpoke(t, spoke.DB, "claim-expiry-pages")
	for _, holder := range []string{"first", "second"} {
		params := pendingClaimParams(spoke.DB, project.ID, issue.UID, holder)
		params.Now = time.Now().Add(-time.Hour)
		_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
		require.NoError(t, err)
	}
	params := pendingClaimParams(spoke.DB, project.ID, issue.UID, "timed")
	params.ClaimKind, params.TTL, params.Now = "timed", 5*time.Minute, time.Now().Add(-6*time.Minute)
	_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NoError(t, setAsideStalePendingClaims(ctx, spoke.DB, project.ID, nil))
	count, err := spoke.DB.CountPendingClaims(ctx, project.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
}

func TestPendingClaimRetryHubAnswers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantError bool
	}{
		{name: "credential refusal", status: 401},
		{name: "invalid credential", status: 403, body: authInvalidBody},
		{name: "relay credential refusal", status: 502, body: `{"error":{"code":"hub_credential_rejected","message":"credential refused"}}`, wantError: true},
		{name: "unknown issue", status: 404},
		{name: "bad request", status: 400, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-retry")
			params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
			pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			var called atomic.Bool
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called.Store(true)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(hub.Close)
			client, err := NewClient(ctx, hub.URL, "token", clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			_, err = retryPendingClaim(ctx, spoke.DB, client, 42, binding, pending, nil)
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.True(t, called.Load())
			requests, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
			require.NoError(t, err)
			require.Len(t, requests, 1)
		})
	}
}

func TestPendingClaimRetryPrunesMissingIssueAfterExpiry(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-expiry")
	params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
	params.Now = time.Now().Add(-8 * 24 * time.Hour)
	_, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	hub := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(hub.Close)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	require.NoError(t, retryPendingClaimsOnceWithFence(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, nil))
	_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestPendingClaimMixedGrantAndDenialDuringResetKeepsGrantedIssue(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "mixed-claims")
	require.NoError(t, err)
	granted, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "granted claim", Author: "tester"})
	require.NoError(t, err)
	denied, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "denied claim", Author: "tester"})
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:1",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	pending, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, granted.ShortID, "client"))
	require.NoError(t, err)
	_, err = spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, denied.ShortID, "client"))
	require.NoError(t, err)
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	now := time.Now().UTC()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, denied.UID) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{
			Granted: true,
			Claim: &api.IssueClaimOut{ClaimUID: mustTestUID(t), ProjectID: 42, IssueUID: granted.UID,
				Holder: pending.Holder, HolderInstanceUID: pending.HolderInstanceUID, ClientKind: pending.ClientKind,
				ClaimKind: pending.ClaimKind, AcquiredAt: now, Revision: 1, UpdatedAt: now},
		}))
	}))
	t.Cleanup(hub.Close)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	require.NoError(t, retryPendingClaimsOnceWithFence(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, nil))
	status, err := spoke.DB.ClaimStatusReadOnly(ctx, project.ID, granted.ShortID, now)
	require.NoError(t, err)
	assert.True(t, status.Held)
	_, err = spoke.DB.IssueByUID(ctx, denied.UID, db.IncludeDeletedYes)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func TestPendingClaimTerminalRejectionPrunesMissingIssue(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		capabilities string
	}{
		{name: "missing capability", capabilities: "pull,push"},
		{name: "forbidden", status: http.StatusForbidden},
		{name: "conflict", status: http.StatusConflict},
		{name: "denied response", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-rejected")
			_, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client"))
			require.NoError(t, err)
			require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write([]byte(`{"granted":false,"pending":false}`))
				}
			}))
			t.Cleanup(hub.Close)
			creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token", Capabilities: tc.capabilities}
			require.NoError(t, retryPendingClaimsOnceWithFence(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, nil))
			_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			assert.ErrorIs(t, err, db.ErrNotFound)
		})
	}
}

type countingClaimCleanupStore struct {
	db.Storage
	materializations int
}

func (s *countingClaimCleanupStore) MaterializeFederatedProject(ctx context.Context, projectID int64) error {
	s.materializations++
	return s.Storage.MaterializeFederatedProject(ctx, projectID)
}

func TestPendingClaimCapabilityRejectionCleansUpOnce(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-batch")
	for _, holder := range []string{"first", "second"} {
		_, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, holder))
		require.NoError(t, err)
	}
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	store := &countingClaimCleanupStore{Storage: spoke.DB}
	creds := config.FederationCredential{Token: "token", Capabilities: "pull,push"}
	require.NoError(t, retryPendingClaimsOnceWithFence(ctx, store, binding, creds, clientpkg.Opts{}, nil))
	require.Equal(t, 1, store.materializations)
	_, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestPendingClaimNetworkRejectionsCleanUpOnce(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-network-batch")
	for _, holder := range []string{"first", "second"} {
		_, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, holder))
		require.NoError(t, err)
	}
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(hub.Close)
	store := &countingClaimCleanupStore{Storage: spoke.DB}
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	require.NoError(t, retryPendingClaimsOnceWithFence(ctx, store, binding, creds, clientpkg.Opts{}, nil))
	require.Equal(t, 1, store.materializations)
	_, err := store.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
}

func TestFederationRunnerPublishesClaimCleanupReset(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject := createFederatedHubForPush(t, hub)
	enrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token: "claim-cleanup-token", SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID,
		Capabilities: "pull,push", Actor: "tester",
	})
	require.NoError(t, err)
	project, err := spoke.DB.CreateProjectWithUID(ctx, "claim-cleanup", hubProject.UID)
	require.NoError(t, err)
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Pending", Author: "tester"})
	require.NoError(t, err)
	_, err = spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client"))
	require.NoError(t, err)
	_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: hubProject.ID,
		HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
	credentials := newMoveCredentialStore()
	credentials[project.UID] = config.FederationCredential{HubURL: hub.URL, HubProjectID: hubProject.ID, Token: enrollment.Token, Capabilities: "pull,push"}
	var resets []db.Event
	runner := &Runner{DB: spoke.DB, Credentials: credentials, OnPulledEvents: func(projectID int64, events []db.Event) {
		if projectID == project.ID {
			for _, event := range events {
				if event.Type == db.ProjectScopeResetEventType {
					resets = append(resets, event)
				}
			}
		}
	}}
	require.NoError(t, runner.RunOnce(ctx))
	_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
	require.ErrorIs(t, err, db.ErrNotFound)
	require.Len(t, resets, 1)
	cursor, err := spoke.DB.UIEventCursor(ctx)
	require.NoError(t, err)
	require.Equal(t, cursor, resets[0].ID)
}

func TestAcceptedClaimRetainsIssueDuringRefusal(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable, 0} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "accepted-claim")
			params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
			params.Now = time.Now().Add(-time.Hour)
			pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			require.NoError(t, spoke.DB.MarkPendingClaimAccepted(ctx, pending.RequestUID, db.PendingClaimAcceptedPrefix, time.Now()))
			require.NoError(t, spoke.DB.ResetFederatedProject(ctx, project.ID, 1, 0))
			pendingList, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
			require.NoError(t, err)
			require.Len(t, pendingList, 1)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if status == 0 {
					conn, _, err := w.(http.Hijacker).Hijack()
					require.NoError(t, err)
					_ = conn.Close()
					return
				}
				w.WriteHeader(status)
			}))
			t.Cleanup(hub.Close)
			client, err := NewClient(ctx, hub.URL, "token", clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			applyCtx, resets := db.WithFederationMoveResetCapture(ctx)
			_, err = retryPendingClaim(applyCtx, spoke.DB, client, 42, binding, pendingList[0], nil)
			if status != http.StatusNotFound {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			_, err = spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedYes)
			require.NoError(t, err)
			pendingList, err = spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
			require.NoError(t, err)
			require.Len(t, pendingList, 1)
			require.Empty(t, resets.Resets)
		})
	}
}

func TestPendingClaimRetryRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []int
		denied  bool
		old     bool
	}{
		{name: "credential recovery", answers: []int{403}},
		{name: "accepted then granted", answers: []int{0, 404, 503, 401}, old: true},
		{name: "accepted then denied", answers: []int{0, 404, 503, 401}, denied: true, old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			spoke := testenv.New(t)
			project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-recovery")
			params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "worker")
			if tc.old {
				params.Now = time.Now().Add(-time.Hour)
			}
			pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			status := 0
			now := time.Now().UTC()
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch status {
				case 0:
					require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{Pending: true, RequestUID: pending.RequestUID}))
				case 200:
					claim := &api.IssueClaimOut{ClaimUID: mustTestUID(t), ProjectID: 42, IssueUID: issue.UID, Holder: pending.Holder, HolderInstanceUID: pending.HolderInstanceUID, ClientKind: pending.ClientKind, ClaimKind: pending.ClaimKind, AcquiredAt: now, Revision: 1, UpdatedAt: now}
					require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{Granted: true, Claim: claim}))
				default:
					w.WriteHeader(status)
					if status == 403 {
						_, _ = w.Write([]byte(authInvalidBody))
					}
				}
			}))
			t.Cleanup(hub.Close)
			client, err := NewClient(ctx, hub.URL, "token", clientOptsWithDefault(clientpkg.Opts{}))
			require.NoError(t, err)
			for _, status = range tc.answers {
				_, err := retryPendingClaim(ctx, spoke.DB, client, 42, binding, pending, nil)
				if status == http.StatusServiceUnavailable {
					require.True(t, hubAskedToWait(err))
				} else {
					require.NoError(t, err)
				}
				requests, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
				require.NoError(t, err)
				require.Len(t, requests, 1)
				pending = requests[0]
			}
			status = 200
			if tc.denied {
				status = 409
			}
			_, err = retryPendingClaim(ctx, spoke.DB, client, 42, binding, pending, nil)
			require.NoError(t, err)
			var resolved, rejected int
			require.NoError(t, spoke.DB.QueryRowContext(ctx, `SELECT resolved_at IS NOT NULL, rejected_at IS NOT NULL FROM pending_claim_requests WHERE request_uid = ?`, pending.RequestUID).Scan(&resolved, &rejected))
			if tc.denied {
				require.Equal(t, 1, rejected)
			} else {
				require.Equal(t, 1, resolved)
			}
		})
	}
}

func TestFederationRunnerRunOnceKeepsClaimRetryErrorWhenPullSucceeds(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-refusal")
	params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
	params.Now = time.Now().Add(-time.Hour)
	pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
	require.NoError(t, err)
	require.NoError(t, spoke.DB.MarkPendingClaimAccepted(ctx, pending.RequestUID, db.PendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/42/federation/events":
			require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: binding.PullCursorEventID}))
		case "/api/v1/projects/42/issues/" + issue.UID + "/lease/actions/acquire":
			http.Error(w, "invalid request", http.StatusBadRequest)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	binding = setFederationBindingHubURL(t, spoke.DB, binding, hub.URL)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
	require.NoError(t, config.WriteFederationCredential(project.UID, creds))
	err = (&Runner{DB: spoke.DB}).RunOnce(ctx)
	require.ErrorContains(t, err, "400")
	queued, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	status := requireFederationSyncStatus(t, spoke.DB, project.ID)
	assertStatusTimeSet(t, status.LastPullSuccessAt)
	assertStatusTimeSet(t, status.LastErrorAt)
	require.NotNil(t, status.LastError)
	assert.Contains(t, *status.LastError, "400")
}

func TestPendingClaimRetryPacing(t *testing.T) {
	setup := func(t *testing.T, status int, retryAfter string) (*testenv.Env, db.Project, db.FederationBinding, db.PendingClaimRequest, config.FederationCredential, *int) {
		t.Helper()
		ctx := t.Context()
		spoke := testenv.New(t)
		project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-pacing")
		params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "client")
		params.Now = time.Now().Add(-time.Hour)
		pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
		require.NoError(t, err)
		calls := new(int)
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			*calls++
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			http.Error(w, "failure", status)
		}))
		t.Cleanup(hub.Close)
		creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
		return spoke, project, binding, pending, creds, calls
	}

	t.Run(http.StatusText(http.StatusServiceUnavailable), func(t *testing.T) {
		spoke, project, binding, pending, creds, calls := setup(t, http.StatusServiceUnavailable, "")
		require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
		require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
		queued, err := spoke.DB.ListPendingClaimRequests(t.Context(), project.ID, 0)
		require.NoError(t, err)
		require.Len(t, queued, 1)
		require.NotNil(t, queued[0].LastError)
		assert.Equal(t, 1, *calls)
		require.NoError(t, spoke.DB.MarkPendingClaimAttempt(t.Context(), pending.RequestUID, *queued[0].LastError, time.Now().Add(-16*time.Minute)))
		require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
		assert.Equal(t, 2, *calls)
	})

	t.Run("retry after delays only its claim", func(t *testing.T) {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				spoke, project, binding, pending, creds, calls := setup(t, status, "1800")
				_, err := spoke.DB.EnqueuePendingClaim(t.Context(), pendingClaimParams(spoke.DB, project.ID, pending.IssueUID, "new-client"))
				require.NoError(t, err)
				require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
				assert.Equal(t, 1, *calls)
				require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
				assert.Equal(t, 2, *calls)
				queued, err := spoke.DB.ListPendingClaimRequests(t.Context(), project.ID, 0)
				require.NoError(t, err)
				require.Len(t, queued, 2)
				var message string
				for _, claim := range queued {
					if claim.RequestUID == pending.RequestUID {
						require.NotNil(t, claim.LastError)
						message = *claim.LastError
					}
				}
				require.NotEmpty(t, message)
				require.NoError(t, spoke.DB.MarkPendingClaimAttempt(t.Context(), pending.RequestUID, message, time.Now().Add(-16*time.Minute)))
				require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
				assert.Equal(t, 2, *calls)
				require.NoError(t, spoke.DB.MarkPendingClaimAttempt(t.Context(), pending.RequestUID, message, time.Now().Add(-31*time.Minute)))
				require.NoError(t, retryPendingClaimsOnceWithFence(t.Context(), spoke.DB, binding, creds, clientpkg.Opts{}, nil))
				assert.Equal(t, 3, *calls)
			})
		}
	})
	t.Run("due request beyond first page", func(t *testing.T) {
		prev := pendingClaimRetryPageLimit
		pendingClaimRetryPageLimit = 3
		t.Cleanup(func() { pendingClaimRetryPageLimit = prev })
		ctx := t.Context()
		spoke := testenv.New(t)
		project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-page")
		now := time.Now().UTC()
		for i := range pendingClaimRetryPageLimit + 1 {
			params := pendingClaimParams(spoke.DB, project.ID, issue.ShortID, fmt.Sprintf("client-%d", i))
			params.Now = now.Add(time.Duration(i) * time.Millisecond)
			pending, err := spoke.DB.EnqueuePendingClaim(ctx, params)
			require.NoError(t, err)
			if i < pendingClaimRetryPageLimit {
				require.NoError(t, spoke.DB.MarkPendingClaimAccepted(ctx, pending.RequestUID, db.PendingClaimAcceptedPrefix, now))
			}
		}
		calls := 0
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			http.NotFound(w, r)
		}))
		t.Cleanup(hub.Close)
		creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: 42, Token: "token"}
		require.NoError(t, retryPendingClaimsOnceWithFence(ctx, spoke.DB, binding, creds, clientpkg.Opts{}, nil))
		assert.Equal(t, 1, calls)
	})
}

func TestPendingClaimRetryUnknownCapabilitiesTransportFailureRetriesAfterReconnect(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	t.Setenv("KATA_HOME", spoke.Home)
	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	hubIssue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: hubProject.ID,
		Title:     "pending from replica setup",
		Author:    "tester",
	})
	require.NoError(t, err)
	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token:            "replica-claim-token",
		SpokeInstanceUID: spoke.DB.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,claim",
		Actor:            "tester",
	})
	require.NoError(t, err)
	var replica api.CreateFederationReplicaResponseBody
	postJSON(t, spoke.URL, "/api/v1/federation/replicas", map[string]any{
		"hub_url":                 hub.URL,
		"hub_project_id":          hubProject.ID,
		"hub_project_uid":         meta.ProjectUID,
		"project_name":            meta.ProjectName,
		"replay_horizon_event_id": meta.ReplayHorizonEventID,
		"token":                   created.Token,
		"actor":                   "tester",
	}, &replica)
	creds, err := config.ReadFederationCredentials()
	require.NoError(t, err)
	require.Empty(t, creds.Projects[replica.Project.UID].Capabilities)

	require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))
	spokeIssue, err := spoke.DB.IssueByUID(ctx, hubIssue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	pending, err := spoke.DB.EnqueuePendingClaim(ctx, db.PendingClaimParams{
		ProjectID: replica.Project.ID,
		IssueRef:  spokeIssue.ShortID,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: spoke.DB.InstanceUID(),
			Holder:            "tester",
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Purpose:   "edit",
		Now:       time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NoError(t, config.WriteFederationCredential(replica.Project.UID, config.FederationCredential{
		HubURL:       "http://127.0.0.1:1",
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	binding, err := spoke.DB.FederationBindingByProject(ctx, replica.Project.ID)
	require.NoError(t, err)
	binding = setFederationBindingHubURL(t, spoke.DB, binding, "http://127.0.0.1:1")

	require.Error(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))
	var firstAttemptAt *time.Time
	require.NoError(t, spoke.DB.QueryRowContext(ctx,
		`SELECT last_attempt_at FROM pending_claim_requests WHERE request_uid = ?`, pending.RequestUID).Scan(&firstAttemptAt))
	assert.Nil(t, firstAttemptAt)
	require.NoError(t, config.WriteFederationCredential(replica.Project.UID, config.FederationCredential{
		HubURL:       hub.URL,
		HubProjectID: hubProject.ID,
		Token:        created.Token,
	}))
	setFederationBindingHubURL(t, spoke.DB, binding, hub.URL)

	require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))

	var resolvedAt time.Time
	require.NoError(t, spoke.DB.QueryRowContext(ctx,
		`SELECT resolved_at FROM pending_claim_requests WHERE request_uid = ?`, pending.RequestUID).Scan(&resolvedAt))
	assert.False(t, resolvedAt.IsZero())
	status, err := spoke.DB.ClaimStatus(ctx, replica.Project.ID, spokeIssue.ShortID, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, status.Held)
	assert.Equal(t, "tester", status.Holder.Holder)
}

func TestFederationClaimRetryCapabilityRules(t *testing.T) {
	ctx := t.Context()
	t.Run("sends accepted claims without capability", func(t *testing.T) {
		spoke := testenv.New(t)
		t.Setenv("KATA_HOME", spoke.Home)
		project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "known-no-claim")
		claimRequests := 0
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/projects/42/federation/events" {
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: binding.PullCursorEventID}))
				return
			}
			if r.URL.Path == "/api/v1/projects/42/issues/"+issue.UID+"/lease/actions/acquire" {
				claimRequests++
				http.Error(w, "claim denied", http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(hub.Close)
		binding = setFederationBindingHubURL(t, spoke.DB, binding, hub.URL)
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       hub.URL,
			HubProjectID: 42,
			Token:        "token",
			Capabilities: "pull,push",
		}))
		pending, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "known-cli"))
		require.NoError(t, err)
		accepted, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "accepted-cli"))
		require.NoError(t, err)
		require.NoError(t, spoke.DB.MarkPendingClaimAccepted(ctx, accepted.RequestUID, db.PendingClaimAcceptedPrefix, time.Now().Add(-16*time.Minute)))

		require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))

		assert.Equal(t, 1, claimRequests)
		queued, err := spoke.DB.ListPendingClaimRequests(ctx, project.ID, 0)
		require.NoError(t, err)
		assert.Empty(t, queued)
		var reason string
		require.NoError(t, spoke.DB.QueryRowContext(ctx, `SELECT last_error FROM pending_claim_requests WHERE request_uid = ?`, pending.RequestUID).Scan(&reason))
		assert.Equal(t, "lease capability unavailable", reason)
		status := requireFederationSyncStatus(t, spoke.DB, project.ID)
		assert.Nil(t, status.LastErrorAt)
		assert.Nil(t, status.LastError)
	})

	t.Run("older credential without capabilities attempts once and records 403", func(t *testing.T) {
		spoke := testenv.New(t)
		t.Setenv("KATA_HOME", spoke.Home)
		project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "older-no-cap")
		claimRequests := 0
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/projects/42/federation/events":
				require.NoError(t, json.NewEncoder(w).Encode(api.PollEventsBody{NextAfterID: binding.PullCursorEventID}))
			case "/api/v1/projects/42/issues/" + issue.UID + "/lease/actions/acquire":
				claimRequests++
				http.Error(w, "claim forbidden", http.StatusForbidden)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(hub.Close)
		binding = setFederationBindingHubURL(t, spoke.DB, binding, hub.URL)
		require.NoError(t, config.WriteFederationCredential(project.UID, config.FederationCredential{
			HubURL:       hub.URL,
			HubProjectID: 42,
			Token:        "token",
		}))
		pending, err := spoke.DB.EnqueuePendingClaim(ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "older-cli"))
		require.NoError(t, err)

		require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))
		require.NoError(t, (&Runner{DB: spoke.DB}).RunOnce(ctx))

		assert.Equal(t, 1, claimRequests)
		assertPendingRejectedWithError(t, spoke.DB, pending.RequestUID, "returned 403")
		status := requireFederationSyncStatus(t, spoke.DB, project.ID)
		assert.Nil(t, status.LastErrorAt)
		assert.Nil(t, status.LastError)
	})
}

func TestPendingClaimRetryDoesNotPersistAfterLeaseLoss(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, issue, binding := createPendingClaimRetrySpoke(t, spoke.DB, "claim-lease-loss")
	pending, err := spoke.DB.EnqueuePendingClaim(
		ctx, pendingClaimParams(spoke.DB, project.ID, issue.ShortID, "lease-client"),
	)
	require.NoError(t, err)

	requestStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/projects/42/issues/"+issue.UID+"/lease/actions/acquire", r.URL.Path)
		close(requestStarted)
		<-releaseResponse
		require.NoError(t, json.NewEncoder(w).Encode(api.ClaimActionResponseBody{Granted: false}))
	}))
	t.Cleanup(hub.Close)

	leaseLost := make(chan struct{})
	validateLease := func(context.Context) error {
		select {
		case <-leaseLost:
			return errTestFederationLeaseLost
		default:
			return nil
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- retryPendingClaimsOnceWithFence(ctx, spoke.DB, binding, config.FederationCredential{
			HubURL: hub.URL, HubProjectID: 42, Token: "token", Capabilities: "pull,claim",
		}, clientOptsWithDefault(clientpkg.Opts{}), validateLease)
	}()
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "pending claim retry did not reach the hub")
	}
	close(leaseLost)
	close(releaseResponse)

	select {
	case err = <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "pending claim retry did not stop after lease loss")
	}
	assert.ErrorIs(t, err, errTestFederationLeaseLost)
	var untouched int
	require.NoError(t, spoke.DB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pending_claim_requests
		 WHERE request_uid = ?
		   AND rejected_at IS NULL AND resolved_at IS NULL
		   AND last_attempt_at IS NULL AND last_error IS NULL`, pending.RequestUID).Scan(&untouched))
	assert.Equal(t, 1, untouched, "lease loss must leave the pending request for the elected successor")
}

func requireFederationSyncStatus(t *testing.T, store *sqlitestore.Store, projectID int64) db.FederationSyncStatus {
	t.Helper()
	got, err := store.FederationSyncStatusByProject(t.Context(), projectID)
	require.NoError(t, err)
	return got
}

func assertStatusTimeSet(t *testing.T, got *time.Time) {
	t.Helper()
	require.NotNil(t, got)
	assert.False(t, got.IsZero())
}

func mustIssueUIDByTitle(t *testing.T, store *sqlitestore.Store, title string) string {
	t.Helper()
	var uid string
	require.NoError(t, store.QueryRowContext(t.Context(),
		`SELECT uid FROM issues WHERE title = ?`, title).Scan(&uid))
	return uid
}

func createPendingClaimRetrySpoke(t *testing.T, store db.Storage, name string) (db.Project, db.Issue, db.FederationBinding) {
	t.Helper()
	ctx := t.Context()
	project, err := store.CreateProject(ctx, name)
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     "pending claim",
		Author:    "tester",
	})
	require.NoError(t, err)
	binding, err := store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            project.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               "http://127.0.0.1:1",
		HubProjectID:         42,
		HubProjectUID:        project.UID,
		ReplayHorizonEventID: 1,
		Actor:                "tester",
		Enabled:              true,
	})
	require.NoError(t, err)
	return project, issue, binding
}

func setFederationBindingHubURL(
	t *testing.T,
	store *sqlitestore.Store,
	binding db.FederationBinding,
	hubURL string,
) db.FederationBinding {
	t.Helper()
	binding.HubURL = hubURL
	updated, err := store.UpsertFederationBinding(t.Context(), binding)
	require.NoError(t, err)
	return updated
}

func pendingClaimParams(store db.Storage, projectID int64, issueRef, holder string) db.PendingClaimParams {
	return db.PendingClaimParams{
		ProjectID: projectID,
		IssueRef:  issueRef,
		Principal: db.ClaimPrincipal{
			HolderInstanceUID: store.InstanceUID(),
			Holder:            holder,
			ClientKind:        "cli",
		},
		ClaimKind: "hard",
		Now:       time.Now().UTC(),
	}
}

func assertPendingRejectedWithError(t *testing.T, store *sqlitestore.Store, requestUID, wantError string) {
	t.Helper()
	var (
		rejectedAt time.Time
		lastError  string
	)
	require.NoError(t, store.QueryRowContext(t.Context(), `
		SELECT rejected_at, last_error
		  FROM pending_claim_requests
		 WHERE request_uid = ?`, requestUID).Scan(&rejectedAt, &lastError))
	assert.False(t, rejectedAt.IsZero())
	assert.Contains(t, lastError, wantError)
}

func assertHubOriginEventCount(ctx context.Context, store *sqlitestore.Store, projectID int64, originInstanceUID string, want int) error {
	var got int
	err := store.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM events WHERE project_id = ? AND origin_instance_uid = ?`,
		projectID, originInstanceUID).Scan(&got)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("origin event count = %d, want %d", got, want)
	}
	return nil
}

type matrixFederationProject struct {
	tag        string
	hub        db.Project
	local      db.Project
	issue      db.Issue
	credential config.FederationCredential
	before     bool
	enrolled   bool
}

func matrixCreateHubProject(t *testing.T, hub *testenv.Env, name string) db.Project {
	t.Helper()
	project, err := hub.DB.CreateProject(t.Context(), name)
	require.NoError(t, err)
	_, err = hub.DB.EnableProjectFederation(t.Context(), project.ID, "tester")
	require.NoError(t, err)
	return project
}

func matrixCreateEnrollment(
	t *testing.T,
	hub, spoke *testenv.Env,
	project db.Project,
	token string,
) db.CreatedFederationEnrollment {
	t.Helper()
	created, err := hub.DB.CreateFederationEnrollment(t.Context(), db.CreateFederationEnrollmentParams{
		Token:                        token,
		SpokeInstanceUID:             spoke.DB.InstanceUID(),
		ProjectID:                    &project.ID,
		Capabilities:                 "pull,push",
		Actor:                        "tester",
		AllowAdoptionSnapshotAuthors: true,
	})
	require.NoError(t, err)
	return created
}

func matrixCredential(hubURL string, projectID int64, token string) config.FederationCredential {
	return config.FederationCredential{
		HubURL:       hubURL,
		HubProjectID: projectID,
		Token:        token,
		Capabilities: "pull,push",
	}
}

func matrixCreateInitialState(t *testing.T, store *sqlitestore.Store, project db.Project, tag string) db.Issue {
	t.Helper()
	owner := tag + "-initial-owner"
	priority := int64(3)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{
		ProjectID: project.ID,
		Title:     tag + " initial title",
		Body:      tag + " initial body",
		Author:    "tester",
		Labels:    []string{tag + "-initial-label"},
		Owner:     &owner,
		Priority:  &priority,
		Metadata: map[string]jsontext.Value{
			"phase": jsontext.Value(`"initial"`),
		},
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID,
		Author:  "tester",
		Body:    tag + " initial comment",
	})
	require.NoError(t, err)
	_, _, changed, err := store.CloseIssue(t.Context(), issue.ID, "done", "tester", "initial close", nil)
	require.NoError(t, err)
	require.True(t, changed)
	issue, _, changed, err = store.ReopenIssue(t.Context(), issue.ID, "tester")
	require.NoError(t, err)
	require.True(t, changed)
	_, err = store.PatchProjectMetadata(t.Context(), db.PatchProjectMetadataIn{
		ProjectID: project.ID,
		Actor:     "tester",
		Patch: map[string]jsontext.Value{
			"phase": jsontext.Value(`"` + tag + `-initial"`),
		},
	})
	require.NoError(t, err)
	return issue
}

func matrixCreateCrossProjectLink(t *testing.T, store *sqlitestore.Store, first, peer db.Issue) {
	t.Helper()
	_, _, err := store.CreateLinkAndEvent(t.Context(), db.CreateLinkParams{
		FromIssueID: first.ID,
		ToIssueID:   peer.ID,
		Type:        "blocks",
		Author:      "tester",
	}, db.LinkEventParams{
		EventType:    "issue.linked",
		EventIssueID: first.ID,
		FromShortID:  first.ShortID,
		FromUID:      first.UID,
		ToShortID:    peer.ShortID,
		ToUID:        peer.UID,
		Actor:        "tester",
	})
	require.NoError(t, err)
}

func matrixAdoptProject(
	t *testing.T,
	hub, spoke *sqlitestore.Store,
	hubURL string,
	project *matrixFederationProject,
) {
	t.Helper()
	hubBinding, err := hub.FederationBindingByProject(t.Context(), project.hub.ID)
	require.NoError(t, err)
	result, err := spoke.AdoptProjectIntoFederation(t.Context(), db.AdoptProjectIntoFederationParams{
		ProjectID:            project.local.ID,
		HubURL:               hubURL,
		HubProjectID:         project.hub.ID,
		HubProjectUID:        project.hub.UID,
		ReplayHorizonEventID: hubBinding.ReplayHorizonEventID,
		HubEventFeatures:     db.SupportedEventFeatures,
		Actor:                "tester",
	})
	require.NoError(t, err)
	project.local = result.Project
	if project.issue.ID != 0 {
		project.issue, err = spoke.IssueByUID(t.Context(), project.issue.UID, db.IncludeDeletedYes)
		require.NoError(t, err)
	}
	project.enrolled = true
}

func matrixApplyPostEnrollmentState(
	t *testing.T,
	store *sqlitestore.Store,
	issue db.Issue,
	tag string,
) db.Issue {
	t.Helper()
	title := tag + " final title"
	body := tag + " final body"
	owner := tag + "-final-owner"
	priority := int64(1)
	result, err := store.EditIssueAtomic(t.Context(), db.EditIssueAtomicParams{
		IssueID: issue.ID, Actor: "tester", Title: &title, Body: &body,
		Owner: &owner, SetPriority: &priority,
	})
	require.NoError(t, err)
	_, _, err = store.AddLabelAndEvent(t.Context(), issue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: tag + "-final-label", Actor: "tester",
	})
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(t.Context(), db.PatchIssueMetadataIn{
		IssueID: issue.ID,
		Actor:   "tester",
		Patch: map[string]jsontext.Value{
			"phase": jsontext.Value(`"final"`),
		},
	})
	require.NoError(t, err)
	_, _, err = store.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: issue.ID, Author: "tester", Body: tag + " final comment",
	})
	require.NoError(t, err)
	return result.Issue
}

func matrixSyncProject(t *testing.T, spoke *sqlitestore.Store, project *matrixFederationProject, credentials config.FederationCredentialStore) {
	t.Helper()
	binding, err := spoke.FederationBindingByProject(t.Context(), project.local.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnce(t.Context(), spoke, binding, project.credential, credentials))
}

func matrixAssertPortableState(
	t *testing.T,
	hub *sqlitestore.Store,
	hubProjectID int64,
	issueUID, tag string,
) {
	t.Helper()
	issue, err := hub.IssueByUID(t.Context(), issueUID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, hubProjectID, issue.ProjectID)
	assert.Equal(t, tag+" final title", issue.Title)
	assert.Equal(t, tag+" final body", issue.Body)
	require.NotNil(t, issue.Owner)
	assert.Equal(t, tag+"-final-owner", *issue.Owner)
	require.NotNil(t, issue.Priority)
	assert.Equal(t, int64(1), *issue.Priority)
	assert.Equal(t, "open", issue.Status)
	assert.JSONEq(t, `{"phase":"final"}`, string(issue.Metadata))
	labels, err := hub.LabelsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	var gotLabels []string
	for _, label := range labels {
		gotLabels = append(gotLabels, label.Label)
	}
	assert.ElementsMatch(t, []string{tag + "-initial-label", tag + "-final-label"}, gotLabels)
	comments, err := hub.CommentsByIssue(t.Context(), issue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, tag+" initial comment", comments[0].Body)
	assert.Equal(t, tag+" final comment", comments[1].Body)
	project, err := hub.ProjectByID(t.Context(), hubProjectID)
	require.NoError(t, err)
	assert.JSONEq(t, `{"phase":"`+tag+`-initial"}`, string(project.Metadata))
}

func matrixAssertPushDrained(t *testing.T, spoke *sqlitestore.Store, projectID int64) {
	t.Helper()
	binding, err := spoke.FederationBindingByProject(t.Context(), projectID)
	require.NoError(t, err)
	pending, _, err := spoke.PendingFederationPushStats(
		t.Context(), projectID, spoke.InstanceUID(), binding.PushCursorEventID)
	require.NoError(t, err)
	assert.Zero(t, pending)
	_, err = spoke.ActiveFederationQuarantine(t.Context(), projectID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
}

func matrixAssertLinkCount(t *testing.T, store *sqlitestore.Store, firstUID, peerUID string, want int) {
	t.Helper()
	var got int
	require.NoError(t, store.QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		  FROM links
		 WHERE from_issue_uid = ? AND to_issue_uid = ? AND type = 'blocks'`,
		firstUID, peerUID).Scan(&got))
	assert.Equal(t, want, got)
}

func matrixApplyHubFollowup(
	t *testing.T,
	hub *sqlitestore.Store,
	first, peer *matrixFederationProject,
) {
	t.Helper()
	firstIssue, err := hub.IssueByUID(t.Context(), first.issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	title := "first hub followup"
	_, err = hub.EditIssueAtomic(t.Context(), db.EditIssueAtomicParams{
		IssueID: firstIssue.ID, Actor: "hub-operator", Title: &title,
	})
	require.NoError(t, err)
	_, _, err = hub.CreateComment(t.Context(), db.CreateCommentParams{
		IssueID: firstIssue.ID, Author: "hub-operator", Body: "first hub comment",
	})
	require.NoError(t, err)
	peerIssue, err := hub.IssueByUID(t.Context(), peer.issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	_, _, err = hub.AddLabelAndEvent(t.Context(), peerIssue.ID, db.LabelEventParams{
		EventType: "issue.labeled", Label: "peer-hub-label", Actor: "hub-operator",
	})
	require.NoError(t, err)
	_, _, changed, err := hub.CloseIssue(
		t.Context(), peerIssue.ID, "done", "hub-operator", "hub close", nil)
	require.NoError(t, err)
	require.True(t, changed)
}

func matrixAssertPulledFollowup(
	t *testing.T,
	spoke *sqlitestore.Store,
	first, peer *matrixFederationProject,
) {
	t.Helper()
	firstIssue, err := spoke.IssueByUID(t.Context(), first.issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, first.local.ID, firstIssue.ProjectID)
	assert.Equal(t, "first hub followup", firstIssue.Title)
	comments, err := spoke.CommentsByIssue(t.Context(), firstIssue.ID)
	require.NoError(t, err)
	require.Len(t, comments, 3)
	assert.Equal(t, "first hub comment", comments[2].Body)
	peerIssue, err := spoke.IssueByUID(t.Context(), peer.issue.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	assert.Equal(t, peer.local.ID, peerIssue.ProjectID)
	assert.Equal(t, "closed", peerIssue.Status)
	labels, err := spoke.LabelsByIssue(t.Context(), peerIssue.ID)
	require.NoError(t, err)
	var hasHubLabel bool
	for _, label := range labels {
		hasHubLabel = hasHubLabel || label.Label == "peer-hub-label"
	}
	assert.True(t, hasHubLabel)
}

func matrixAssertPullCursors(
	t *testing.T,
	hub, spoke *sqlitestore.Store,
	projects []*matrixFederationProject,
) {
	t.Helper()
	for _, project := range projects {
		var hubHighWater int64
		require.NoError(t, hub.QueryRowContext(t.Context(),
			`SELECT COALESCE(MAX(id), 0) FROM events WHERE project_id = ?`, project.hub.ID).Scan(&hubHighWater))
		binding, err := spoke.FederationBindingByProject(t.Context(), project.local.ID)
		require.NoError(t, err)
		assert.Equal(t, hubHighWater, binding.PullCursorEventID)
	}
}

func createFederatedHubForPush(t *testing.T, env *testenv.Env) db.Project {
	t.Helper()
	ctx := t.Context()
	project, err := env.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, err = env.DB.EnableProjectFederation(ctx, project.ID, "tester")
	require.NoError(t, err)
	return project
}

func fastFailHubURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func postJSON(t *testing.T, baseURL, path string, body, out any) {
	t.Helper()
	bs, err := json.Marshal(body)
	require.NoError(t, err)
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+path, bytes.NewReader(bs))
	require.NoError(t, reqErr)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // test helper against loopback
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equalf(t, http.StatusOK, resp.StatusCode, "POST %s", path)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
}

func assertFoldedIssuesMatch(t *testing.T, hub, spoke *sqlitestore.Store, hubProjectID, spokeProjectID, hubAfterID int64) {
	t.Helper()
	ctx := t.Context()
	hubEvents, err := hub.EventsAfter(ctx, db.EventsAfterParams{ProjectID: hubProjectID, AfterID: hubAfterID, Limit: 1000})
	require.NoError(t, err)
	spokeEvents, err := spoke.EventsAfter(ctx, db.EventsAfterParams{ProjectID: spokeProjectID, Limit: 1000})
	require.NoError(t, err)
	hubFold := db.FoldEvents(eventsToFold(hubEvents))
	spokeFold := db.FoldEvents(eventsToFold(spokeEvents))
	assert.Equal(t, hubFold.Issues, spokeFold.Issues)
	assert.Equal(t, hubFold.Comments, spokeFold.Comments)
	assert.Equal(t, hubFold.Labels, spokeFold.Labels)
}

func eventsToFold(events []db.Event) []db.FoldEvent {
	out := make([]db.FoldEvent, 0, len(events))
	for _, ev := range events {
		var issueUID string
		if ev.IssueUID != nil {
			issueUID = *ev.IssueUID
		}
		var relatedUID string
		if ev.RelatedIssueUID != nil {
			relatedUID = *ev.RelatedIssueUID
		}
		out = append(out, db.FoldEvent{
			UID:               ev.UID,
			OriginInstanceUID: ev.OriginInstanceUID,
			ProjectUID:        ev.ProjectUID,
			IssueUID:          issueUID,
			RelatedIssueUID:   relatedUID,
			Type:              ev.Type,
			Actor:             ev.Actor,
			HLCPhysicalMS:     ev.HLCPhysicalMS,
			HLCCounter:        ev.HLCCounter,
			CreatedAt:         ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			Payload:           jsontext.Value(ev.Payload),
		})
	}
	return out
}

func syncTestEnvelope(
	t *testing.T,
	eventID int64,
	projectUID string,
	projectName string,
	issueUID *string,
	relatedIssueUID *string,
	eventType string,
	payload string,
) api.EventEnvelope {
	t.Helper()
	createdAt := time.Date(2026, 5, 23, 12, 0, int(eventID), 0, time.UTC)
	eventUID := mustTestUID(t)
	raw := jsontext.Value(payload)
	const originInstanceUID = "01HZNQ7VFPK1XGD8R5MABCD4EZ"
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               eventUID,
		OriginInstanceUID: originInstanceUID,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          issueUID,
		RelatedIssueUID:   relatedIssueUID,
		Type:              eventType,
		Actor:             "hub",
		HLCPhysicalMS:     eventID,
		HLCCounter:        0,
		CreatedAt:         createdAt.Format("2006-01-02T15:04:05.000Z"),
		Payload:           raw,
	})
	require.NoError(t, err)
	return api.EventEnvelope{
		EventID:           eventID,
		EventUID:          eventUID,
		OriginInstanceUID: originInstanceUID,
		Type:              eventType,
		ProjectID:         42,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          issueUID,
		RelatedIssueUID:   relatedIssueUID,
		Actor:             "hub",
		HLCPhysicalMS:     eventID,
		HLCCounter:        0,
		ContentHash:       hash,
		Payload:           raw,
		CreatedAt:         createdAt,
	}
}

func syncTestEvent(
	t *testing.T,
	eventID int64,
	projectUID string,
	projectName string,
	issueUID *string,
	eventType string,
	payload string,
) db.Event {
	t.Helper()
	createdAt := time.Date(2026, 5, 23, 12, 0, int(eventID), 0, time.UTC)
	eventUID := mustTestUID(t)
	raw := jsontext.Value(payload)
	const originInstanceUID = "01HZNQ7VFPK1XGD8R5MABCD4EY"
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               eventUID,
		OriginInstanceUID: originInstanceUID,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          issueUID,
		Type:              eventType,
		Actor:             "agent",
		HLCPhysicalMS:     eventID,
		HLCCounter:        0,
		CreatedAt:         createdAt.Format("2006-01-02T15:04:05.000Z"),
		Payload:           raw,
	})
	require.NoError(t, err)
	return db.Event{
		ID:                eventID,
		UID:               eventUID,
		OriginInstanceUID: originInstanceUID,
		ProjectID:         1,
		ProjectUID:        projectUID,
		ProjectName:       projectName,
		IssueUID:          issueUID,
		Type:              eventType,
		Actor:             "agent",
		Payload:           payload,
		HLCPhysicalMS:     eventID,
		HLCCounter:        0,
		ContentHash:       hash,
		CreatedAt:         createdAt,
	}
}

func eventEnvelopeForSyncTest(event db.Event, eventID int64) api.EventEnvelope {
	var payload jsontext.Value
	if event.Payload != "" {
		payload = jsontext.Value(event.Payload)
	}
	return api.EventEnvelope{
		EventID:           eventID,
		EventUID:          event.UID,
		OriginInstanceUID: event.OriginInstanceUID,
		Type:              event.Type,
		ProjectID:         event.ProjectID,
		ProjectUID:        event.ProjectUID,
		ProjectName:       event.ProjectName,
		IssueID:           event.IssueID,
		IssueUID:          event.IssueUID,
		IssueShortID:      event.IssueShortID,
		RelatedIssueID:    event.RelatedIssueID,
		RelatedIssueUID:   event.RelatedIssueUID,
		Actor:             event.Actor,
		HLCPhysicalMS:     event.HLCPhysicalMS,
		HLCCounter:        event.HLCCounter,
		ContentHash:       event.ContentHash,
		Payload:           payload,
		CreatedAt:         event.CreatedAt,
	}
}

func rehashEventEnvelope(t *testing.T, ev *api.EventEnvelope) {
	t.Helper()
	payload := ev.Payload
	if len(payload) == 0 {
		payload = jsontext.Value(`{}`)
	}
	hash, err := db.EventContentHash(db.EventHashInput{
		UID:               ev.EventUID,
		OriginInstanceUID: ev.OriginInstanceUID,
		ProjectUID:        ev.ProjectUID,
		ProjectName:       ev.ProjectName,
		IssueUID:          ev.IssueUID,
		RelatedIssueUID:   ev.RelatedIssueUID,
		Type:              ev.Type,
		Actor:             ev.Actor,
		HLCPhysicalMS:     ev.HLCPhysicalMS,
		HLCCounter:        ev.HLCCounter,
		CreatedAt:         ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
		Payload:           payload,
	})
	require.NoError(t, err)
	ev.ContentHash = hash
}

func mustTestUID(t *testing.T) string {
	t.Helper()
	uid, err := katauid.New()
	require.NoError(t, err)
	return uid
}

func shortIDForSyncTest(uid string) string {
	if len(uid) <= 4 {
		return strings.ToLower(uid)
	}
	return strings.ToLower(uid[len(uid)-4:])
}

func openDaemonclientTestDB(t *testing.T) (*sqlitestore.Store, string) {
	t.Helper()
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "kata.db")
	store, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func TestClientOptsWithDefaultUsesFederationTimeout(t *testing.T) {
	opts := clientOptsWithDefault(clientpkg.Opts{})

	assert.Equal(t, defaultFederationClientTimeout, opts.Timeout)
	assert.Greater(t, defaultFederationClientTimeout, clientpkg.DefaultHTTPTimeout,
		"federation pushes and polls are bulk operations and need a larger budget than interactive calls")
}

func TestClientOptsWithDefaultHonorsHTTPTimeoutEnv(t *testing.T) {
	t.Setenv(clientpkg.HTTPTimeoutEnvVar, "90s")

	opts := clientOptsWithDefault(clientpkg.Opts{})

	assert.Equal(t, 90*time.Second, opts.Timeout)
}

func TestClientOptsWithDefaultIgnoresUnparseableHTTPTimeoutEnv(t *testing.T) {
	t.Setenv(clientpkg.HTTPTimeoutEnvVar, "30")

	opts := clientOptsWithDefault(clientpkg.Opts{})

	assert.Equal(t, defaultFederationClientTimeout, opts.Timeout)
}

func TestClientOptsWithDefaultKeepsExplicitTimeout(t *testing.T) {
	t.Setenv(clientpkg.HTTPTimeoutEnvVar, "90s")

	opts := clientOptsWithDefault(clientpkg.Opts{Timeout: 7 * time.Second})

	assert.Equal(t, 7*time.Second, opts.Timeout)
}

// A hub that predates comment replies must refuse a reply-bearing push by wire
// version, which the spoke retries after the hub upgrades, instead of
// validating the reply target and quarantining the push.
func TestSyncFederationOnceReplyPushToOlderHubDoesNotQuarantine(t *testing.T) {
	ctx := t.Context()
	spoke := testenv.New(t)
	project, err := spoke.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:1",
		HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 50, PullCursorEventID: 49,
		PushEnabled: true, Actor: "tester", Enabled: true,
	})
	require.NoError(t, err)
	source, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "source", Author: "tester"})
	require.NoError(t, err)
	target, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "target", Author: "tester"})
	require.NoError(t, err)
	finding, _, err := spoke.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "tester", Body: "Finding"})
	require.NoError(t, err)
	_, _, err = spoke.DB.CreateComment(ctx, db.CreateCommentParams{
		IssueID: source.ID, Author: "tester", Body: "Confirmed", ReplyToUID: finding.UID, ReplyKind: "confirm",
	})
	require.NoError(t, err)
	const olderHubSchema = 31
	requests := 0
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/projects/42/federation/events:ingest" {
			http.NotFound(w, r)
			return
		}
		requests++
		var body api.FederationIngestEventsRequestBody
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		w.Header().Set("Content-Type", "application/json")
		if body.SchemaVersion <= olderHubSchema {
			w.WriteHeader(http.StatusOK)
			require.NoError(t, json.NewEncoder(w).Encode(api.FederationIngestEventsBody{
				Accepted: len(body.Events), PushCursorEventID: body.Events[len(body.Events)-1].EventID,
			}))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		require.NoError(t, json.NewEncoder(w).Encode(api.ErrorEnvelope{
			Status: http.StatusBadRequest,
			Error: api.ErrorBody{
				Code: "unsupported_federation_schema",
				Message: fmt.Sprintf("federation ingest schema_version %d is newer than hub schema_version %d",
					body.SchemaVersion, olderHubSchema),
			},
		}))
	}))
	t.Cleanup(hub.Close)

	err = SyncFederationOnce(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: 42, Token: "token",
	})

	require.ErrorIs(t, err, errFederationPushAwaitsHubUpgrade)
	require.ErrorContains(t, err, "schema_version")
	assert.Equal(t, 1, requests)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, project.ID, db.FederationQuarantineDirectionPush)
	assert.ErrorIs(t, err, db.ErrNotFound)
	binding, err = spoke.DB.FederationBindingByProject(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), binding.PushCursorEventID, "the reply stays pending until the hub upgrades")
}

// Forward the real SQLite behavior while observing the full-fold boundary.
type pullMaterializationCounter struct {
	*sqlitestore.Store
	fullFolds int
}

func (s *pullMaterializationCounter) MaterializeFederatedProject(ctx context.Context, projectID int64) error {
	s.fullFolds++
	return s.Store.MaterializeFederatedProject(ctx, projectID)
}

func TestSyncFederationOnceMaterializesOnlyTouchedIssue(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	p, err := hub.DB.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	first, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "first", Author: "tester"})
	require.NoError(t, err)
	other, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "other", Author: "tester", Labels: []string{"retained"}})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: other.ID, Author: "tester", Body: "retained note"})
	require.NoError(t, err)
	meta, err := hub.DB.EnableProjectFederation(ctx, p.ID, "tester")
	require.NoError(t, err)
	enrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{Token: "pull-token", SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &p.ID, Capabilities: "pull", Actor: "tester"})
	require.NoError(t, err)
	replica, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-project", p.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: p.ID, HubProjectUID: p.UID, ReplayHorizonEventID: meta.ReplayHorizonEventID, PullCursorEventID: meta.ReplayHorizonEventID - 1, Enabled: true})
	require.NoError(t, err)
	creds := config.FederationCredential{HubURL: hub.URL, HubProjectID: p.ID, Token: enrollment.Token}
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, creds))
	// A full fold would repair this unrelated projection. Scoped pulls must
	// leave it alone, including its comments and labels.
	_, err = spoke.DB.ExecContext(ctx, `UPDATE issues SET title='local projection' WHERE uid=?`, other.UID)
	require.NoError(t, err)
	_, _, _, err = hub.DB.EditIssue(ctx, db.EditIssueParams{IssueID: first.ID, Title: new("updated"), Actor: "tester"})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: first.ID, Author: "tester", Body: "new note"})
	require.NoError(t, err)
	_, _, err = hub.DB.AddLabelAndEvent(ctx, first.ID, db.LabelEventParams{EventType: "issue.labeled", Label: "new-label", Actor: "tester"})
	require.NoError(t, err)
	binding, err = spoke.DB.FederationBindingByProject(ctx, replica.ID)
	require.NoError(t, err)
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, binding, creds))
	got, err := spoke.DB.IssueByUID(ctx, first.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "updated", got.Title)
	untouched, err := spoke.DB.IssueByUID(ctx, other.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "local projection", untouched.Title, "unrelated issue must not be refolded")
	retainedComments, err := spoke.DB.CommentsByIssue(ctx, untouched.ID)
	require.NoError(t, err)
	require.Len(t, retainedComments, 1)
	require.Equal(t, "retained note", retainedComments[0].Body)
	retainedLabels, err := spoke.DB.LabelsByIssue(ctx, untouched.ID)
	require.NoError(t, err)
	require.Len(t, retainedLabels, 1)
	require.Equal(t, "retained", retainedLabels[0].Label)
	comments, err := spoke.DB.CommentsByIssue(ctx, got.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "new note", comments[0].Body)
	labels, err := spoke.DB.LabelsByIssue(ctx, got.ID)
	require.NoError(t, err)
	require.Len(t, labels, 1)
	require.Equal(t, "new-label", labels[0].Label)
	require.NoError(t, spoke.DB.MaterializeFederatedProject(ctx, replica.ID))
	fullComments, err := spoke.DB.CommentsByIssue(ctx, got.ID)
	require.NoError(t, err)
	require.Equal(t, comments, fullComments)
	fullLabels, err := spoke.DB.LabelsByIssue(ctx, got.ID)
	require.NoError(t, err)
	require.Equal(t, labels, fullLabels)
	folded, err := spoke.DB.IssueByUID(ctx, first.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, got, folded, "incremental issue state must match a full fold")
	assertFoldedIssuesMatch(t, hub.DB, spoke.DB, p.ID, replica.ID, meta.ReplayHorizonEventID-1)
}

func TestSyncFederationOnceScopedMovePullLeavesSiblingsAlone(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	source, err := hub.DB.CreateProject(ctx, "hub-source")
	require.NoError(t, err)
	dest, err := hub.DB.CreateProject(ctx, "hub-dest")
	require.NoError(t, err)

	moved, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "moving-work", Author: "tester", Labels: []string{"carried"}})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.ID, Author: "tester", Body: "carried note"})
	require.NoError(t, err)
	sourceSibling, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source-sibling", Author: "tester"})
	require.NoError(t, err)
	destSibling, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)
	destBatchSibling, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "batch-sibling", Author: "tester"})
	require.NoError(t, err)

	sourceMeta, err := hub.DB.EnableProjectFederation(ctx, source.ID, "tester")
	require.NoError(t, err)
	destMeta, err := hub.DB.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)

	sourceEnroll, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &source.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	destEnroll, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &dest.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)

	spokeSource, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-source", source.UID)
	require.NoError(t, err)
	spokeDest, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-dest", dest.UID)
	require.NoError(t, err)

	sourceBinding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeSource.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: source.ID, HubProjectUID: source.UID,
		ReplayHorizonEventID: sourceMeta.ReplayHorizonEventID, PullCursorEventID: sourceMeta.ReplayHorizonEventID - 1, Enabled: true,
	})
	require.NoError(t, err)
	destBinding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeDest.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: dest.ID, HubProjectUID: dest.UID,
		ReplayHorizonEventID: destMeta.ReplayHorizonEventID, PullCursorEventID: destMeta.ReplayHorizonEventID - 1, Enabled: true,
	})
	require.NoError(t, err)

	sourceCreds := config.FederationCredential{HubURL: hub.URL, HubProjectID: source.ID, Token: sourceEnroll.Token}
	destCreds := config.FederationCredential{HubURL: hub.URL, HubProjectID: dest.ID, Token: destEnroll.Token}
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, sourceBinding, sourceCreds))
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, destBinding, destCreds))

	spokeMovedBefore, err := spoke.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)

	_, err = spoke.DB.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE uid IN (?,?)`, sourceSibling.UID, destSibling.UID)
	require.NoError(t, err)

	// Move on hub plus an unrelated edit in dest, creating a mixed move page.
	_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: moved.ID, FromProjectID: source.ID, ToProjectID: dest.ID, IfMatchRev: moved.Revision, Actor: "tester",
	})
	require.NoError(t, err)
	_, _, _, err = hub.DB.EditIssue(ctx, db.EditIssueParams{IssueID: destBatchSibling.ID, Title: new("batch-updated"), Actor: "tester"})
	require.NoError(t, err)

	destBinding, err = spoke.DB.FederationBindingByProject(ctx, spokeDest.ID)
	require.NoError(t, err)
	counter := &pullMaterializationCounter{Store: spoke.DB}
	require.NoError(t, SyncFederationOnce(ctx, counter, destBinding, destCreds))
	require.Zero(t, counter.fullFolds, "pulled move page must use scoped materialization rather than MaterializeFederatedProject")

	spokeMovedAfter, err := spoke.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, spokeMovedBefore.ID, spokeMovedAfter.ID)
	require.Equal(t, spokeDest.ID, spokeMovedAfter.ProjectID)

	comments, err := spoke.DB.CommentsByIssue(ctx, spokeMovedAfter.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "carried note", comments[0].Body)
	hasLabel, err := spoke.DB.HasLabel(ctx, spokeMovedAfter.ID, "carried")
	require.NoError(t, err)
	require.True(t, hasLabel)

	gotBatch, err := spoke.DB.IssueByUID(ctx, destBatchSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "batch-updated", gotBatch.Title)

	gotSourceSib, err := spoke.DB.IssueByUID(ctx, sourceSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotSourceSib.Title, "move pull must leave unrelated source sibling untouched")

	gotDestSib, err := spoke.DB.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title, "move pull must leave unrelated destination sibling untouched")
}

func TestSyncFederationOnceScopedMoveBackfillForeignEnvelopeStaysScoped(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	source, err := hub.DB.CreateProject(ctx, "hub-source-unjoined")
	require.NoError(t, err)
	dest, err := hub.DB.CreateProject(ctx, "hub-dest-joined")
	require.NoError(t, err)

	moved, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "foreign-born", Author: "tester"})
	require.NoError(t, err)
	_, _, err = hub.DB.CreateComment(ctx, db.CreateCommentParams{IssueID: moved.ID, Author: "tester", Body: "source discussion"})
	require.NoError(t, err)
	destSibling, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: dest.ID, Title: "dest-sibling", Author: "tester"})
	require.NoError(t, err)

	_, err = hub.DB.EnableProjectFederation(ctx, source.ID, "tester")
	require.NoError(t, err)
	destMeta, err := hub.DB.EnableProjectFederation(ctx, dest.ID, "tester")
	require.NoError(t, err)
	destEnroll, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &dest.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	spokeDest, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-dest-only", dest.UID)
	require.NoError(t, err)
	destBinding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeDest.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: dest.ID, HubProjectUID: dest.UID,
		ReplayHorizonEventID: destMeta.ReplayHorizonEventID, PullCursorEventID: destMeta.ReplayHorizonEventID - 1, Enabled: true,
	})
	require.NoError(t, err)
	destCreds := config.FederationCredential{HubURL: hub.URL, HubProjectID: dest.ID, Token: destEnroll.Token}
	require.NoError(t, SyncFederationOnce(ctx, spoke.DB, destBinding, destCreds))

	_, err = spoke.DB.ExecContext(ctx, `UPDATE issues SET title='untouched-local' WHERE uid=?`, destSibling.UID)
	require.NoError(t, err)

	// Move issue from unjoined source into dest; spoke pull backfills source's
	// foreign-project envelopes alongside the move.
	_, err = hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{
		IssueID: moved.ID, FromProjectID: source.ID, ToProjectID: dest.ID, IfMatchRev: moved.Revision, Actor: "tester",
	})
	require.NoError(t, err)

	destBinding, err = spoke.DB.FederationBindingByProject(ctx, spokeDest.ID)
	require.NoError(t, err)
	counter := &pullMaterializationCounter{Store: spoke.DB}
	require.NoError(t, SyncFederationOnce(ctx, counter, destBinding, destCreds))
	require.Zero(t, counter.fullFolds, "foreign-envelope move backfill must stay scoped")

	gotMoved, err := spoke.DB.IssueByUID(ctx, moved.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, spokeDest.ID, gotMoved.ProjectID)
	require.Equal(t, "foreign-born", gotMoved.Title)
	comments, err := spoke.DB.CommentsByIssue(ctx, gotMoved.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "source discussion", comments[0].Body)

	gotDestSib, err := spoke.DB.IssueByUID(ctx, destSibling.UID, db.IncludeDeletedYes)
	require.NoError(t, err)
	require.Equal(t, "untouched-local", gotDestSib.Title)
}

// The exported push phase needs push authority only. In particular, it cannot
// accidentally start the runner's pull phase after acknowledging local parents.
func TestPushDirectSpokeWithPushOnlyEnrollment(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	project := createFederatedHubForPush(t, hub)
	enrollment, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{Token: "push-only-token", SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &project.ID, Capabilities: "push", Actor: "tester"})
	require.NoError(t, err)
	replica, err := spoke.DB.CreateProjectWithUID(ctx, "spoke-project", project.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replica.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: project.ID, HubProjectUID: project.UID, PushEnabled: true, Enabled: true, Actor: "tester", ReplayHorizonEventID: 1})
	require.NoError(t, err)
	parent, event, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replica.ID, Title: "Local parent", Author: "tester"})
	require.NoError(t, err)
	client, err := NewClient(ctx, hub.URL, enrollment.Token, clientpkg.Opts{})
	require.NoError(t, err)
	var polls atomic.Int32
	transport := client.client.Transport
	client.client.Transport = pushOnlyTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/federation/events") {
			polls.Add(1)
		}
		return transport.RoundTrip(request)
	})
	release, err := federationcoord.BeginSync(ctx, federationcoord.Key(spoke.DB.InstanceUID(), replica.ID), spoke.DB, replica.ID)
	require.NoError(t, err)
	defer release()
	require.NoError(t, PushDirectSpoke(ctx, spoke.DB, binding, project.ID, client))
	// Replaying the original binding re-submits the already acknowledged batch.
	require.NoError(t, PushDirectSpoke(ctx, spoke.DB, binding, project.ID, client))
	require.Zero(t, polls.Load())
	mirrored, err := hub.DB.IssueByUID(ctx, parent.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, parent.Title, mirrored.Title)
	require.NoError(t, spoke.DB.AdvanceFederationPushCursor(ctx, replica.ID, event.ID-1))
	current, err := spoke.DB.FederationBindingByProject(ctx, replica.ID)
	require.NoError(t, err)
	require.Equal(t, event.ID, current.PushCursorEventID)
	events, err := hub.DB.EventsAfter(ctx, db.EventsAfterParams{ProjectID: project.ID, IssueUID: parent.UID, Types: []string{"issue.created"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
}

type pushOnlyTestTransport func(*http.Request) (*http.Response, error)

func (f pushOnlyTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSyncFederationOnceMoveUsesEnvelopeProject(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	projects := make([]db.Project, 2)
	replicas := make([]db.Project, 2)
	for i, name := range []string{"source-project", "destination-project"} {
		var err error
		projects[i], err = hub.DB.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = hub.DB.EnableProjectFederation(ctx, projects[i].ID, "worker")
		require.NoError(t, err)
		replicas[i], err = spoke.DB.CreateProjectWithUID(ctx, name, projects[i].UID)
		require.NoError(t, err)
		_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replicas[i].ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: projects[i].ID, HubProjectUID: projects[i].UID, Enabled: true, PushEnabled: true, Actor: "worker"})
		require.NoError(t, err)
	}
	issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "moving", Author: "worker"})
	require.NoError(t, err)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{Token: "move-pull-token", SpokeInstanceUID: spoke.DB.InstanceUID(), Capabilities: "pull,push", Actor: "worker"})
	require.NoError(t, err)
	sync := func(i int, onEvents func(int64, []db.Event)) {
		t.Helper()
		binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[i].ID)
		require.NoError(t, err)
		require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[i].ID, Token: created.Token}, clientpkg.Opts{}, onEvents, newMoveCredentialStore()))
	}
	sync(0, nil)
	sync(1, nil)
	move, err := hub.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: projects[0].ID, ToProjectID: projects[1].ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	seen := false
	sync(0, func(project int64, events []db.Event) {
		for _, e := range events {
			if e.Type == "issue.moved" {
				seen = true
				require.Equal(t, replicas[1].ID, project)
				require.Equal(t, replicas[1].ID, e.ProjectID)
			}
		}
	})
	require.True(t, seen)
	binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[0].ID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, binding.PullCursorEventID, move.Events[0].ID)
	sync(0, nil)
	sync(1, nil)
	moved, err := spoke.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: replicas[1].ID, ToProjectID: replicas[0].ID, IfMatchRev: moved.Revision, Actor: "worker"})
	require.NoError(t, err)
	sync(0, nil)
	// The former destination receives a hash-identical local echo whose event
	// row belongs to the new destination.
	sync(1, func(project int64, events []db.Event) {
		for _, e := range events {
			if e.Type == "issue.moved" {
				require.Equal(t, replicas[0].ID, project)
				require.NotEqual(t, spoke.DB.InstanceUID(), e.OriginInstanceUID, "an acknowledged local move must not be published a second time")
			}
		}
	})
}

func TestSyncFederationOnceRetriesMoveAfterSourceCreation(t *testing.T) {
	ctx := t.Context()
	hub, spoke := testenv.New(t), testenv.New(t)
	projects, replicas := make([]db.Project, 2), make([]db.Project, 2)
	creds := make([]config.FederationCredential, 2)
	credentials := newMoveCredentialStore()
	for i, name := range []string{"creation-source", "creation-destination"} {
		var err error
		projects[i], err = hub.DB.CreateProject(ctx, name)
		require.NoError(t, err)
		_, err = hub.DB.EnableProjectFederation(ctx, projects[i].ID, "worker")
		require.NoError(t, err)
		replicas[i], err = spoke.DB.CreateProjectWithUID(ctx, name, projects[i].UID)
		require.NoError(t, err)
		_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replicas[i].ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: projects[i].ID, HubProjectUID: projects[i].UID, Enabled: true, PushEnabled: true, Actor: "worker"})
		require.NoError(t, err)
		grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{Token: name + "-token", SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &projects[i].ID, Capabilities: "push,pull", Actor: "worker"})
		require.NoError(t, err)
		creds[i] = config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[i].ID, Token: grant.Token}
		require.NoError(t, credentials.StoreFederationCredential(ctx, projects[i].UID, creds[i]))
	}
	issue, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replicas[0].ID, Title: "created before first push", Author: "worker"})
	require.NoError(t, err)
	_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: replicas[0].ID, ToProjectID: replicas[1].ID, IfMatchRev: issue.Revision, Actor: "worker"})
	require.NoError(t, err)
	syncProject := func(i int) error {
		binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[i].ID)
		if err != nil {
			return err
		}
		return SyncFederationOnce(ctx, spoke.DB, binding, creds[i], credentials)
	}
	err = syncProject(1)
	var status *HubStatusError
	require.ErrorAs(t, err, &status)
	require.Equal(t, http.StatusNotFound, status.StatusCode)
	_, err = spoke.DB.ActiveFederationQuarantine(ctx, replicas[1].ID, db.FederationQuarantineDirectionPush)
	require.ErrorIs(t, err, db.ErrNotFound, "missing source creation must not poison the push")
	binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[1].ID)
	require.NoError(t, err)
	require.True(t, binding.Enabled)
	require.NoError(t, syncProject(0))
	require.NoError(t, syncProject(1), "the next ordinary sync must retry without credential or quarantine intervention")
	got, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, projects[1].ID, got.ProjectID)
}

func TestSyncFederationMoveProofRejectsOtherOrigin(t *testing.T) {
	for _, kind := range []string{"binding", "credential"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			hub, spoke := testenv.New(t), testenv.New(t)
			var otherRequests atomic.Int32
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				otherRequests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(other.Close)
			projects, replicas := make([]db.Project, 2), make([]db.Project, 2)
			for i, name := range []string{"proof-source", "proof-destination"} {
				var err error
				projects[i], err = hub.DB.CreateProject(ctx, name)
				require.NoError(t, err)
				_, err = hub.DB.EnableProjectFederation(ctx, projects[i].ID, "worker")
				require.NoError(t, err)
				replicas[i], err = spoke.DB.CreateProjectWithUID(ctx, name, projects[i].UID)
				require.NoError(t, err)
				_, err = spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: replicas[i].ID, Role: db.FederationRoleSpoke, HubURL: hub.URL, HubProjectID: projects[i].ID, HubProjectUID: projects[i].UID, Enabled: true, PushEnabled: true, Actor: "worker"})
				require.NoError(t, err)
			}
			issue, _, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projects[0].ID, Title: "origin-bound move", Author: "worker"})
			require.NoError(t, err)
			local, _, err := spoke.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: replicas[0].ID, UID: issue.UID, Title: issue.Title, Author: "worker"})
			require.NoError(t, err)
			_, err = spoke.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: local.ID, FromProjectID: replicas[0].ID, ToProjectID: replicas[1].ID, IfMatchRev: local.Revision, Actor: "worker"})
			require.NoError(t, err)
			grant, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{Token: "origin-proof-destination-token", SpokeInstanceUID: spoke.DB.InstanceUID(), Capabilities: "push,pull", Actor: "worker"})
			require.NoError(t, err)
			credentials := newMoveCredentialStore()
			require.NoError(t, credentials.StoreFederationCredential(ctx, projects[1].UID, config.FederationCredential{HubURL: hub.URL, HubProjectID: projects[1].ID, Token: grant.Token, Actor: "worker"}))
			require.NoError(t, credentials.StoreFederationCredential(ctx, projects[0].UID, config.FederationCredential{HubURL: other.URL, HubProjectID: projects[0].ID, Token: "other-origin-source-token", Actor: "worker"}))
			if kind == "binding" {
				binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[0].ID)
				require.NoError(t, err)
				binding.HubURL = other.URL
				_, err = spoke.DB.UpsertFederationBinding(ctx, binding)
				require.NoError(t, err)
			}
			binding, err := spoke.DB.FederationBindingByProject(ctx, replicas[1].ID)
			require.NoError(t, err)
			runner := Runner{DB: spoke.DB}
			_, _, _, err = runner.runSpoke(ctx, activeSpokeBinding{project: replicas[1], binding: binding}, credentials, nil, nil)
			require.Error(t, err, "a pending move must not cross an altered source credential origin")
			var status *HubStatusError
			require.False(t, errors.As(err, &status), "reject the target mismatch locally before sending source proof")
			got, err := hub.DB.IssueByUID(ctx, issue.UID, db.IncludeDeletedNo)
			require.NoError(t, err)
			require.Equal(t, projects[0].ID, got.ProjectID)
			require.Zero(t, otherRequests.Load())
		})
	}
}

// moveCredentialStore keeps source proofs isolated from host credentials.
type moveCredentialStore map[string]config.FederationCredential

func newMoveCredentialStore() moveCredentialStore { return make(moveCredentialStore) }
func (s moveCredentialStore) FederationCredential(_ context.Context, projectUID string) (config.FederationCredential, bool, error) {
	credential, ok := s[projectUID]
	return credential, ok, nil
}
func (s moveCredentialStore) StoreFederationCredential(_ context.Context, projectUID string, credential config.FederationCredential) error {
	s[projectUID] = credential
	return nil
}
func (s moveCredentialStore) DeleteFederationCredential(_ context.Context, projectUID string) error {
	delete(s, projectUID)
	return nil
}

func TestFederationMoveSourceProofPreservesPlaintextPolicy(t *testing.T) {
	for _, test := range []struct {
		name                          string
		bindingAllow, credentialAllow bool
		wantError                     bool
	}{
		{"source opt-in missing", false, false, true},
		{"source credential opt-in", false, true, false},
		{"source binding opt-in", true, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			env := testenv.New(t)
			source, err := env.DB.CreateProject(ctx, "plaintext-source")
			require.NoError(t, err)
			destination, err := env.DB.CreateProject(ctx, "plaintext-destination")
			require.NoError(t, err)
			var destinationBinding db.FederationBinding
			for _, project := range []db.Project{source, destination} {
				allow := true
				if project.ID == source.ID {
					allow = test.bindingAllow
				}
				binding, err := env.DB.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://daemon.example", HubProjectID: project.ID, HubProjectUID: project.UID, Actor: "worker", Enabled: true, PushEnabled: true, AllowInsecure: allow})
				require.NoError(t, err)
				if project.ID == destination.ID {
					destinationBinding = binding
				}
			}
			issue, _, err := env.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: source.ID, Title: "source policy", Author: "worker"})
			require.NoError(t, err)
			move, err := env.DB.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID, ToProjectID: destination.ID, IfMatchRev: issue.Revision, Actor: "worker"})
			require.NoError(t, err)
			credentials := newMoveCredentialStore()
			require.NoError(t, credentials.StoreFederationCredential(ctx, source.UID, config.FederationCredential{HubURL: "http://daemon.example", HubProjectID: source.ID, Actor: "worker", Token: "source-plaintext-proof", AllowInsecure: test.credentialAllow}))
			tokens, err := federationMoveSourceTokens(ctx, env.DB, credentials, destinationBinding, destinationBinding.HubURL, move.Events, clientpkg.Opts{AllowInsecure: true})
			if test.wantError {
				require.Error(t, err)
				require.Empty(t, tokens)
			} else {
				require.NoError(t, err)
				require.Equal(t, "source-plaintext-proof", tokens[source.UID])
			}
		})
	}
}

// A pull commits remote events before it applies them, and an MCP Events
// worker on any daemon sharing the store may have matched them in between.
// Applying them records where that worker must match again, in the same
// transaction, so the record survives a crash and reaches every daemon.
func TestSyncFederationApplyRecordsAnMCPEventsRematch(t *testing.T) {
	ctx := t.Context()
	hub := testenv.New(t)
	spoke := testenv.New(t)
	hubProject, err := hub.DB.CreateProject(ctx, "hub")
	require.NoError(t, err)
	_, hubEvent, err := hub.DB.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "from hub", Author: "tester"})
	require.NoError(t, err)
	var meta api.ProjectFederationBody
	postJSON(t, hub.URL, "/api/v1/projects/"+strconv.FormatInt(hubProject.ID, 10)+"/federation/enable",
		map[string]any{"actor": "tester"}, &meta)
	created, err := hub.DB.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		Token: "pull-token", SpokeInstanceUID: spoke.DB.InstanceUID(), ProjectID: &hubProject.ID, Capabilities: "pull", Actor: "tester",
	})
	require.NoError(t, err)
	spokeProject, err := spoke.DB.CreateProjectWithUID(ctx, "hub", hubProject.UID)
	require.NoError(t, err)
	binding, err := spoke.DB.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: spokeProject.ID, Role: db.FederationRoleSpoke, HubURL: hub.URL,
		HubProjectID: hubProject.ID, HubProjectUID: hubProject.UID, ReplayHorizonEventID: 1, Enabled: true,
	})
	require.NoError(t, err)
	_, _, _, ok, err := spoke.DB.MCPEventsRematch(ctx)
	require.NoError(t, err)
	require.False(t, ok)

	var pulled []db.Event
	require.NoError(t, SyncFederationOnceWithPulledEvents(ctx, spoke.DB, binding, config.FederationCredential{
		HubURL: hub.URL, HubProjectID: hubProject.ID, Token: created.Token,
	}, clientpkg.Opts{}, func(_ int64, events []db.Event) { pulled = append(pulled, events...) }))

	var local int64
	for _, event := range pulled {
		if event.UID == hubEvent.UID {
			local = event.ID
		}
	}
	require.Positive(t, local, "the hub's issue creation was pulled")
	from, through, _, ok, err := spoke.DB.MCPEventsRematch(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.LessOrEqual(t, from, local, "the record covers the applied event")
	assert.GreaterOrEqual(t, through, local, "the record covers the applied event")
}
