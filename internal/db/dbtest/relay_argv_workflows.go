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
			var emittedBefore, emitted int
			require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND emitted=1`, binding).Scan(&emittedBefore))
			_, offerErr := store.PendingRelayDeliveries(older, binding, db.RelayStreamEvent, 100)
			_, resetErr := store.(db.RelayResetStore).CreateRelayReset(older, binding, fixture.signer)
			for _, err := range []error{offerErr, resetErr} {
				require.ErrorIs(t, err, db.ErrUnsupportedEventFeatures)
				require.Equal(t, tc.held, isHeldWorkflowEvidence(err))
			}
			require.NoError(t, q.QueryRowContext(ctx, `SELECT COUNT(*) FROM federation_relay_outbox WHERE binding_uid=$1 AND emitted=1`, binding).Scan(&emitted))
			require.Equal(t, emittedBefore, emitted, "a refused peer's cursor stays put")
			if !tc.held {
				require.NoError(t, db.RequireProjectEventFeatures(capable, store.(recurringProbeQuerier), fixture.project.UID, backend.Name == "postgres"), "a peer advertising argv passes the project gate")
			}
		})
	}
	return nil
}

func isHeldWorkflowEvidence(err error) bool {
	return errors.Is(err, db.ErrHeldWorkflowEvidence)
}
