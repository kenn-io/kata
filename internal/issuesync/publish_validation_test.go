package issuesync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// Service callers need the same actionable text as HTTP clients. Only the
// dedicated local type may select a catalog entry; strings and unknown values
// cannot turn provider diagnostics into a public error.
func TestPublishValidationServiceError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input error
		want  string
	}{
		{"local", NewPublicationValidationError(PublicationOpenTargetRequired), string(PublicationOpenTargetRequired)},
		{"wrapped", fmt.Errorf("private-context: %w", NewPublicationValidationError(PublicationOpenTargetRequired)), string(PublicationOpenTargetRequired)},
		{"spoofed", errors.New("publication_open_target_required private-context"), "publication_preflight_failed"},
		{"unknown", NewPublicationValidationError("private-context"), "publication_preflight_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := publishFailure(publicationValidationCode(tc.input, "publication_preflight_failed"), "notion", nil, "")
			require.NotContains(t, err.Error(), "private-context")
			require.Contains(t, err.Error(), tc.want)
			if tc.want == string(PublicationOpenTargetRequired) {
				require.Contains(t, err.Error(), "Choose an open Notion status.")
				require.Contains(t, err.Error(), "--todo-group")
			} else {
				require.EqualError(t, err, tc.want)
			}
		})
	}
}
