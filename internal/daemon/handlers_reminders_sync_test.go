package daemon_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/issuesync"
	"go.kenn.io/kata/internal/reminderssync"
)

type remindersLifecycleFetcher struct {
	list         reminderssync.List
	lists        []reminderssync.List
	items        []reminderssync.Reminder
	calls        atomic.Int32
	authCalls    atomic.Int32
	err          error
	authorizeErr error
}

func (f *remindersLifecycleFetcher) ForRun(context.Context, reminderssync.Config) (reminderssync.Session, error) {
	f.calls.Add(1)
	if f.err != nil {
		return nil, f.err
	}
	return f, nil
}

func (f *remindersLifecycleFetcher) AuthorizeAndLists(context.Context) ([]reminderssync.List, error) {
	f.authCalls.Add(1)
	if f.authorizeErr != nil {
		return nil, f.authorizeErr
	}
	if f.lists != nil {
		return f.lists, nil
	}
	return []reminderssync.List{f.list}, nil
}

func (f *remindersLifecycleFetcher) Lists(context.Context) ([]reminderssync.List, error) {
	return []reminderssync.List{f.list}, nil
}

func (f *remindersLifecycleFetcher) List(context.Context, string) (reminderssync.List, error) {
	return f.list, nil
}

func (f *remindersLifecycleFetcher) Snapshot(context.Context, string) (reminderssync.Snapshot, error) {
	return reminderssync.Snapshot{List: f.list, Reminders: f.items, Complete: true}, nil
}

func (f *remindersLifecycleFetcher) Reminder(context.Context, string, string) (reminderssync.Reminder, error) {
	return f.items[0], nil
}

func TestRemindersSyncEnableAndOnceUseAllowedOpaqueList(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-project")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{
		list:  reminderssync.List{ID: "list/opaque", Name: "Work"},
		items: []reminderssync.Reminder{{ID: "reminder/opaque", ListID: "list/opaque", Title: "Task"}},
	}
	server := startTestServer(t, daemon.ServerConfig{
		DB:                   d.db,
		StartedAt:            d.now,
		RemindersSyncFetcher: f,
		RemindersSyncConfig:  config.RemindersSyncConfig{AllowedListIDs: []string{"list/opaque"}},
		RemindersSyncWake:    func() {},
	})

	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_id": "list/opaque"},
	})
	require.Equal(t, 200, response.StatusCode, string(raw))
	response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "once"), map[string]any{})
	require.Equal(t, 200, response.StatusCode, string(raw))
	require.GreaterOrEqual(t, f.calls.Load(), int32(2))

	binding, err := d.db.IssueSyncBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.Equal(t, "apple-reminders:list/opaque", binding.SourceKey)
}

func TestRemindersSyncRevokedAllowlistBlocksSavedBinding(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-revocation")
	require.NoError(t, err)
	allowed := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: "Work"}, items: []reminderssync.Reminder{{ID: "r1", ListID: "list-1", Title: "Task"}}}
	first := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: allowed,
		RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, first, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{"config": map[string]any{"list_id": "list-1"}})
	require.Equal(t, 200, response.StatusCode, string(raw))
	first.Close()

	revoked := &remindersLifecycleFetcher{list: allowed.list, items: allowed.items}
	second := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: revoked,
		RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{}},
	})
	response, raw = postJSON(t, second, issueSyncEndpoint(project.ID, "apple-reminders", "once"), map[string]any{})
	require.Equal(t, 403, response.StatusCode, string(raw))
	require.Contains(t, string(raw), "not allowed by the daemon")
	require.Zero(t, revoked.calls.Load(), "revoked saved binding must not open a session")
}

func TestRemindersSyncOnceReservesForbiddenForExplicitPermission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "permission denied", err: &issuesync.StatusError{Message: "Reminders access was denied by macOS", HTTPStatus: http.StatusForbidden, Blocked: true}, wantStatus: 403},
		{name: "provider unavailable", err: &issuesync.StatusError{Message: "Reminders provider is unavailable", Blocked: true}, wantStatus: 500},
		{name: "provider timeout", err: &issuesync.StatusError{Message: "Reminders provider timed out", Blocked: true}, wantStatus: 500},
		{name: "partial response", err: &issuesync.StatusError{Message: "Reminders provider returned an incomplete result", Blocked: true}, wantStatus: 500},
		{name: "malformed response", err: &issuesync.StatusError{Message: "invalid Reminders provider response", Blocked: true}, wantStatus: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			project, err := d.db.CreateProject(t.Context(), "reminders-errors")
			require.NoError(t, err)
			raw, err := reminderssync.EncodeConfig(reminderssync.Config{ListID: "list-1"})
			require.NoError(t, err)
			_, err = d.db.UpsertIssueSyncBinding(t.Context(), db.UpsertIssueSyncBindingParams{
				ProjectID: project.ID, Provider: "apple-reminders", SourceKey: "apple-reminders:list-1", RemoteID: "list-1",
				Config: raw, DisplayName: "Work", IntervalSeconds: 300,
			})
			require.NoError(t, err)
			fetcher := &remindersLifecycleFetcher{
				list: reminderssync.List{ID: "list-1", Name: "Work"}, err: tc.err,
			}
			server := startTestServer(t, daemon.ServerConfig{
				DB: d.db, StartedAt: d.now, RemindersSyncFetcher: fetcher,
				RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{"list-1"}},
			})
			response, body := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "once"), map[string]any{})
			require.Equal(t, tc.wantStatus, response.StatusCode, string(body))
		})
	}
}

func TestRemindersSyncRejectsTwoSelectors(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-selectors")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: "Work"}}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_id": "list-1", "list_name": "Work"},
	})
	require.Equal(t, 400, response.StatusCode, string(raw))
	for _, key := range []string{"list_id", "list_name"} {
		response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
			"config": map[string]any{key: " \t"},
		})
		require.Equal(t, 400, response.StatusCode, string(raw))
	}
	require.Zero(t, f.calls.Load(), "blank selectors must fail before native access")
}

func TestRemindersSyncListNameIsExact(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-exact-name")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list-1", Name: " Work "}}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{"list-1"}},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": " Work "},
	})
	require.Equal(t, 200, response.StatusCode, string(raw))
	response, raw = postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, 400, response.StatusCode, string(raw))
}

func TestRemindersSyncEnableUsesExactDiscoveredList(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-discovered")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{
		list:  reminderssync.List{ID: "list/work", Name: "Work", CanWrite: true},
		lists: []reminderssync.List{{ID: "list/work", Name: "Work", CanWrite: true}},
	}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, 200, response.StatusCode, string(raw))
	require.Equal(t, int32(1), f.authCalls.Load(), "setup authorizes and discovers once")
	require.Equal(t, int32(1), f.calls.Load(), "the resolved opaque ID is used for the session")
	binding, err := d.db.IssueSyncBindingByProject(t.Context(), project.ID)
	require.NoError(t, err)
	require.Equal(t, "apple-reminders:list/work", binding.SourceKey)
}

func TestRemindersSyncEnableRejectsAmbiguousOrMissingSelector(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]any
		lists  []reminderssync.List
	}{
		{name: "ambiguous", config: map[string]any{"list_name": "Work"}, lists: []reminderssync.List{
			{ID: "list/one", Name: "Work"}, {ID: "list/two", Name: "Work"},
		}},
		{name: "missing selector", config: map[string]any{}, lists: []reminderssync.List{{ID: "list/work", Name: "Work"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := openTestDB(t)
			project, err := d.db.CreateProject(t.Context(), "reminders-discovered-"+tc.name)
			require.NoError(t, err)
			f := &remindersLifecycleFetcher{list: tc.lists[0], lists: tc.lists}
			server := startTestServer(t, daemon.ServerConfig{
				DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
				RemindersSyncConfig: config.RemindersSyncConfig{},
			})
			response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{"config": tc.config})
			require.Equal(t, 400, response.StatusCode, string(raw))
			if tc.name == "missing selector" {
				require.Zero(t, f.authCalls.Load(), "missing first selector must not authorize or prompt")
			} else {
				require.Equal(t, int32(1), f.authCalls.Load())
				require.Zero(t, f.calls.Load(), "ambiguous discovery must not open a selected list")
			}
		})
	}
}

func TestRemindersSyncEnableRejectsEmptyAllowlistBeforeAuthorization(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-empty-allowlist")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list/work", Name: "Work"}}
	server := startTestServer(t, daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{AllowedListIDs: []string{}},
	})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, http.StatusBadRequest, response.StatusCode, string(raw))
	require.Contains(t, string(raw), "access is disabled")
	require.Zero(t, f.authCalls.Load(), "an explicit empty allowlist must not request Reminders access")
	require.Zero(t, f.calls.Load(), "an explicit empty allowlist must not open a session")
}

func TestRemindersSyncEnableReportsNativeBuildRequirement(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-native-required")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{
		list:         reminderssync.List{ID: "list/work", Name: "Work"},
		authorizeErr: &issuesync.StatusError{Message: "Reminders requires a macOS build of Kata with EventKit enabled.", HTTPStatus: http.StatusNotImplemented, Blocked: true},
	}
	server := startTestServer(t, daemon.ServerConfig{DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, http.StatusNotImplemented, response.StatusCode, string(raw))
	require.Contains(t, string(raw), "Reminders requires a macOS build of Kata with EventKit enabled.")
	require.Equal(t, int32(1), f.authCalls.Load())
}

func TestRemindersSyncEnableSanitizesNativeFailure(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-native-failure")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{
		list:         reminderssync.List{ID: "list/work", Name: "Work"},
		authorizeErr: &issuesync.StatusError{Message: "native diagnostics contain private details", Blocked: true},
	}
	server := startTestServer(t, daemon.ServerConfig{DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f})
	response, raw := postJSON(t, server, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), map[string]any{
		"config": map[string]any{"list_name": "Work"},
	})
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, string(raw))
	require.Contains(t, string(raw), "Reminders is currently unavailable; retry shortly.")
	require.NotContains(t, string(raw), "native diagnostics contain private details")
	require.Equal(t, int32(1), f.authCalls.Load())
}

func TestRemindersSyncEnableRejectsNonlocalBeforeAuthorization(t *testing.T) {
	d := openTestDB(t)
	project, err := d.db.CreateProject(t.Context(), "reminders-discovered-nonlocal")
	require.NoError(t, err)
	f := &remindersLifecycleFetcher{list: reminderssync.List{ID: "list/work", Name: "Work"}}
	server := daemon.NewServer(daemon.ServerConfig{
		DB: d.db, StartedAt: d.now, RemindersSyncFetcher: f,
		RemindersSyncConfig: config.RemindersSyncConfig{},
	})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, issueSyncEndpoint(project.ID, "apple-reminders", "enable"), strings.NewReader(`{"config":{"list_name":"Work"}}`))
	request.RemoteAddr = "192.0.2.10:1234"
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	require.Zero(t, f.authCalls.Load(), "nonlocal setup must fail before authorization")
	require.Zero(t, f.calls.Load(), "nonlocal setup must fail before opening a session")
}
