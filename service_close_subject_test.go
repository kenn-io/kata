package kata_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata"
)

func TestServiceCloseActorSubject(t *testing.T) {
	const subject = " subject / exact "
	config := kata.Config{DSN: filepath.Join(t.TempDir(), "service.db"), Access: &recordingAccessController{}}
	service, err := kata.New(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	project, err := service.EnsureProject(t.Context(), kata.ProjectSpec{UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Name: "example-project"})
	require.NoError(t, err)
	base := "/api/v1/projects/" + strconv.FormatInt(project.Project.ID, 10) + "/issues"
	request := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
		r.Header.Set("Content-Type", "application/json")
		r = r.WithContext(kata.WithPrincipal(r.Context(), kata.Principal{Subject: subject, Actor: "Example User"}))
		w := httptest.NewRecorder()
		service.Handler().ServeHTTP(w, r)
		return w
	}
	created := request(base, `{"title":"Example task"}`)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	var issue struct {
		Issue struct {
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &issue))
	path := base + "/" + issue.Issue.ShortID + "/actions/close"
	body := `{"reason":"wontfix","message":"Reviewed this task and recorded why the requested work should stop here."}`
	closed := request(path, body)
	require.Equal(t, http.StatusOK, closed.Code, closed.Body.String())
	var result struct {
		Event struct {
			Payload string `json:"payload"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal(closed.Body.Bytes(), &result))
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Event.Payload), &payload))
	assert.Equal(t, subject, payload["actor_subject"])
}
