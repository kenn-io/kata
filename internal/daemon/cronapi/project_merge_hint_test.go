package cronapi_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/daemontest"
)

func TestMergeProject_CronRepairHintUsesSourceID(t *testing.T) {
	env, source, job, _ := deliveryHTTPFixture(t)
	_, err := env.DB.RenameProject(t.Context(), source.ID, "review notes")
	require.NoError(t, err)
	target := daemontest.SeedProject(t, env, "target")
	for key, command := range map[string]string{ // #nosec G101 -- cron.passover keys map to CLI commands, not credentials.
		"cron.passover":            "kata cron resume",
		"cron.passover." + job.UID: "kata cron job resume " + job.UID,
	} {
		_, err := env.DB.ExecContext(t.Context(), `UPDATE projects SET metadata=$1 WHERE id=$2`, fmt.Sprintf(`{"%s":{"version":1}}`, key), source.ID)
		require.NoError(t, err)
		status, body := daemontest.CronHTTP(t, env, http.MethodPost, fmt.Sprintf("/api/v1/projects/%d/merge", target.ID), map[string]any{
			"source_project_id": source.ID, "actor": "tester",
		})
		envelope := daemontest.AssertAPIError(t, status, body, 409, "project_merge_cron_passover")
		assert.Contains(t, envelope.Error.Hint, fmt.Sprintf("%s --discard-missed --project id:%d,", command, source.ID))
	}
}
