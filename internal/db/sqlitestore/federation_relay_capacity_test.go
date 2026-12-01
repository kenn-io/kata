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
	results := make(chan error, sqliteMaxOpenConns)
	for range sqliteMaxOpenConns {
		go func() {
			_, err := d.RelayCheckpointSize(ctx, project.ID)
			results <- err
		}()
	}
	require.Eventually(t, func() bool {
		d.relayMeasureTurn.mu.Lock()
		waiters := len(d.relayMeasureTurn.waiters)
		d.relayMeasureTurn.mu.Unlock()
		return len(arrived) == 1 && waiters == sqliteMaxOpenConns-1
	}, 5*time.Second, 5*time.Millisecond)

	writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
	require.NoError(t, err)
	close(release)
	released = true
	for range sqliteMaxOpenConns {
		require.NoError(t, <-results)
	}
}
