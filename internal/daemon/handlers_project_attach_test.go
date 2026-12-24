package daemon_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
)

func TestAttachProjectAliasRefusalNamesOwnerThenReassignPublishes(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		const identity = "local:///example-workspace"
		_, err := store.AttachAlias(t.Context(), f.private.ID, identity, "local")
		require.NoError(t, err)
		route := fmt.Sprintf("/api/v1/projects/%d/aliases", f.public.ID)
		body := map[string]any{"identity": identity, "kind": "local", "actor": "member"}

		status, _, raw := f.request(t, http.MethodPost, route, "member", body, nil)
		refusal := assertAPIError(t, status, raw, http.StatusConflict, "project_alias_conflict")
		assert.Contains(t, refusal.Error.Message, "restricted-project")
		assert.Equal(t, "restricted-project", refusal.Error.Data["existing_project_name"])
		assert.Equal(t, identity, refusal.Error.Data["alias_identity"])
		assert.Contains(t, refusal.Error.Hint, "--reassign")

		sub := f.broadcaster.Subscribe(daemon.SubFilter{})
		defer sub.Unsub()
		body["reassign"] = true
		status, _, raw = f.request(t, http.MethodPost, route, "member", body, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var moved struct {
			Project struct {
				Name string `json:"name"`
			} `json:"project"`
			Alias   db.ProjectAlias `json:"alias"`
			Changed bool            `json:"changed"`
			Events  []db.Event      `json:"events"`
		}
		require.NoError(t, json.Unmarshal(raw, &moved), string(raw))
		assert.Equal(t, "shared-project", moved.Project.Name)
		assert.Equal(t, f.public.ID, moved.Alias.ProjectID)
		assert.True(t, moved.Changed)
		assert.Len(t, moved.Events, 2)
		var published []string
		for range 2 {
			msg := receiveMsg(t, sub.Ch, time.Second, "alias move broadcast")
			require.NotNil(t, msg.Event)
			published = append(published, fmt.Sprintf("%d %s", msg.ProjectID, msg.Event.Type))
		}
		assert.Equal(t, []string{
			fmt.Sprintf("%d project.alias_removed", f.private.ID),
			fmt.Sprintf("%d project.alias_attached", f.public.ID),
		}, published)
	})
}

// A caller who may not see the project holding the alias learns nothing about
// it, whether the project access policy or the embedding host hides it.
func TestAttachProjectAliasHidesUnreadableOwner(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := newProjectAccessFixture(t, store)
		const identity = "local:///example-workspace"
		_, err := store.AttachAlias(t.Context(), f.private.ID, identity, "local")
		require.NoError(t, err)
		route := fmt.Sprintf("/api/v1/projects/%d/aliases", f.public.ID)
		host := daemon.NewServer(daemon.ServerConfig{DB: store, HostAccess: commentProjectHostAccess{deniedProjectID: f.private.ID}})
		t.Cleanup(func() { require.NoError(t, host.Close()) })

		for _, reassign := range []bool{false, true} {
			body := map[string]any{"identity": identity, "kind": "local", "actor": "nonmember", "reassign": reassign}
			status, _, raw := f.request(t, http.MethodPost, route, "nonmember", body, nil)
			assert.Equal(t, http.StatusNotFound, status, string(raw))
			assert.NotContains(t, string(raw), "restricted-project")

			data, err := json.Marshal(body)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, strings.NewReader(string(data)))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalHost, Actor: "member", Subject: "host-member"}))
			recorder := httptest.NewRecorder()
			host.Handler().ServeHTTP(recorder, request)
			assert.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
			assert.NotContains(t, recorder.Body.String(), "restricted-project")

			alias, err := store.AliasByIdentity(t.Context(), identity)
			require.NoError(t, err)
			assert.Equal(t, f.private.ID, alias.ProjectID)
		}
	})
}

func TestAttachProjectAliasRefusesLocalWebSession(t *testing.T) {
	h := newServerWithGitWorkspace(t, "")
	project, err := h.DB().CreateProject(t.Context(), "web-attach-project")
	require.NoError(t, err)
	server := daemon.NewServer(daemon.ServerConfig{DB: h.DB()})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, projectPath(project.ID)+"/aliases",
		strings.NewReader(`{"identity":"local:///example-workspace","kind":"local","actor":"operator"}`))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalWebLocal, Actor: "operator"}))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	assertAPIError(t, recorder.Code, recorder.Body.Bytes(), http.StatusForbidden, "web_local_operation_forbidden")
	_, err = h.DB().AliasByIdentity(t.Context(), "local:///example-workspace")
	assert.ErrorIs(t, err, db.ErrNotFound)
}

// conflictGoneStore answers as if the alias was detached, or the project that
// holds it was merged away, right after the store refused to attach the alias.
type conflictGoneStore struct {
	db.Storage
	mergedID int64
}

func (s conflictGoneStore) AliasByIdentity(ctx context.Context, identity string) (db.ProjectAlias, error) {
	if s.mergedID == 0 {
		return db.ProjectAlias{}, db.ErrNotFound
	}
	return s.Storage.AliasByIdentity(ctx, identity)
}

func (s conflictGoneStore) ProjectByID(ctx context.Context, id int64) (db.Project, error) {
	if id == s.mergedID {
		return db.Project{}, db.ErrNotFound
	}
	return s.Storage.ProjectByID(ctx, id)
}

func TestAttachProjectAliasConflictGoneMeanwhileAsksToRetry(t *testing.T) {
	h := newServerWithGitWorkspace(t, "")
	holder, err := h.DB().CreateProject(t.Context(), "alias-holder")
	require.NoError(t, err)
	target, err := h.DB().CreateProject(t.Context(), "alias-target")
	require.NoError(t, err)
	_, err = h.DB().AttachAlias(t.Context(), holder.ID, "local:///example-workspace", "local")
	require.NoError(t, err)
	for name, mergedID := range map[string]int64{"alias detached": 0, "holder merged": holder.ID} {
		t.Run(name, func(t *testing.T) {
			server := daemon.NewServer(daemon.ServerConfig{DB: conflictGoneStore{h.DB(), mergedID}})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, projectPath(target.ID)+"/aliases",
				strings.NewReader(`{"identity":"local:///example-workspace","kind":"local","actor":"operator"}`))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(daemon.WithPrincipal(request.Context(), daemon.Principal{Kind: daemon.PrincipalStaticToken, Actor: "operator"}))
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, request)
			refusal := assertAPIError(t, recorder.Code, recorder.Body.Bytes(), http.StatusConflict, "project_alias_conflict")
			assert.Equal(t, "retry the command", refusal.Error.Hint)
		})
	}
}
