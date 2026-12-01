package httpurl

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRetryAfterWait(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		value string
		wait  time.Duration
		valid bool
	}{
		{"-9223372037", 0, false},
		{"-1", 0, false},
		{"0", 0, true},
		{"3600", time.Hour, true},
		{"9223372037", time.Duration(1<<63 - 1), true},
		{"18446744073709551615", time.Duration(1<<63 - 1), true},
		{"-18446744073709551615", 0, false},
		{now.Add(2 * time.Hour).Format(http.TimeFormat), 2 * time.Hour, true},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
		{"", 0, false},
		{"garbage", 0, false},
	} {
		t.Run(tt.value, func(t *testing.T) {
			wait, valid := RetryAfterWait(tt.value, now)
			require.Equal(t, tt.wait, wait)
			require.Equal(t, tt.valid, valid)
		})
	}
}
