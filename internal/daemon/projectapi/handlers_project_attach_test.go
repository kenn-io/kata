package projectapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

func TestAttachProjectAliasRefusesLocalWebSession(t *testing.T) {
	h := daemontest.NewServerWithGitWorkspace(t, "")
	project, err := h.DB().CreateProject(t.Context(), "web-attach-project")
	require.NoError(t, err)
	server := testenv.NewServer(httpd.Config{DB: h.DB()})
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, daemontest.ProjectPath(project.ID)+"/aliases",
		strings.NewReader(`{"identity":"local:///example-workspace","kind":"local","actor":"operator"}`))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalWebLocal, Actor: "operator"}))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	daemontest.AssertAPIError(t, recorder.Code, recorder.Body.Bytes(), http.StatusForbidden, "web_local_operation_forbidden")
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
	h := daemontest.NewServerWithGitWorkspace(t, "")
	holder, err := h.DB().CreateProject(t.Context(), "alias-holder")
	require.NoError(t, err)
	target, err := h.DB().CreateProject(t.Context(), "alias-target")
	require.NoError(t, err)
	_, err = h.DB().AttachAlias(t.Context(), holder.ID, "local:///example-workspace", "local")
	require.NoError(t, err)
	for name, mergedID := range map[string]int64{"alias detached": 0, "holder merged": holder.ID} {
		t.Run(name, func(t *testing.T) {
			server := testenv.NewServer(httpd.Config{DB: conflictGoneStore{h.DB(), mergedID}})
			t.Cleanup(func() { require.NoError(t, server.Close()) })
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, daemontest.ProjectPath(target.ID)+"/aliases",
				strings.NewReader(`{"identity":"local:///example-workspace","kind":"local","actor":"operator"}`))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(httpd.WithPrincipal(request.Context(), httpd.Principal{Kind: httpd.PrincipalStaticToken, Actor: "operator"}))
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, request)
			refusal := daemontest.AssertAPIError(t, recorder.Code, recorder.Body.Bytes(), http.StatusConflict, "project_alias_conflict")
			assert.Equal(t, "retry the command", refusal.Error.Hint)
		})
	}
}
