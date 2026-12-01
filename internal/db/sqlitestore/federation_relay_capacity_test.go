package sqlitestore

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"sync"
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
	d.relayMeasureFlights.mu.Lock()
	firstFlight := d.relayMeasureFlights.byProject[project.ID]
	d.relayMeasureFlights.mu.Unlock()
	writeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: project.ID, Title: "Selected project issue", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateIssue(writeCtx, db.CreateIssueParams{ProjectID: other.ID, Title: "Concurrent issue", Author: "tester"})
	require.NoError(t, err)
	results := make(chan result, 1)
	go func() {
		size, err := d.RelayCheckpointSize(ctx, project.ID)
		results <- result{size, err}
	}()
	require.Eventually(t, func() bool {
		d.relayMeasureFlights.mu.Lock()
		defer d.relayMeasureFlights.mu.Unlock()
		return d.relayMeasureFlights.byProject[project.ID] != firstFlight
	}, 5*time.Second, 5*time.Millisecond)
	close(release)
	first := <-held
	require.NoError(t, first.err)
	require.Equal(t, baseline, first.size)
	later := <-results
	require.NoError(t, later.err)
	d.relayMeasureStage = nil
	fresh, err := d.RelayCheckpointSize(ctx, project.ID)
	require.NoError(t, err)
	require.Greater(t, fresh.Bytes, baseline.Bytes)
	require.Equal(t, baseline.Capacity, fresh.Capacity)
	require.Equal(t, fresh, later.size)
}

func TestRelayCheckpointBoundaryCacheMatchesUncached(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	project, err := d.CreateProject(ctx, "project-a")
	require.NoError(t, err)
	other, err := d.CreateProject(ctx, "project-b")
	require.NoError(t, err)
	one, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "First", Author: "tester"})
	require.NoError(t, err)
	two, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: other.ID, Title: "Second", Author: "tester"})
	require.NoError(t, err)
	_, _, err = d.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: one.ID, ToIssueID: two.ID, Type: "related", Author: "tester"}, db.LinkEventParams{EventType: "issue.linked", EventIssueID: one.ID, FromShortID: one.ShortID, FromUID: one.UID, ToShortID: two.ShortID, ToUID: two.UID, Actor: "tester"})
	require.NoError(t, err)
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	got, err := d.relayCheckpointRecordsTx(ctx, tx, project, math.MaxInt64)
	require.NoError(t, err)
	events, err := relayCheckpointEventPageTx(ctx, tx, project.ID, 0)
	require.NoError(t, err)
	var want db.RelayCheckpointRecords
	crossings := 0
	require.NoError(t, want.AppendEvents(events, math.MaxInt64, func(event db.RemoteEvent) (bool, error) {
		crossing, err := relayEventCrossesProjectTx(ctx, tx, project.ID, event)
		if crossing {
			crossings++
		}
		return crossing, err
	}))
	require.Positive(t, crossings)
	require.Equal(t, want.Sources, got.Sources)
}

func TestRelayCheckpointConcurrentMeasurementsFinish(t *testing.T) {
	t.Parallel()
	d, project, _ := incrementalTestStore(t)
	ctx := t.Context()
	arrived := make(chan struct{}, 4)
	d.relayMeasureStage = func(ctx context.Context) error {
		arrived <- struct{}{}
		select {
		case <-time.After(200 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ready := make(chan struct{}, 4)
	start := make(chan struct{})
	results := make(chan error, 4)
	for range 4 {
		go func() {
			ready <- struct{}{}
			<-start
			callCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			_, err := d.RelayCheckpointSize(callCtx, project.ID)
			results <- err
		}()
	}
	for range 4 {
		<-ready
	}
	close(start)
	<-arrived
	for range 4 {
		require.NoError(t, <-results)
	}
}

func TestRelayCheckpointMeasurementCancellation(t *testing.T) {
	for _, cancelAll := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_all_%t", cancelAll), func(t *testing.T) {
			t.Parallel()
			d, project, _ := incrementalTestStore(t)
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
			require.Eventually(t, func() bool {
				d.relayMeasureFlights.mu.Lock()
				defer d.relayMeasureFlights.mu.Unlock()
				flight := d.relayMeasureFlights.byProject[project.ID]
				return flight != nil && flight.waiters == 3
			}, 5*time.Second, 5*time.Millisecond)
			cancels[0]()
			require.ErrorIs(t, <-results, context.Canceled)
			if cancelAll {
				cancels[1]()
				cancels[2]()
				require.ErrorIs(t, <-results, context.Canceled)
				require.ErrorIs(t, <-results, context.Canceled)
				<-cancelled
				_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "After cancellation", Author: "tester"})
				require.NoError(t, err)
				_, err = d.RelayCheckpointSize(ctx, project.ID)
				require.NoError(t, err)
				return
			}
			close(release)
			require.NoError(t, <-results)
			require.NoError(t, <-results)
		})
	}
}
