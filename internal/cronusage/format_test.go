package cronusage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/pkg/client/generated"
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
