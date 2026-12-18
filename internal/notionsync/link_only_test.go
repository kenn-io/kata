package notionsync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestLinkOnlyConfigRoundTrip(t *testing.T) {
	raw, err := EncodeConfig(configFixture(t))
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
	c := configFixture(t)
	raw, err := EncodeConfig(c)
	require.NoError(t, err)
	raw, err = db.WithLinkOnly(raw)
	require.NoError(t, err)
	p := pageFixture()
	session := &statusAdapterSession{adapterSession: newAdapterSession(p)}
	b := db.IssueSyncBinding{Provider: "notion", SourceKey: "notion:" + c.DataSourceID, RemoteID: c.DataSourceID, Config: raw}
	run, err := NewAdapter(nil, session).OpenStatus(t.Context(), b, time.Time{})
	require.NoError(t, err)
	obs, err := run.ReadStatus(t.Context(), db.IssueStatusMapping{Mapping: db.ImportMapping{ExternalID: "page:" + p.Page.ID}})
	require.NoError(t, err)
	require.Equal(t, "closed", obs.Status)
}
