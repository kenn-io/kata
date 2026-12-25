package sqlitestore

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func relayMeasurementTestStore(t *testing.T) (*Store, db.Project) {
	t.Helper()
	d, project, _ := incrementalTestStore(t)
	ctx := t.Context()
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	require.NoError(t, d.PinRootAuthority(ctx, db.RootKeyPin{ProjectUID: project.UID, AuthorityUID: d.InstanceUID(), KeyID: db.RootPublicKeyID(public), PublicKey: public}))
	parent, _, err := d.CreateAPIToken(ctx, db.CreateAPITokenParams{PlaintextToken: "capacity-status-parent-test-token", Actor: "member", AdminActor: "admin"})
	require.NoError(t, err)
	_, err = d.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: project.ID, ParentTokenID: parent.ID, SpokeInstanceUID: "00000000000000000000000006", ProtocolVersion: db.RelayProtocolVersion})
	require.NoError(t, err)
	return d, project
}

func TestRelayCheckpointMeasurementsLeaveWritesRunning(t *testing.T) {
	t.Parallel()
	d, project := relayMeasurementTestStore(t)
	ctx := t.Context()
	other, err := d.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	baseline, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)

	arrived := make(chan struct{}, 1)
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
		size feddb.RelayCheckpointSize
		err  error
	}
	held := make(chan result, 1)
	go func() {
		size, err := d.RelayCheckpointSize(ctx, project.ID)
		held <- result{size, err}
	}()
	<-arrived
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: project.ID, Title: "Selected project issue", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
	require.NoError(t, err)
	close(release)
	first := <-held
	require.NoError(t, first.err)
	require.Equal(t, baseline, first.size)
	d.relayMeasureStage = nil
	fresh, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)
	require.Greater(t, fresh.Bytes, baseline.Bytes)
}

func TestRelayCheckpointMeasurementCancellation(t *testing.T) {
	for _, cancelAll := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_all_%t", cancelAll), func(t *testing.T) {
			t.Parallel()
			d, project := relayMeasurementTestStore(t)
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				arrived := make(chan struct{}, 1)
				release := make(chan struct{})
				cancelled := make(chan struct{}, 1)
				var first sync.Once
				d.relayMeasureStage = func(ctx context.Context) error {
					var err error
					first.Do(func() {
						arrived <- struct{}{}
						select {
						case <-release:
						case <-ctx.Done():
							err = ctx.Err()
							cancelled <- struct{}{}
						}
					})
					return err
				}
				results := make(chan error, 3)
				cancels := make([]context.CancelFunc, 3)
				for i := range 3 {
					callCtx, cancel := context.WithCancel(ctx)
					cancels[i] = cancel
					defer cancel()
					go func() {
						_, err := d.RelayCheckpointSize(callCtx, project.ID)
						results <- err
					}()
				}
				<-arrived
				synctest.Wait()
				d.relayMeasureFlights.mu.Lock()
				flight := d.relayMeasureFlights.byProject[project.ID]
				waiters := 0
				if flight != nil {
					waiters = flight.waiters
				}
				d.relayMeasureFlights.mu.Unlock()
				require.Equal(t, 3, waiters)
				cancels[0]()
				require.ErrorIs(t, <-results, context.Canceled)
				if cancelAll {
					cancels[1]()
					cancels[2]()
					require.ErrorIs(t, <-results, context.Canceled)
					require.ErrorIs(t, <-results, context.Canceled)
					<-cancelled
					_, err := d.RelayCheckpointSize(ctx, project.ID)
					require.NoError(t, err)
					return
				}
				close(release)
				require.NoError(t, <-results)
				require.NoError(t, <-results)
			})
		})
	}
}
