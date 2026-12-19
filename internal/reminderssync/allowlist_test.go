package reminderssync

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/issuesync"
)

type allowlistFetcherFixture struct{ calls int }

func (f *allowlistFetcherFixture) ForRun(context.Context, Config) (Session, error) {
	f.calls++
	return nil, nil
}

func TestAllowlistFetcherRevocationStopsSessionOpening(t *testing.T) {
	inner := &allowlistFetcherFixture{}
	fetcher := NewAllowlistFetcher(inner, []string{"list/allowed"})

	_, err := fetcher.ForRun(t.Context(), Config{ListID: "list/revoked"})
	require.Error(t, err)
	require.True(t, issuesync.IsBlockedStatusWarning(err))
	require.Zero(t, inner.calls)

	_, err = fetcher.ForRun(t.Context(), Config{ListID: "list/allowed"})
	require.NoError(t, err)
	require.Equal(t, 1, inner.calls)
}

func TestAllowlistFetcherNilPolicyReturnsInner(t *testing.T) {
	inner := &allowlistFetcherFixture{}
	fetcher := NewAllowlistFetcher(inner, nil)
	require.Same(t, inner, fetcher)
	_, err := fetcher.ForRun(t.Context(), Config{ListID: "any-list"})
	require.NoError(t, err)
	require.Equal(t, 1, inner.calls)
}

func TestAllowlistFetcherEmptyPolicyDeniesAll(t *testing.T) {
	inner := &allowlistFetcherFixture{}
	fetcher := NewAllowlistFetcher(inner, []string{})
	_, err := fetcher.ForRun(t.Context(), Config{ListID: "any-list"})
	require.Error(t, err)
	require.True(t, issuesync.IsBlockedStatusWarning(err))
	require.Zero(t, inner.calls)
}

func TestAllowlistFetcherReconfigurationReplacesPriorGrant(t *testing.T) {
	inner := &allowlistFetcherFixture{}
	old := NewAllowlistFetcher(inner, []string{"list/old"})
	updated := NewAllowlistFetcher(old, []string{"list/new"})

	_, err := updated.ForRun(t.Context(), Config{ListID: "list/old"})
	require.Error(t, err)
	_, err = updated.ForRun(t.Context(), Config{ListID: "list/new"})
	require.NoError(t, err)
	require.Equal(t, 1, inner.calls)

	unchanged := NewAllowlistFetcher(updated, nil)
	require.Same(t, updated, unchanged)
}
