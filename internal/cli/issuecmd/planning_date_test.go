package issuecmd

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

var planningDateCommands = map[string]string{"deadline": "deadline_on", "schedule": "scheduled_on"}

// The daemon owns the date rules, so the command sends the value as typed and
// reports a refusal as bad input.
func TestPlanningDateLeavesValidationToTheDaemon(t *testing.T) {
	for command, key := range planningDateCommands {
		t.Run(command, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondMetadataPatch(d, fakeIssue("aaa1", "planned").Issue)
			assert.Equal(t, "meta set example-project#aaa1 "+key+" rev-1\n", d.Output("--as", "worker", command, "aaa1", "2026-09-01T16:30:00Z"))
			request, patch := metadataPatch(t, d, "aaa1")
			assert.JSONEq(t, `{"actor":"worker","patch":{"`+key+`":"2026-09-01T16:30:00Z"}}`, string(request.Body))
			assert.Empty(t, request.Header.Get("If-Match"), "without --if-match the last write wins")
			assert.Nil(t, patch.Body.Guard)

			d = newBoundFakeDaemon(t)
			respondError(d, "POST "+fakeIssuesPath+"/aaa1/metadata", http.StatusBadRequest,
				api.ErrorBody{Code: "invalid_metadata_value", Message: "numeric offsets are not supported"})
			_, _, err := d.Run(command, "aaa1", "2026-09-01T09:30:00-07:00")
			ce := clitest.RequireCLIError(t, err, cli.ExitValidation)
			assert.Equal(t, cli.KindValidation, ce.Kind)
			assert.Equal(t, "invalid_metadata_value: numeric offsets are not supported", ce.Message)
		})
	}
}

func TestPlanningDateHonorsIfMatch(t *testing.T) {
	for command := range planningDateCommands {
		t.Run(command, func(t *testing.T) {
			d := newBoundFakeDaemon(t)
			respondError(d, "POST "+fakeIssuesPath+"/aaa1/metadata", http.StatusPreconditionFailed,
				api.ErrorBody{Code: "revision_conflict", Message: "issue changed"})
			_, _, err := d.Run(command, "--if-match", "rev-99", "aaa1", "2026-09-01")
			ce := clitest.RequireCLIError(t, err, cli.ExitConfirm)
			assert.Equal(t, cli.KindConfirm, ce.Kind)
			assert.Contains(t, ce.Message, "revision conflict")
			request, _ := metadataPatch(t, d, "aaa1")
			assert.Equal(t, `"rev-99"`, request.Header.Get("If-Match"))

			d = newBoundFakeDaemon(t)
			respondMetadataPatch(d, fakeIssue("aaa1", "planned").Issue)
			d.Output(command, "--if-match", "1", "aaa1", "2026-09-01")
			request, _ = metadataPatch(t, d, "aaa1")
			assert.Equal(t, `"rev-1"`, request.Header.Get("If-Match"))
		})
	}
}
