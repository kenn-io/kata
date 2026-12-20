package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type measuredSourceStore struct {
	db.Storage
	selected     db.IssueSyncBinding
	siblings     []db.IssueSyncBinding
	exact, lists int
}

func (s *measuredSourceStore) IssueSyncBindingBySource(_ context.Context, projectID int64, provider, source string) (db.IssueSyncBinding, error) {
	s.exact++
	if s.selected.ProjectID == projectID && s.selected.Provider == provider && s.selected.SourceKey == source {
		return s.selected, nil
	}
	return db.IssueSyncBinding{}, db.ErrNotFound
}

func (s *measuredSourceStore) IssueSyncBindingsByProjectProvider(context.Context, int64, string) ([]db.IssueSyncBinding, error) {
	s.lists++
	return s.siblings, nil
}

func TestSelectedSourceDoesNotReadSyntheticSiblings(t *testing.T) {
	s := &measuredSourceStore{selected: db.IssueSyncBinding{ID: 7, ProjectID: 1, Provider: "gitlab", SourceKey: "gitlab:example:7"}}
	for range 100 {
		s.siblings = append(s.siblings, db.IssueSyncBinding{Config: make([]byte, 65536)})
	}
	got, err := resolveIssueSyncBinding(t.Context(), s, 1, "gitlab", "gitlab:example:7")
	require.NoError(t, err)
	require.Equal(t, int64(7), got.ID)
	require.Equal(t, 1, s.exact)
	require.Zero(t, s.lists, "selected lookup must not fetch the 100 sibling configurations")
}

func TestMissingSelectedSourceDoesNotSelectLaterListEntry(t *testing.T) {
	s := &measuredSourceStore{siblings: []db.IssueSyncBinding{{SourceKey: "gitlab:example:7", DisplayName: "example"}}}
	_, err := resolveIssueSyncBinding(t.Context(), s, 1, "gitlab", "gitlab:example:7")
	require.Error(t, err)
	require.Equal(t, 1, s.exact)
	require.Equal(t, 1, s.lists)
}

func TestGitHubBrowserExactLookup(t *testing.T) {
	b := db.IssueSyncBinding{ID: 7, ProjectID: 1, Provider: "github", SourceKey: "github:R_example", RemoteID: "R_example", Config: []byte(`{"host":"github.com","owner":"example","repo":"api"}`)}
	s := &measuredSourceStore{selected: b, siblings: []db.IssueSyncBinding{b, {ID: 8}}}
	got, err := resolveGitHubBrowserBinding(t.Context(), s, 1, b.RemoteID, "github.com")
	require.NoError(t, err)
	require.Equal(t, b.ID, got.ID)
	require.Equal(t, 1, s.exact)
	require.Zero(t, s.lists)
}
