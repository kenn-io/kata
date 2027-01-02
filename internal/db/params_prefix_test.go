package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventTypeFilterNormalizedPrefixRanges(t *testing.T) {
	t.Run("empty prefixes", func(t *testing.T) {
		f := EventTypeFilter{ExcludePrefixes: []string{"cron."}}
		require.Nil(t, f.NormalizedPrefixRanges())
	})

	t.Run("sorts and prunes redundant sub-prefixes", func(t *testing.T) {
		f := EventTypeFilter{
			Prefixes: []string{"issue.closed", "cron.run.", "issue.", "issue.closed", "cron.run.failed"},
		}
		got := f.NormalizedPrefixRanges()
		require.Equal(t, []PrefixRange{
			{Lower: "cron.run.", Upper: "cron.run/", HasUpper: true},
			{Lower: "issue.", Upper: "issue/", HasUpper: true},
		}, got)
	})

	t.Run("drops prefixes shadowed by exclusions", func(t *testing.T) {
		f := EventTypeFilter{
			Prefixes:        []string{"issue.commented", "issue.closed", "cron.run."},
			ExcludePrefixes: []string{"issue.comment"},
		}
		got := f.NormalizedPrefixRanges()
		require.Equal(t, []PrefixRange{
			{Lower: "cron.run.", Upper: "cron.run/", HasUpper: true},
			{Lower: "issue.closed", Upper: "issue.closee", HasUpper: true},
		}, got)

		shadowedAll := EventTypeFilter{
			Prefixes:        []string{"issue.commented", "issue.closed"},
			ExcludePrefixes: []string{"issue."},
		}
		require.Empty(t, shadowedAll.NormalizedPrefixRanges())
	})

	t.Run("utf8 boundaries skip surrogates and max rune", func(t *testing.T) {
		surrogateEdge := "a" + string(rune(0xD7FF))
		ranges := (EventTypeFilter{Prefixes: []string{surrogateEdge}}).NormalizedPrefixRanges()
		require.Len(t, ranges, 1)
		require.True(t, ranges[0].HasUpper)
		require.Equal(t, "a"+string(rune(0xE000)), ranges[0].Upper)
		require.Less(t, surrogateEdge+"z", ranges[0].Upper)

		trailingMax := "a" + string(rune(0x10FFFF))
		ranges = (EventTypeFilter{Prefixes: []string{trailingMax}}).NormalizedPrefixRanges()
		require.Len(t, ranges, 1)
		require.True(t, ranges[0].HasUpper)
		require.Equal(t, "b", ranges[0].Upper)
		require.Less(t, trailingMax+"z", ranges[0].Upper)

		allMax := strings.Repeat(string(rune(0x10FFFF)), 2)
		ranges = (EventTypeFilter{Prefixes: []string{allMax}}).NormalizedPrefixRanges()
		require.Len(t, ranges, 1)
		require.False(t, ranges[0].HasUpper)
		require.Empty(t, ranges[0].Upper)
	})
}

func TestEventQueryIncludesDepartures(t *testing.T) {
	require.True(t, EventQueryIncludesDepartures(EventsAfterParams{ProjectID: 1}))
	require.True(t, EventQueryIncludesDepartures(EventsAfterParams{Types: []string{"issue.moved"}}))
	require.False(t, EventQueryIncludesDepartures(EventsAfterParams{Types: []string{"issue.closed"}}))
	require.True(t, EventQueryIncludesDepartures(EventsAfterParams{TypeFilter: EventTypeFilter{Prefixes: []string{"issue."}}}))
	require.True(t, EventQueryIncludesDepartures(EventsAfterParams{TypeFilter: EventTypeFilter{Prefixes: []string{"issue.moved"}}}))
	require.False(t, EventQueryIncludesDepartures(EventsAfterParams{TypeFilter: EventTypeFilter{Prefixes: []string{"cron.run."}}}))
	require.False(t, EventQueryIncludesDepartures(EventsAfterParams{TypeFilter: EventTypeFilter{ExcludePrefixes: []string{"issue.moved"}}}))
	require.False(t, EventQueryIncludesDepartures(EventsAfterParams{TypeFilter: EventTypeFilter{
		Prefixes:        []string{"issue."},
		ExcludePrefixes: []string{"issue.moved"},
	}}))
}
