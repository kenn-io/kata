package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestImportEndpointPreservesPendingTrackerDelivery(t *testing.T) {
	for name, open := range importParentBackends() {
		t.Run(name, func(t *testing.T) {
			b := open(t)
			ctx := t.Context()
			issue, _, err := b.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: b.project, Title: "Example task", Author: "worker"})
			require.NoError(t, err)
			var mappings []db.ImportMapping
			for _, provider := range []string{"github", "notion", "todoist"} {
				binding, err := b.store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: b.project, Provider: provider, SourceKey: provider + ":example", RemoteID: "example", DisplayName: "Example", Config: jsontext.Value(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
				require.NoError(t, err)
				mapping, err := b.store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: b.project, Source: binding.SourceKey, ExternalID: "item", ObjectType: "issue", IssueID: &issue.ID})
				require.NoError(t, err)
				mappings = append(mappings, mapping)
			}
			_, _, _, err = b.store.CloseIssueWithEvents(ctx, issue.ID, "done", "worker", "", nil)
			require.NoError(t, err)
			_, reopened, changed, err := b.store.ReopenIssue(ctx, issue.ID, "worker")
			require.NoError(t, err)
			require.True(t, changed)
			require.NotNil(t, reopened)
			at := time.Now().UTC().Add(time.Hour)
			status, body := b.post(t, importEndpointPath(b.project), map[string]any{"actor": "importer", "source": "github:example", "items": []map[string]any{{"external_id": "item", "title": "Updated content", "author": "worker", "status": "closed", "closed_reason": "done", "created_at": issue.CreatedAt, "updated_at": at, "closed_at": at}}})
			require.Equal(t, http.StatusOK, status, string(body))
			updated, err := b.store.IssueByID(ctx, issue.ID)
			require.NoError(t, err)
			require.Equal(t, "Updated content", updated.Title)
			require.Equal(t, "closed", updated.Status)
			reader := b.store.(interface {
				QueryRowContext(context.Context, string, ...any) *sql.Row
			})
			for _, mapping := range mappings {
				var pending *string
				require.NoError(t, reader.QueryRowContext(ctx, `SELECT pending_event_uid FROM import_mappings WHERE id=$1`, mapping.ID).Scan(&pending))
				assert.Equal(t, &reopened.UID, pending, "public import must not replace pending intent for %s", mapping.Source)
			}
		})
	}
}
