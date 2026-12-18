package linearsync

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
	c := testConfig()
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	source := newSource()
	b := db.IssueSyncBinding{Provider: "linear", SourceKey: c.SourceKey(), RemoteID: c.RemoteID(), Config: raw}
	run, err := NewAdapter(nil, source).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "issue:" + issueID}})
	require.NoError(t, err)
	require.Equal(t, "open", obs.Status)
}
