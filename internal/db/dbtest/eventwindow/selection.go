// Package eventwindow checks filtered event window reads.
package eventwindow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// CheckSelection verifies that subject and type predicates apply before release
// tracking. The subject must have been created, linked to a peer, and closed
// in the project, and scoped must be a fresh release-tracking context.
func CheckSelection(scoped context.Context, t *testing.T, store db.Storage, projectID int64, subject db.Issue) {
	t.Helper()
	events, err := store.EventsInWindow(scoped, db.EventsInWindowParams{
		ProjectID: projectID, IssueUID: subject.UID, Types: []string{"issue.created", "issue.closed"},
		Since: "2020-01-01T00:00:00.000Z", Until: "2035-01-01T00:00:00.000Z",
	})
	require.NoError(t, err)
	require.Len(t, events, 2)
	assert.Equal(t, "issue.created", events[0].Type)
	assert.Equal(t, "issue.closed", events[1].Type)
	// The subject's link would register its peer, and other creations name peers.
	assert.Equal(t, []int64{subject.ID}, db.ExposedIssues(scoped))
}
