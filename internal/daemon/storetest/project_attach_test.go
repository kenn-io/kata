package storetest

import (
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
	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
)

func TestAttachProjectAliasRefusalNamesOwnerThenReassignPublishes(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		const identity = "local:///example-workspace"
		_, err := store.AttachAlias(t.Context(), f.Private.ID, identity, "local")
		require.NoError(t, err)
		route := fmt.Sprintf("/api/v1/projects/%d/aliases", f.Public.ID)
		body := map[string]any{"identity": identity, "kind": "local", "actor": "member"}

		status, _, raw := f.Request(t, http.MethodPost, route, "member", body, nil)
		refusal := daemontest.AssertAPIError(t, status, raw, http.StatusConflict, "project_alias_conflict")
		assert.Contains(t, refusal.Error.Message, "restricted-project")
		assert.Equal(t, "restricted-project", refusal.Error.Data["existing_project_name"])
		assert.Equal(t, identity, refusal.Error.Data["alias_identity"])
		assert.Contains(t, refusal.Error.Hint, "--reassign")

		sub := f.Broadcaster.Subscribe(httpd.SubFilter{})
		defer sub.Unsub()
		body["reassign"] = true
		status, _, raw = f.Request(t, http.MethodPost, route, "member", body, nil)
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
		assert.Equal(t, f.Public.ID, moved.Alias.ProjectID)
		assert.True(t, moved.Changed)
		assert.Len(t, moved.Events, 2)
		var published []string
		for range 2 {
			msg := daemontest.ReceiveMsg(t, sub.Ch, time.Second, "alias move broadcast")
			require.NotNil(t, msg.Event)
			published = append(published, fmt.Sprintf("%d %s", msg.ProjectID, msg.Event.Type))
		}
		assert.Equal(t, []string{
			fmt.Sprintf("%d project.alias_removed", f.Private.ID),
			fmt.Sprintf("%d project.alias_attached", f.Public.ID),
		}, published)
	})
}

// A caller who may not see the project holding the alias learns nothing about
// it, whether the project access policy or the embedding host hides it.
func TestAttachProjectAliasHidesUnreadableOwner(t *testing.T) {
	projectAccessBackends(t, func(t *testing.T, store db.Storage) {
		f := daemontest.NewProjectAccessFixture(t, store)
		const identity = "local:///example-workspace"
		_, err := store.AttachAlias(t.Context(), f.Private.ID, identity, "local")
		require.NoError(t, err)
		route := fmt.Sprintf("/api/v1/projects/%d/aliases", f.Public.ID)
		host := daemon.NewServer(httpd.Config{DB: store, HostAccess: daemontest.CommentProjectHostAccess{DeniedProjectID: f.Private.ID}})
		t.Cleanup(func() { require.NoError(t, host.Close()) })

		for _, reassign := range []bool{false, true} {
			body := map[string]any{"identity": identity, "kind": "local", "actor": "nonmember", "reassign": reassign}
			status, _, raw := f.Request(t, http.MethodPost, route, "nonmember", body, nil)
			assert.Equal(t, http.StatusNotFound, status, string(raw))
			assert.NotContains(t, string(raw), "restricted-project")

			data, err := json.Marshal(body)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, route, strings.NewReader(string(data)))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalHost, Actor: "member", Subject: "host-member"}))
			recorder := httptest.NewRecorder()
			host.Handler().ServeHTTP(recorder, request)
			assert.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
			assert.NotContains(t, recorder.Body.String(), "restricted-project")

			alias, err := store.AliasByIdentity(t.Context(), identity)
			require.NoError(t, err)
			assert.Equal(t, f.Private.ID, alias.ProjectID)
		}
	})
}
