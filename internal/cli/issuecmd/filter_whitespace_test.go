package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
)

func TestFilterFlagsTrimSurroundingWhitespace(t *testing.T) {
	t.Run("list --owner", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		d.Respond("GET /api/v1/projects/7/issues", api.ListIssuesResponse{})
		d.Respond("GET /api/v1/issues", api.ListIssuesResponse{})

		d.Output("--json", "list", "--owner", " alice ")
		assert.Equal(t, "alice", d.Request("GET", "/api/v1/projects/7/issues").Query.Get("owner"))
	})

	t.Run("ready --owner", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		d.Respond("GET /api/v1/projects/7/ready", api.ReadyResponse{})

		d.Output("ready", "--owner", " alice ")
		assert.Equal(t, "alice", d.Request("GET", "/api/v1/projects/7/ready").Query.Get("owner"))
	})

	t.Run("next --owner", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		d.Respond("GET /api/v1/projects/7/ready", api.ReadyResponse{})

		d.Output("next", "--owner", " alice ")
		assert.Equal(t, "alice", d.Request("GET", "/api/v1/projects/7/ready").Query.Get("owner"))
	})

	t.Run("audit closes --actor and --reason", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		respondAudit(d)

		d.Output("audit", "closes", "--actor", " alice ", "--reason", " wontfix ")
		q := d.Request("GET", "/api/v1/audit/closes").Query
		assert.Equal(t, "alice", q.Get("actor"))
		assert.Equal(t, "wontfix", q.Get("reason"))
	})

	t.Run("digest --actor", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		d.Respond("GET /api/v1/projects/7/digest", api.DigestResponse{})

		d.Output("--json", "digest", "--since", "24h", "--actor", " alice ", "--actor", "   ")
		assert.Equal(t, []string{"alice"}, d.Request("GET", "/api/v1/projects/7/digest").Query["actor"])
	})

	t.Run("events --type and --exclude-type", func(t *testing.T) {
		d := newBoundFakeDaemon(t)
		d.Respond("GET /api/v1/projects/7/events", map[string]any{"events": []any{}})

		d.Output("--json", "events", "--type", " issue. ", "--exclude-type", " cron.run. ")
		q := d.Request("GET", "/api/v1/projects/7/events").Query
		assert.Equal(t, []string{"issue."}, q["type"])
		assert.Equal(t, []string{"cron.run."}, q["exclude_type"])
	})
}
