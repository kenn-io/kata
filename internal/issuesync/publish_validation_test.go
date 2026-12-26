package issuesync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// Service callers need the same actionable text as HTTP clients. Only the
// dedicated local type may select a catalog entry; strings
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &PublishError{Code: publicationValidationCode(tc.input, "publication_preflight_failed"), Provider: "notion"}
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

func TestRemindersPublicationValidationGuidance(t *testing.T) {
	for _, tc := range []struct {
		name string
		code PublicationValidation
		want string
	}{
		{"content", PublicationContentInvalid, "1 MiB"},
		{"destination", PublicationDestinationUnavailable, "opaque ID"},
		{"permission", PublicationWritePermissionRequired, "local Kata daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message, hint, ok := publicationValidationDetails(string(tc.code), "apple-reminders")
			require.True(t, ok)
			require.NotEmpty(t, message)
			require.Contains(t, hint, tc.want)
		})
	}
}
