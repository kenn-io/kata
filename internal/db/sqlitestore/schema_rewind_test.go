package sqlitestore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/sqlitestore"
	"go.kenn.io/kata/internal/testfix"
)

// stampSchemaVersion marks a store as at version after removing what schemas 63
// and later added, so an upgrade fixture cannot keep a newer shape behind an
// older stamp. Fixtures older than schema 62 remove earlier objects themselves.
func stampSchemaVersion(ctx context.Context, t *testing.T, store *sqlitestore.Store, version int) {
	t.Helper()
	for _, step := range []struct {
		to   int
		undo string
	}{
		{80, `DROP INDEX idx_events_project_created; DROP INDEX idx_events_project_type_id`},
		{79, `DROP TABLE federation_reset_import_mappings; ALTER TABLE federation_bindings DROP COLUMN replay_generation`},
		{78, `DROP TRIGGER events_ai_link_refs; DROP TRIGGER events_au_link_refs; DROP TRIGGER events_ad_link_refs; DROP TABLE event_link_refs; DROP INDEX idx_events_project_events`},
		{76, `DROP INDEX idx_events_issue_status`},
		{75, `DROP INDEX uniq_federation_quarantine_active; CREATE UNIQUE INDEX uniq_federation_quarantine_active ON federation_quarantine(project_id, direction) WHERE skipped_at IS NULL`},
		{73, `DROP INDEX idx_events_next_claim`},
		{70, `DROP INDEX idx_events_link_history`},
		{69, testfix.DropCloseMessageSearchSQL},
		{66, "ALTER TABLE import_mappings DROP COLUMN source_snapshot"},
		{65, `DROP INDEX idx_issue_claims_issue; DROP INDEX idx_pending_claim_requests_issue`},
		{64, `ALTER TABLE api_tokens DROP COLUMN access`},
		{63, `DROP INDEX idx_events_claim_violated`},
	} {
		if version < step.to {
			_, err := store.ExecContext(ctx, step.undo)
			require.NoError(t, err)
		}
	}
	_, err := store.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='schema_version'`, version)
	require.NoError(t, err)
}
