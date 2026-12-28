package cli

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnnamedRefProjectReplacesOnlyMissingProjectAnswers(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", "https://example.com/org/example-workspace.git"}} {
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput() //nolint:gosec // fixed test arguments
		require.NoError(t, err, string(out))
	}
	const refusal = `{"error":{"code":"refused_code","message":"refused"}}`
	for _, tc := range []struct {
		name    string
		body    string
		status  int
		replace bool
	}{
		{"no project", refusal, http.StatusNotFound, true},
		{"another refusal", refusal, http.StatusBadRequest, false},
		{"a proxy's 404", "page not found", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)

			_, _, err := ResolveUnnamedRefProject(DaemonAPI{Ctx: t.Context(), Client: server.Client(), BaseURL: server.URL}, dir, nil)

			if tc.replace {
				assert.ErrorIs(t, err, ErrNoWorkspaceProject)
				return
			}
			var refused *Error
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, tc.status, refused.HTTPStatus)
		})
	}
}
