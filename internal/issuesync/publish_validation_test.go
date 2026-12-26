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

// Only a status that proves nothing was created may release an attempt: a
// wrong entry here lets the next publish create a duplicate.
func TestRejectedCreateAcceptsOnlyProof(t *testing.T) {
	reasons := map[int]PublicationValidation{
		400: PublicationRejected, 413: PublicationRejected, 422: PublicationRejected,
		401: PublicationWritePermissionRequired, 403: PublicationWritePermissionRequired,
		404: PublicationDestinationUnavailable, 410: PublicationDestinationUnavailable,
	}
	for status := range 600 {
		err := RejectedCreate(&StatusError{Message: "failed", HTTPStatus: status})
		rejected, ok := errors.AsType[*DefinitiveCreateError](err)
		reason, proven := reasons[status]
		require.Equal(t, proven, ok, "HTTP %d", status)
		if proven {
			require.Equal(t, NewPublicationValidationError(reason), rejected.Cause, "HTTP %d", status)
		}
	}
	for _, err := range []error{&StatusError{Message: "unreadable", HTTPStatus: 400, Ambiguous: true}, errors.New("connection lost")} {
		require.Equal(t, err, RejectedCreate(err))
	}
}
