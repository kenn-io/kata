package tuiclient

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkAttention_WireDecodesFromOrdinaryListRow(t *testing.T) {
	var resp struct {
		Issues []Issue `json:"issues"`
	}
	body := `{"issues":[{"short_id":"abc4","status":"open","metadata":{"scheduled_on":"2026-11-02","work.attention":"stuck","work.attention_msg":"blocked"}}]}`
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	level, msg := resp.Issues[0].WorkAttention()
	assert.Equal(t, "stuck", level)
	assert.Equal(t, "blocked", msg)
	assert.Equal(t, "2026-11-02", resp.Issues[0].ScheduledOn())
}
