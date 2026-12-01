package sqlitestore

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestRelayCheckpointMeasurementsLeaveWritesRunning(t *testing.T) {
	t.Parallel()
	d, project, _ := incrementalTestStore(t)
	ctx := t.Context()
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "capacity-status-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	_, err = d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion})
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	baseline, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)

	arrived := make(chan struct{}, sqliteMaxOpenConns)
	release := make(chan struct{})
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
	held := make(chan result, 1)
	go func() {
		size, err := d.RelayCheckpointSize(ctx, project.ID)
		held <- result{size, err}
	}()
	require.Eventually(t, func() bool { return len(arrived) == 1 }, 5*time.Second, 5*time.Millisecond)
	results := make(chan result, sqliteMaxOpenConns-1)
	ready := make(chan struct{}, sqliteMaxOpenConns-1)
	start := make(chan struct{})
	started := make(chan struct{}, sqliteMaxOpenConns-1)
	for range sqliteMaxOpenConns - 1 {
		go func() {
			ready <- struct{}{}
			<-start
			started <- struct{}{}
			size, err := d.RelayCheckpointSize(ctx, project.ID)
			results <- result{size, err}
		}()
	}
	for range sqliteMaxOpenConns - 1 {
		<-ready
	}
	close(start)
	for range sqliteMaxOpenConns - 1 {
		<-started
	}

	writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: project.ID, Title: "Selected project issue", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
	require.NoError(t, err)
	close(release)
	first := <-held
	require.NoError(t, first.err)
	require.Equal(t, baseline, first.size)
	later := make([]db.RelayCheckpointSize, 0, sqliteMaxOpenConns-1)
	for range sqliteMaxOpenConns - 1 {
		got := <-results
		require.NoError(t, got.err)
		later = append(later, got.size)
	}
	d.relayMeasureStage = nil
	fresh, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)
	require.Greater(t, fresh.Bytes, baseline.Bytes)
	require.Equal(t, baseline.Capacity, fresh.Capacity)
	for _, size := range later {
		require.Equal(t, fresh, size)
	}
}
