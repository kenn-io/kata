package tickticksync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
)

func openPublishTickTick(t *testing.T, c *Client) issuesync.PublishSession {
	t.Helper()
	cfg := Config{ProjectID: "project-1"}
	raw, err := EncodeConfig(cfg)
	require.NoError(t, err)
	s, err := NewAdapter(nil, c).OpenPublish(t.Context(), db.IssueSyncBinding{Provider: "ticktick", SourceKey: cfg.SourceKey(), RemoteID: cfg.RemoteID(), Config: raw})
	require.NoError(t, err)
	return s
}
func TestPublishTickTickContentAndRecovery(t *testing.T) {
	for _, body := range []string{"", "**世界**\nBody"} {
		t.Run(body, func(t *testing.T) {
			creates, admissions := 0, 0
			c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
				require.Equal(t, "api.ticktick.com", r.URL.Host)
				require.Equal(t, "Bearer example-secret", r.Header.Get("Authorization"))
				switch r.URL.Path {
				case "/open/v1/project/project-1":
					return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
				case "/open/v1/task":
					require.Equal(t, http.MethodPost, r.Method)
					creates++
					require.Equal(t, 1, admissions)
					var payload map[string]any
					require.NoError(t, json.UnmarshalRead(r.Body, &payload))
					require.Equal(t, map[string]any{"title": "Native 🐟", "projectId": "project-1", "content": body}, payload)
					return reply(200, `{"id":"task-1","projectId":"project-1","status":0,"kind":"TEXT"}`), nil
				case "/open/v1/project/project-1/task/task-1":
					return reply(200, `{"id":"task-1","projectId":"project-1","status":0,"kind":"TEXT"}`), nil
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					return reply(404, `{}`), nil
				}
			})
			s := openPublishTickTick(t, c)
			remote, err := s.Create(t.Context(), db.Issue{Title: "Native 🐟", Body: body, Status: "open"}, func(context.Context) error { admissions++; return nil })
			require.NoError(t, err)
			require.Equal(t, "task:task-1", remote.ExternalID)
			require.Equal(t, "open", remote.Status)
			require.Nil(t, remote.SourceUpdatedAt)
			require.True(t, remote.ObservationOnly, "TickTick has no modification clock to date the content")
			require.False(t, remote.Version.IsZero())
			restored, err := s.ReadCreated(t.Context(), remote)
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, restored.ExternalID)
			adopted, err := s.ReadCreated(t.Context(), db.IssuePublicationRemote{ExternalID: "task-1"})
			require.NoError(t, err)
			require.Equal(t, remote.ExternalID, adopted.ExternalID)
			require.Equal(t, 1, creates)
		})
	}
}
func TestPublishTickTickOneSendAndProjectPolicy(t *testing.T) {
	for _, scenario := range []string{"NOTE", "comment", "wrong_project", "drop", "400", "409", "503", "empty", "malformed", "redirect", "closed_task", "incomplete", "admission", "oversize"} {
		t.Run(scenario, func(t *testing.T) {
			creates := 0
			c, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/open/v1/project/project-1" {
					project := Project{ID: "project-1", Kind: "TASK", Permission: "write"}
					switch scenario {
					case "NOTE":
						project.Kind = "NOTE"
					case "comment":
						project.Permission = scenario
					}
					raw, err := json.Marshal(project)
					require.NoError(t, err)
					return reply(200, string(raw)), nil
				}
				require.Equal(t, "/open/v1/task", r.URL.Path)
				creates++
				switch scenario {
				case "drop":
					return nil, errors.New("lost response")
				case "400", "409", "503":
					status, err := strconv.Atoi(scenario)
					require.NoError(t, err)
					return reply(status, "secret body"), nil
				case "empty":
					return reply(201, ""), nil
				case "malformed":
					return reply(200, `{"id":`), nil
				case "redirect":
					res := reply(307, "")
					res.Header.Set("Location", "https://untrusted.example")
					return res, nil
				}
				task := Task{ID: "task-1", ProjectID: "project-1", Status: new(0), Kind: "TEXT"}
				switch scenario {
				case "wrong_project":
					task.ProjectID = "other-project"
				case "closed_task":
					task.Status = new(2)
				case "incomplete":
					task.Status = nil
				}
				raw, err := json.Marshal(task)
				require.NoError(t, err)
				return reply(200, string(raw)), nil
			})
			s := openPublishTickTick(t, c)
			issue := db.Issue{Title: "Native", Status: "open"}
			if scenario == "oversize" {
				issue.Body = strings.Repeat("x", (1<<20)+1)
			}
			remote, err := s.Create(t.Context(), issue, func(context.Context) error {
				if scenario == "admission" {
					return errors.New("denied")
				}
				return nil
			})
			if scenario == "oversize" {
				require.Equal(t, issuesync.NewPublicationValidationError(issuesync.PublicationContentInvalid), err)
				return
			}
			if scenario == "NOTE" || scenario == "comment" {
				reason := issuesync.PublicationDestinationUnavailable
				if scenario == "comment" {
					reason = issuesync.PublicationWritePermissionRequired
				}
				require.Equal(t, issuesync.NewPublicationValidationError(reason), err)
				return
			}
			require.Error(t, err)
			_, definitive := errors.AsType[*issuesync.DefinitiveCreateError](err)
			require.Equal(t, scenario == "400", definitive, "only a proven rejection may allow another create")
			if scenario == "400" || scenario == "503" {
				require.NotContains(t, err.Error(), "secret")
			}
			if scenario == "admission" {
				require.Zero(t, creates)
			} else {
				require.Equal(t, 1, creates)
			}
			if scenario == "wrong_project" {
				require.Empty(t, remote.ExternalID)
			}
			if scenario == "incomplete" || scenario == "closed_task" {
				require.Equal(t, "task:task-1", remote.ExternalID)
			}
		})
	}
}

// The first import after a publication keeps the native title and body only
// when they changed after the content that was sent. Otherwise it applies
// TickTick's content, which carries any edit made there before that import.
// Each case reaches the attached publication by a different path.
func TestPublishTickTickFirstImportContent(t *testing.T) {
	const footer = "\n\n---\nImported from TickTick: https://ticktick.com/webapp/#p/project-1/tasks/task-1"
	for _, tc := range []struct {
		name             string
		create           string // the provider's answer to the create: "ok", "lost", or "incomplete"
		failAttach       bool   // the first attachment fails after a confirmed create
		syncWhilePending bool   // ordinary sync runs, and is refused, before recovery
		failFirstImport  bool   // the first import fails once after preparing
		editBefore       bool   // native edit before publishing
		editAfter        bool   // native edit after the create was sent
		remote           string // TickTick change before the first import: "", "text", or "checklist"
		wantNative       bool
	}{
		{name: "published, native edit, import retried", create: "ok", editAfter: true, failFirstImport: true, wantNative: true},
		{name: "response lost, native edit", create: "lost", editAfter: true, wantNative: true},
		{name: "response lost, sync refused while pending, native edit", create: "lost", syncWhilePending: true, editAfter: true, wantNative: true},
		{name: "incomplete response, native edit", create: "incomplete", editAfter: true, wantNative: true},
		{name: "response lost, both edited", create: "lost", editAfter: true, remote: "text", wantNative: true},
		{name: "response lost, remote edit", create: "lost", remote: "text"},
		{name: "response lost, remote checklist", create: "lost", remote: "checklist"},
		{name: "attachment failed, remote edit", create: "ok", failAttach: true, remote: "text"},
		// An edit made before publishing is part of what was sent. It must not
		// read as a later native edit and hide the TickTick change.
		{name: "edited before publishing, remote edit", create: "ok", editBefore: true, remote: "text"},
		{name: "nothing changed", create: "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, binding := adapterDB(t)
			issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: binding.ProjectID, Title: "Native", Body: "Published body", Author: "worker"})
			require.NoError(t, err)
			edit := func(title, body string) db.Issue {
				edited, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Body: &body, Actor: "worker"})
				require.NoError(t, err)
				return edited
			}
			if tc.editBefore {
				issue = edit("Native, revised", "Published body, revised")
			}
			now := time.Now().UTC().Truncate(time.Millisecond)
			task := Task{ID: "task-1", ProjectID: "project-1", Title: issue.Title, Content: issue.Body, Status: new(0), Kind: "TEXT"}
			creates := 0
			client, clientNow := testClient(t, func(r *http.Request) (*http.Response, error) {
				answer := task
				switch r.URL.Path {
				case "/open/v1/project/project-1":
					return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
				case "/open/v1/task":
					creates++
					if tc.create == "lost" {
						return nil, errors.New("response lost after creation")
					}
					if tc.create == "incomplete" {
						answer = Task{ID: task.ID, ProjectID: task.ProjectID, Kind: "TEXT"}
					}
				case "/open/v1/project/project-1/task/task-1":
				default:
					return reply(404, `{}`), nil
				}
				raw, err := json.Marshal(answer)
				require.NoError(t, err)
				return reply(200, string(raw)), nil
			})
			*clientNow = now
			publish := func(s db.Storage, adopt string) (issuesync.PublishResult, error) {
				publisher := issuesync.NewPublisher(issuesync.PublisherConfig{Store: s, Adapter: NewAdapter(store, client), Clock: func() time.Time { return now }})
				return publisher.Publish(ctx, issuesync.PublishRequest{ProjectID: binding.ProjectID, IssueID: issue.ID, Provider: "ticktick", Actor: "worker", Adopt: adopt})
			}
			var publishStore db.Storage = store
			if tc.failAttach {
				publishStore = &failPublicationAttachStore{Storage: store, IssuePublicationStore: store}
			}
			_, err = publish(publishStore, "")
			recovering := tc.create != "ok" || tc.failAttach
			require.Equal(t, recovering, err != nil, "publish: %v", err)

			want := issue
			if tc.editAfter {
				want = edit("Local title", "Local body")
			}
			switch tc.remote {
			case "text":
				task.Title, task.Content = "Remote title", "Remote body"
			case "checklist":
				task.Items = []ChecklistItem{{ID: "item-1", Title: "Remote step"}}
			}
			source := sourceData()
			source.data.Tasks = []Task{task}
			run := func(s db.Storage) (issuesync.RunResult, error) {
				now = now.Add(31 * time.Minute) // past any claim the last step retained
				*clientNow = now
				return NewRunner(RunnerConfig{Store: s, Fetcher: source, Clock: func() time.Time { return now }}).RunOnce(ctx, binding.ID)
			}
			if tc.syncWhilePending {
				_, err = run(store)
				require.Error(t, err, "an unresolved publication blocks content import")
			}
			if recovering {
				adopt := ""
				if tc.create == "lost" {
					adopt = "task-1"
				}
				now = now.Add(31 * time.Minute)
				recovered, err := publish(store, adopt)
				require.NoError(t, err)
				require.Equal(t, "recovered", recovered.Result)
			}
			require.Equal(t, 1, creates)

			if tc.failFirstImport {
				_, err = run(&failOnceImportStore{Store: store, failNext: true})
				require.ErrorContains(t, err, "injected final content import failure")
			}
			// The second run has nothing new and must change nothing.
			for range 2 {
				result, err := run(store)
				require.NoError(t, err)
				require.Zero(t, result.Import.Created)
				after := mappedIssue(t, store, binding, "task-1")
				require.Equal(t, issue.UID, after.UID)
				if tc.wantNative {
					require.Equal(t, want.Title, after.Title)
					require.Equal(t, want.Body, after.Body)
				} else {
					body := task.Content
					for _, item := range task.Items {
						body += "\n\n- [ ] " + item.Title
					}
					require.Equal(t, task.Title, after.Title)
					require.Equal(t, body+footer, after.Body)
				}
				checkpoint, err := DecodeCheckpoint(result.Binding.Config)
				require.NoError(t, err)
				require.Empty(t, checkpoint.Published, "the first import consumes the published revision")
				require.NotEmpty(t, checkpoint.Versions["task-1"].Hash)
			}
		})
	}
}

func TestPublishTickTickRecoversCompletionBeforeFirstImport(t *testing.T) {
	store, b := adapterDB(t)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker"})
	require.NoError(t, err)
	task := Task{ID: "task-1", ProjectID: "project-1", Title: "Native", Content: "Body", Status: new(0), Kind: "TEXT"}
	client, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/open/v1/project/project-1" {
			return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
		}
		require.Equal(t, "/open/v1/task", r.URL.Path)
		raw, err := json.Marshal(task)
		require.NoError(t, err)
		return reply(200, string(raw)), nil
	})
	_, err = issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: NewAdapter(store, client)}).Publish(t.Context(), issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: issue.ID, Provider: "ticktick", Actor: "worker"})
	require.NoError(t, err)
	mapping, err := store.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "task:task-1")
	require.NoError(t, err)
	require.Nil(t, mapping.SourceUpdatedAt, "publication must not invent a source content timestamp")
	_, _, _, err = store.CloseIssueWithEvents(t.Context(), issue.ID, "done", "worker", "", nil)
	require.NoError(t, err)

	task.Title, task.Content, task.Status = "Finished remote task", "Final remote content", new(2)
	task.CompletedTime = "2026-10-01T09:00:00.000+0000"
	source := sourceData()
	source.data.Tasks = nil // TickTick's collection excludes completed tasks.
	source.missing[task.ID] = task
	now := time.Now().UTC().Add(time.Minute)
	runner := NewRunner(RunnerConfig{Store: store, Fetcher: source, Clock: func() time.Time { return now }})
	result, err := runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Zero(t, result.Import.Created)
	completed := mappedIssue(t, store, b, task.ID)
	require.Equal(t, task.Title, completed.Title)
	require.Contains(t, completed.Body, task.Content)
	require.Equal(t, issue.UID, completed.UID)
	require.Equal(t, []string{task.ID}, source.reads, "the first import must read a completed publication even when the native issue is closed")
	mapping, err = store.ImportMappingBySource(t.Context(), b.ProjectID, b.SourceKey, "issue", "task:task-1")
	require.NoError(t, err)
	require.NotNil(t, mapping.SourceUpdatedAt)
	require.True(t, mapping.SourceUpdatedAt.Equal(now.Truncate(time.Millisecond)), "content is dated by the ordinary recovery observation")

	source.reads = nil
	now = now.Add(time.Minute)
	_, err = runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Empty(t, source.reads, "a recorded completion must leave the bounded recovery window")
	task.Status, task.CompletedTime = new(0), ""
	source.data.Tasks = []Task{task}
	now = now.Add(time.Minute)
	result, err = runner.RunOnce(t.Context(), b.ID)
	require.NoError(t, err)
	require.Zero(t, result.Import.Created)
	reopened := mappedIssue(t, store, b, task.ID)
	require.Equal(t, issue.UID, reopened.UID)
	require.Equal(t, "open", reopened.Status, "TickTick's reopen must follow the recorded completion")
}

// Contract: a title or body edited in Kata after publishing stays through a
// TickTick completion and reopen whose content never changed. The completion
// arrives as a status-only import, and sync then stops tracking the closed
// task, so the reopened task must still find the version it was imported at.
func TestPublishTickTickKeepsEditedTextAcrossCompletionAndReopen(t *testing.T) {
	ctx := t.Context()
	store, b := adapterDB(t)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.ProjectID, Title: "Native", Body: "Body", Author: "worker"})
	require.NoError(t, err)
	task := Task{ID: "task-1", ProjectID: "project-1", Title: "Native", Content: "Body", Status: new(0), Kind: "TEXT"}
	client, _ := testClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/open/v1/project/project-1" {
			return reply(200, `{"id":"project-1","kind":"TASK","permission":"write"}`), nil
		}
		raw, err := json.Marshal(task)
		require.NoError(t, err)
		return reply(200, string(raw)), nil
	})
	_, err = issuesync.NewPublisher(issuesync.PublisherConfig{Store: store, Adapter: NewAdapter(store, client)}).Publish(ctx, issuesync.PublishRequest{ProjectID: b.ProjectID, IssueID: issue.ID, Provider: "ticktick", Actor: "worker"})
	require.NoError(t, err)
	edited, _, _, err := store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Title: new("Local title"), Body: new("Local body"), Actor: "worker"})
	require.NoError(t, err)

	source := sourceData()
	now := time.Now().UTC()
	sync := func() (db.Issue, Checkpoint) {
		now = now.Add(time.Minute)
		result, err := NewRunner(RunnerConfig{Store: store, Fetcher: source, Clock: func() time.Time { return now }}).RunOnce(ctx, b.ID)
		require.NoError(t, err)
		require.Zero(t, result.Import.Created)
		checkpoint, err := DecodeCheckpoint(result.Binding.Config)
		require.NoError(t, err)
		return mappedIssue(t, store, b, task.ID), checkpoint
	}
	task.Status, task.CompletedTime = new(2), "2026-10-01T09:00:00.000+0000"
	source.data.Tasks = nil // TickTick's collection excludes completed tasks.
	source.missing[task.ID] = task
	completed, _ := sync()
	require.Equal(t, "closed", completed.Status)
	_, checkpoint := sync()
	require.NotContains(t, checkpoint.Versions, task.ID, "sync stops tracking a task once both sides are closed")

	task.Status, task.CompletedTime = new(0), ""
	source.data.Tasks = []Task{task}
	reopened, _ := sync()
	require.Equal(t, "open", reopened.Status)
	require.Equal(t, edited.Title, reopened.Title, "the unchanged task must not replace the edited title")
	require.Equal(t, edited.Body, reopened.Body)
}

type failPublicationAttachStore struct {
	db.Storage
	db.IssuePublicationStore
}

func (s *failPublicationAttachStore) AttachIssuePublication(context.Context, db.IssuePublicationAttach) (db.ImportMapping, []db.Event, error) {
	return db.ImportMapping{}, nil, errors.New("injected attachment failure")
}
