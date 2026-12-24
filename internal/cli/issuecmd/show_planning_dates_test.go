package issuecmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestShowPlanningDatesJSON(t *testing.T) {
	d := newBoundFakeDaemon(t)
	d.Respond("GET "+fakeIssuePathIn(fakeProjectID, "abc4")+"/planning-dates", api.IssuePlanningDatesResponse{Body: api.IssuePlanningDates{ProjectID: fakeProjectID, IssueUID: fakeUID("abc4"), Revision: 3}})
	require.JSONEq(t, `{"kata_api_version":1,"project_id":7,"issue_uid":"`+fakeUID("abc4")+`","revision":3,"scheduled_on":null,"deadline_on":null}`,
		d.Output("show", "abc4", "--planning-dates", "--json"))
}

func TestShowPlanningDatesRequiresJSON(t *testing.T) {
	_, _, err := clitest.NewFakeDaemon(t).Run("show", "abc4", "--planning-dates")
	require.Contains(t, clitest.RequireCLIError(t, err, cli.ExitUsage).Message, "--planning-dates requires --json")
}
