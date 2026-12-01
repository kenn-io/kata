package sqlitestore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRelayCheckpointMeasurementsLeaveWritesRunning(t *testing.T) {
	t.Parallel()
	d, project, issue := incrementalTestStore(t)
	ctx := t.Context()
	_, _, err := d.CreateComment(ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: "history"})
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	want, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)

	arrived := make(chan struct{}, sqliteMaxOpenConns)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	d.relayMeasureStage = func(ctx context.Context) error {
		arrived <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	type result struct {
		size db.RelayCheckpointSize
		err  error
	}
	results := make(chan result, sqliteMaxOpenConns)
	for range sqliteMaxOpenConns {
		go func() {
			size, err := d.RelayCheckpointSize(ctx, project.ID)
			results <- result{size, err}
		}()
	}
	require.Eventually(t, func() bool {
		d.relayMeasureTurn.mu.Lock()
		waiters := len(d.relayMeasureTurn.waiters)
		d.relayMeasureTurn.mu.Unlock()
		return len(arrived) == sqliteMaxOpenConns || (len(arrived) == 1 && waiters == sqliteMaxOpenConns-1)
	}, 5*time.Second, 5*time.Millisecond)

	writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
	require.NoError(t, err)
	close(release)
	released = true
	for range sqliteMaxOpenConns {
		got := <-results
		require.NoError(t, got.err)
		require.Equal(t, want, got.size)
	}
}
