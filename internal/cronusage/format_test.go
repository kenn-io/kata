package cronusage

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
	"hegel.dev/go/hegel"
)

func TestFormatAmounts(t *testing.T) {
	for _, tc := range []struct {
		value int64
		mode  usageAmountMode
		want  string
	}{
		{0, usageRounded, "$0.00"}, {1, usageRounded, "<$0.01"}, {4999, usageRounded, "<$0.01"}, {5000, usageRounded, "$0.01"},
		{9999, usageLowerBound, "$0.009999"}, {15000, usageLowerBound, "$0.01"}, {15000, usagePartialDetail, "$0.015"}, {999999, usageRounded, "$1.00"},
	} {
		require.Equal(t, tc.want, usageAmount(tc.value, false, tc.mode))
	}
	u := generated.RunUsage{State: generated.RunUsageStatePartial, CostMicrodollars: new(int64(15000)), Estimated: true, Sessions: []generated.RunSession{{State: generated.RunSessionStatePriced}, {State: generated.RunSessionStateNotFound}}}
	require.Equal(t, "~$0.01+ (1 of 2 sessions not priced)", Total(u))
	require.Equal(t, "not in AgentsView yet", Session(u.Sessions[1], true))
}

func TestValidateResponse(t *testing.T) {
	u := generated.RunUsage{RunUID: "fixture", FetchedAt: time.Now(), Sessions: []generated.RunSession{}, State: generated.RunUsageStateNoSessions}
	require.NoError(t, Validate(u))
	u.RunUID = ""
	require.EqualError(t, Validate(u), "invalid cron usage response")
	u.State = "future"
	require.EqualError(t, Validate(u), "unsupported cron usage state")
	u.State = generated.RunUsageStateUnknown
	u.RunUID = "fixture"
	u.Sessions = []generated.RunSession{{Agent: "fixture", SessionID: "fixture", State: "future"}}
	require.Error(t, u.Validate())
	require.EqualError(t, Validate(u), "unsupported cron session usage state")
}

func TestRecordedCostIsExact(t *testing.T) {
	for _, tc := range []struct {
		cost int64
		want string
	}{{0, "0.00 USD"}, {1, "0.000001 USD"}, {41250, "0.04125 USD"}, {1000000, "1.00 USD"}, {1234000, "1.234 USD"}} {
		require.Equal(t, tc.want, RecordedCost(tc.cost, "USD"))
	}
}

func TestRecordedCostPreservesMicrosProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		cost := hegel.Draw(ht, hegel.Integers[int64](0, math.MaxInt64))
		value, ok := strings.CutSuffix(RecordedCost(cost, "USD"), " USD")
		require.True(ht, ok)
		whole, fraction, ok := strings.Cut(value, ".")
		require.True(ht, ok)
		require.GreaterOrEqual(ht, len(fraction), 2)
		require.LessOrEqual(ht, len(fraction), 6)
		units, err := strconv.ParseInt(whole, 10, 64)
		require.NoError(ht, err)
		micros, err := strconv.ParseInt(fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
		require.NoError(ht, err)
		require.Equal(ht, cost, units*1000000+micros)
	}, hegel.WithTestCases(2000), hegel.WithDatabase(t.TempDir()))
}

func TestMatchesSessions(t *testing.T) {
	summary := generated.SummaryResponse{Sessions: []generated.SessionResponse{{Agent: "claude", SessionID: "session-1"}, {Agent: "codex", SessionID: "session-2"}}}
	priced := []generated.RunSession{{Agent: "claude", SessionID: "session-1"}, {Agent: "codex", SessionID: "session-2"}}
	require.True(t, MatchesSessions(summary, generated.RunUsage{Sessions: priced}))
	for name, edit := range map[string]func(*generated.RunUsage){
		"agent":      func(u *generated.RunUsage) { u.Sessions[0].Agent = "codex" },
		"full id":    func(u *generated.RunUsage) { u.Sessions[0].SessionID = "session-99" },
		"order":      func(u *generated.RunUsage) { slices.Reverse(u.Sessions) },
		"count":      func(u *generated.RunUsage) { u.Sessions = u.Sessions[:1] },
		"incomplete": func(u *generated.RunUsage) { u.SessionsIncomplete = true },
	} {
		t.Run(name, func(t *testing.T) {
			usage := generated.RunUsage{Sessions: slices.Clone(priced)}
			edit(&usage)
			require.False(t, MatchesSessions(summary, usage))
		})
	}
	summary.SessionsIncomplete = new(true)
	require.True(t, MatchesSessions(summary, generated.RunUsage{Sessions: priced, SessionsIncomplete: true}))
}
