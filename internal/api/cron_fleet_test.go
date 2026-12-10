package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/humatest"
	"github.com/stretchr/testify/require"
)

// Contract: a query that does not parse strictly is rejected instead of
// dropping the malformed pair and widening the read.
func TestCronFleetMalformedQueryRejected(t *testing.T) {
	for _, tc := range []struct {
		raw string
		in  huma.Resolver
	}{
		{"project_ids=1&project_ids=%ZZ", &AllCronJobsRequest{}},
		{"project_ids=1&project_ids=%ZZ", &AllCronRunsRequest{}},
		{"status=failed%ZZ", &ListCronJobsRequest{}},
		{"status=failed%ZZ", &CronRunsRequest{}},
		// Hegel shrank a silently dropped restriction to a lone semicolon.
		{"project_ids=1&status=;", &AllCronRunsRequest{}},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cron/runs", nil)
		req.URL.RawQuery = tc.raw
		ctx := humatest.NewContext(&huma.Operation{}, req, httptest.NewRecorder())
		require.NotEmptyf(t, tc.in.Resolve(ctx), "%T %s", tc.in, tc.raw)
	}
}
