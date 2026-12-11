package dbtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// checkIssueStatusLocatorProviders pins which providers may save verified API
// locators: GitHub and GitLab address issues by a per-repository number that
// differs from the canonical global import identity; other providers do not.
func checkIssueStatusLocatorProviders(t *testing.T, store db.Storage) error {
	ctx := t.Context()
	locators, ok := store.(interface {
		SaveIssueStatusLocator(context.Context, db.IssueSyncImportGuard, db.IssueStatusLocator) (bool, error)
	})
	require.True(t, ok)
	for i, provider := range []string{"gitlab", "notion"} {
		f, err := createIssueFixture(ctx, store, "locator-project-"+provider, "Mapped task", "worker", nil)
		require.NoError(t, err)
		b, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: f.Project.ID, Provider: provider, SourceKey: provider + ":example-source", RemoteID: "example-source", DisplayName: "example-group/example-project", Config: []byte(`{"status_sync":"two-way"}`), IntervalSeconds: 60})
		require.NoError(t, err)
		m, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: f.Project.ID, Source: b.SourceKey, ObjectType: "issue", ExternalID: "issue-id:900", IssueID: &f.Issue.ID})
		require.NoError(t, err)
		at := time.Now().UTC().Truncate(time.Millisecond).Add(time.Duration(i) * time.Second)
		_, claimed, err := store.ClaimIssueSyncBinding(ctx, b.ID, provider, at, at.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, claimed)
		guard := db.IssueSyncImportGuard{BindingID: b.ID, Provider: provider, StartedAt: at, BindingUpdatedAt: new(b.UpdatedAt)}
		saved, err := locators.SaveIssueStatusLocator(ctx, guard, db.IssueStatusLocator{ExternalID: "issue-id:900", Locator: "42"})
		if provider != "gitlab" {
			require.ErrorIs(t, err, db.ErrImportValidation)
			require.False(t, saved)
			continue
		}
		require.NoError(t, err)
		require.True(t, saved)
		current, err := store.(db.IssueStatusReader).IssueStatusMappingByID(ctx, guard, m.ID)
		require.NoError(t, err)
		require.Equal(t, "42", current.State.RemoteLocator)
	}
	return nil
}
