package httpurl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTimeoutForRaisesOnlyRemoteBudgets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		baseURL string
		in      time.Duration
		want    time.Duration
	}{
		{"https://hub.example", 5 * time.Second, 11 * time.Second},
		{"https://hub.example", 30 * time.Second, 30 * time.Second},
		{"https://hub.example", 0, 0},
		{"http://127.0.0.1:7777", 5 * time.Second, 5 * time.Second},
		{"http://localhost:7777", 5 * time.Second, 5 * time.Second},
		{"http://[::1]:7777", 5 * time.Second, 5 * time.Second},
		{"http://kata.invalid", 5 * time.Second, 5 * time.Second},
		{"", 5 * time.Second, 5 * time.Second},
	} {
		assert.Equal(t, tc.want, TimeoutFor(tc.baseURL, tc.in), "%s %s", tc.baseURL, tc.in)
	}
}
