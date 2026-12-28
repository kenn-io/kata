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
	for _, tc := range []struct {
		code    string
		status  int
		replace bool
	}{
		{"project_not_initialized", http.StatusNotFound, true},
		{"project_not_found", http.StatusNotFound, true},
		{"validation", http.StatusBadRequest, true},
		{"scoped_operation_forbidden", http.StatusForbidden, true},
		{"actor_header_required", http.StatusBadRequest, false},
		{"daemon_auth_required", http.StatusBadGateway, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"code":"` + tc.code + `","message":"refused"}}`))
			}))
			t.Cleanup(server.Close)

			_, _, err := ResolveUnnamedRefProject(DaemonAPI{Ctx: t.Context(), Client: server.Client(), BaseURL: server.URL}, dir, nil)

			if tc.replace {
				assert.ErrorIs(t, err, ErrNoWorkspaceProject)
				return
			}
			var refused *Error
			require.ErrorAs(t, err, &refused)
			assert.Equal(t, tc.code, refused.Code)
		})
	}
}
