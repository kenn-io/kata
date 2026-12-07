package dbtest

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

// A relay checks the project's whole retained workflow history before any
// page or checkpoint leaves, so a peer that cannot read argv never holds a
// partial history that could revive an older definition.
func checkRelayArgvWorkflowFence(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	fixture := newRelayLinkBoundaryFixture(t, store, "argv-relay-project", true)
	peer, err := uid.New()
	require.NoError(t, err)
	//nolint:gosec // This is a deterministic fixture credential, never an operational secret.
	grant, err := store.CreateRelayEnrollment(ctx, db.CreateRelayEnrollmentParams{ProjectID: fixture.project.ID, ParentTokenID: fixture.parentTokenID, SpokeInstanceUID: peer, ProtocolVersion: db.RelayProtocolVersion, Token: "argv-relay-fixture-token"})
	require.NoError(t, err)
	binding := grant.Enrollment.RelayBindingUID
	_, workflow := nativeFederationDefinitions(t, store, fixture.project)
	q := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	})
	var payload, definition string
	require.NoError(t, q.QueryRowContext(ctx, `SELECT payload FROM events WHERE uid=$1`, workflow.DefinitionEventUID).Scan(&payload))
	require.NoError(t, q.QueryRowContext(ctx, `SELECT definition_json FROM cron_workflows WHERE uid=$1`, workflow.UID).Scan(&definition))
	older := db.WithFederationEventFeatures(ctx, db.CronEventFeature)
	capable := db.WithFederationEventFeatures(ctx, db.MergeEventFeatures(db.CronEventFeature, db.CronWorkflowArgvEventFeature))
	_, err = store.PendingRelayDeliveries(older, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err, "command workflows need no argv support")
	// Queue ordinary work so a refusal that emitted before failing would show.
	_, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: fixture.project.ID, Title: "Pending relay work", Author: "relay-member"})
	require.NoError(t, err)

	const argv = `{"version":1,"steps":[{"key":"literal","kind":"argv","argv":["printf","%s",""]}]}`
	const escaped = `{"version":1,"steps":[{"key":"literal","kind":"\u0061rgv","\u0061rgv":["true"]}]}`
	for _, tc := range []struct {
		name, event, projection string
		deleted                 any
		held                    bool
	}{
		{name: "retained event", event: `{"definition":` + argv + `}`},
		{name: "escaped retained event", event: `{"definition":` + escaped + `}`},
		{name: "tombstoned projection", projection: argv, deleted: "2026-11-08T12:00:00Z"},
		{name: "null-shaped projection", projection: `{"version":1,"steps":null}`, held: true},
		{name: "argv projection beside held event", projection: argv, event: `{"definition":{"version":1,"steps":null}}`, held: true},
		{name: "later version event", event: `{"definition":{"version":2,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}}`, held: true},
		{name: "unknown step kind event", event: `{"definition":{"version":1,"steps":[{"key":"later","kind":"future"}]}}`, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.event != "" {
				_, err := q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, tc.event, workflow.DefinitionEventUID)
				require.NoError(t, err)
			}
			if tc.projection != "" {
				_, err := q.ExecContext(ctx, `UPDATE cron_workflows SET definition_json=$1,deleted_at=$2 WHERE uid=$3`, tc.projection, tc.deleted, workflow.UID)
				require.NoError(t, err)
			}
			t.Cleanup(func() {
				ctx := context.WithoutCancel(t.Context())
				_, err := q.ExecContext(ctx, `UPDATE events SET payload=$1 WHERE uid=$2`, payload, workflow.DefinitionEventUID)
				require.NoError(t, err)
				_, err = q.ExecContext(ctx, `UPDATE cron_workflows SET definition_json=$1,deleted_at=NULL WHERE uid=$2`, definition, workflow.UID)
				require.NoError(t, err)
			})
			before := relayStateForBinding(t, store, binding)
			peers := []context.Context{older}
			if tc.held {
				peers = append(peers, capable)
			}
			for _, peerCtx := range peers {
				_, offerErr := store.PendingRelayDeliveries(peerCtx, binding, db.RelayStreamEvent, 100)
				_, resetErr := store.(db.RelayResetStore).CreateRelayReset(peerCtx, binding, fixture.signer)
				for _, err := range []error{offerErr, resetErr} {
					require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
					require.Equal(t, tc.held, isHeldWorkflowEvidence(err), "advertising argv never releases held history")
				}
			}
			require.Equal(t, before, relayStateForBinding(t, store, binding), "a refused peer's deliveries and cursors stay put")
			if !tc.held {
				require.NoError(t, db.RequireProjectEventFeatures(capable, store.(recurringProbeQuerier), fixture.project.UID, backend.Name == "postgres"), "a peer advertising argv passes the project gate")
			}
		})
	}
	pending, err := store.PendingRelayDeliveries(older, binding, db.RelayStreamEvent, 100)
	require.NoError(t, err)
	require.NotEmpty(t, pending, "the queued work was still owed after every refusal")
	return nil
}

func isHeldWorkflowEvidence(err error) bool {
	return errors.Is(err, db.ErrHeldWorkflowEvidence)
}
