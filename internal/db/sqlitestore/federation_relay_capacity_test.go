package sqlitestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRelayCheckpointMeasurementDoesNotHoldWriter(t *testing.T) {
	t.Parallel()
	d, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	_, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "history"})
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	want, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)

	d.relayMeasureStage = func(ctx context.Context) error {
		writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		_, _, err := d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
		return err
	}
	got, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
