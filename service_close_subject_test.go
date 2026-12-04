package kata_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata"
	"go.kenn.io/kata/internal/testenv"
)

func TestServiceCloseActorSubject(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			for _, subject := range []string{" subject / exact ", "bad\xff", "nul\x00x"} {
				t.Run(strconv.Quote(subject), func(t *testing.T) {
					config := kata.Config{DSN: filepath.Join(t.TempDir(), "service.db"), Access: &recordingAccessController{}}
					if backend == "postgres" {
						dsn, cleanup := testenv.NewPostgresContainer(t, t.Context())
						t.Cleanup(cleanup)
						config.DSN = dsn
						config.Postgres = kata.PostgresConfig{Schema: "kata", SchemaMode: kata.PostgresSchemaBootstrap}
					}
					service, err := kata.New(t.Context(), config)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, service.Close()) })
					project, err := service.EnsureProject(t.Context(), kata.ProjectSpec{UID: "01HZNQ7VFPK1XGD8R5MABCD4EX", Name: "example-project"})
					require.NoError(t, err)
					base := "/api/v1/projects/" + strconv.FormatInt(project.Project.ID, 10) + "/issues"
					request := func(path, body, subject string) *httptest.ResponseRecorder {
						t.Helper()
						r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
						r.Header.Set("Content-Type", "application/json")
						r = r.WithContext(kata.WithPrincipal(r.Context(), kata.Principal{Subject: subject, Actor: "Example User"}))
						w := httptest.NewRecorder()
						service.Handler().ServeHTTP(w, r)
						return w
					}
					created := request(base, `{"title":"Example task"}`, " subject / exact ")
					require.Equal(t, http.StatusOK, created.Code, created.Body.String())
					var issue struct {
						Issue struct {
							ShortID string `json:"short_id"`
						} `json:"issue"`
					}
					require.NoError(t, json.Unmarshal(created.Body.Bytes(), &issue))
					path := base + "/" + issue.Issue.ShortID + "/actions/close"
					body := `{"reason":"wontfix","message":"Reviewed this task and recorded why the requested work should stop here."}`
					closed := request(path, body, subject)
					require.Equal(t, http.StatusOK, closed.Code, closed.Body.String())
					var result struct {
						Event struct {
							Actor   string `json:"actor"`
							Payload string `json:"payload"`
						} `json:"event"`
					}
					require.NoError(t, json.Unmarshal(closed.Body.Bytes(), &result))
					assert.Equal(t, "Example User", result.Event.Actor)
					var payload map[string]any
					require.NoError(t, json.Unmarshal([]byte(result.Event.Payload), &payload))
					if subject == "bad\xff" || subject == "nul\x00x" {
						encoded, ok := payload["actor_subject_b64"].(string)
						require.True(t, ok)
						assert.NotContains(t, payload, "actor_subject")
						decoded, err := base64.StdEncoding.DecodeString(encoded)
						require.NoError(t, err)
						assert.Equal(t, subject, string(decoded))
					} else {
						assert.Equal(t, subject, payload["actor_subject"])
					}
				})
			}
		})
	}
}
