package cli

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnnamedRefErrorKeepsAnswersThatNameAFix(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		advice     bool
	}{
		{"unknown alias", `{"error":{"code":"project_not_initialized","message":"alias example.com/a is not registered","hint":"run \"kata init\""}}`, http.StatusNotFound, true},
		{"scoped token", `{"error":{"code":"project_not_initialized","message":"project not initialized"}}`, http.StatusNotFound, true},
		{"scoped token on an older daemon", `{"error":{"code":"scoped_operation_forbidden","message":"operation is not available"}}`, http.StatusForbidden, true},
		{"archived project", `{"error":{"code":"project_not_initialized","message":"alias example.com/a points at an archived project"}}`, http.StatusNotFound, false},
		{"restorable project", `{"error":{"code":"project_not_initialized","message":"alias example.com/a is not registered","hint":"run \"kata projects restore id:2\""}}`, http.StatusNotFound, false},
		{"other failure", `{"error":{"code":"internal","message":"boom"}}`, http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := UnnamedRefError(APIErrFromBody(tc.status, []byte(tc.body)))
			if tc.advice {
				assert.ErrorIs(t, got, ErrNoWorkspaceProject)
			} else {
				assert.NotErrorIs(t, got, ErrNoWorkspaceProject)
			}
		})
	}
	assert.NoError(t, UnnamedRefError(nil))
}
