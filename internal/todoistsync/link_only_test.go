package todoistsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	raw, err := EncodeConfig(testConfig())
	require.NoError(t, err)
	linked, err := db.WithLinkOnly(raw)
	require.NoError(t, err)
	c, err := DecodeConfig(linked)
	require.NoError(t, err)
	encoded, err := EncodeConfig(c)
	require.NoError(t, err)
	matches, err := db.IssueSyncConfigMatches(linked, encoded)
	require.NoError(t, err)
	require.True(t, matches)
}

func TestLinkOnlyAdapterRead(t *testing.T) {
	f := newAPIFixture(t)
	c := f.cfg()
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	b := db.IssueSyncBinding{Provider: "todoist", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, f.client()).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "task:" + f.row.ID}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
}
