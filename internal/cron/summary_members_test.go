package cron

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Stores decide whether a project requires cron_run_summary_v2 from the
// presence of top-level summary members. That decision is exact only while
// every structured member is one of these five and each one alone makes a
// summary v2. A new summary member must update this list and the stores'
// classification together.
var structuredSummaryMembers = map[string]string{
	"reason":  `"agent_quota"`,
	"trigger": `"scheduled"`,
	"usage":   `{"model":"model-large"}`,
	"steps":   `[]`,
	"log_ref": `"https://logs.daemon.example/runs/1"`,
}

func TestSummaryMembersAreV1OrStructured(t *testing.T) {
	v1 := map[string]bool{"version": true, "message": true, "input_tokens": true, "output_tokens": true}
	summary := reflect.TypeFor[Summary]()
	for i := range summary.NumField() {
		name, _, _ := strings.Cut(summary.Field(i).Tag.Get("json"), ",")
		_, structured := structuredSummaryMembers[name]
		require.True(t, v1[name] != structured, "summary member %q must be exactly one of v1 or structured", name)
	}
	for name, value := range structuredSummaryMembers {
		parsed, err := ParseSummary([]byte(`{"version":1,"` + name + `":` + value + `}`))
		require.NoError(t, err, name)
		require.True(t, parsed.UsesV2(), "%s alone must require v2", name)
	}
	parsed, err := ParseSummary([]byte(`{"version":1,"message":"reason: timeout","input_tokens":1,"output_tokens":2}`))
	require.NoError(t, err)
	require.False(t, parsed.UsesV2())
}
