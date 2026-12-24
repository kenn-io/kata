package commands

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli/clitest"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemon/sweep"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv"
)

// A configured native job creates ordinary children and exact inbox requests through the daemon.
func TestCronRecurringChildrenContract(t *testing.T) {
	t.Setenv("KATA_AUTHOR", "operator")
	env := testenv.New(t)
	project, e := env.DB.CreateProject(t.Context(), "recurring-project")
	require.NoError(t, e)
	parent, _, e := env.DB.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Ongoing review", Author: "operator"})
	require.NoError(t, e)
	execute := func(args []string, input string) []byte {
		t.Helper()
		clitest.ResetFlags(t)
		root := clitest.NewRootCmd()
		var out, diagnostics bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&diagnostics)
		root.SetIn(strings.NewReader(input))
		root.SetContext(clitest.ContextWithBaseURL(t.Context(), env.URL))
		root.SetArgs(append([]string{"--project", "recurring-project", "--json"}, args...))
		require.NoError(t, root.Execute(), diagnostics.String())
		return out.Bytes()
	}
	request := fmt.Sprintf(`{"name":"Review every two hours","definition":{"version":1,"kind":"job","enabled":true,"trigger":{"kind":"interval","interval_seconds":7200},"action":{"kind":"notify","recipient":"operator/consumer"},"issue":{"kind":"per-run","parent_uid":%q,"title":"Review service"},"overlap":"allow","catchup":"latest"}}`, parent.UID)
	raw := execute([]string{"cron", "job", "create", "--file", "-"}, request)
	var response struct {
		Job db.CronJob `json:"job"`
	}
	require.NoError(t, json.Unmarshal(raw, &response))
	require.NotEmpty(t, response.Job.UID)
	parent, e = env.DB.IssueByID(t.Context(), parent.ID)
	require.NoError(t, e)
	var values map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(parent.Metadata), &values))
	var progress cron.RecurringProgress
	require.NoError(t, json.Unmarshal(values["cron.progress."+response.Job.UID], &progress))
	sweep := sweep.NewDueNotificationSweeper(env.DB, httpd.NewEventPublisher(httpd.NewEventBroadcaster(), nil), "UTC")
	now := progress.Anchor.Add(2 * time.Hour)
	require.NoError(t, sweep.RunOnce(t.Context(), now))
	children, e := env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, e)
	require.Len(t, children, 2)
	var child db.Issue
	for _, issue := range children {
		if issue.ID != parent.ID {
			child = issue
		}
	}
	inboxRefs := func() []string {
		t.Helper()
		var inbox struct {
			Requests []struct {
				Ref string `json:"ref"`
			} `json:"requests"`
		}
		require.NoError(t, json.Unmarshal(execute([]string{"inbox", "--for", "operator/consumer"}, ""), &inbox))
		refs := make([]string, 0, len(inbox.Requests))
		for _, request := range inbox.Requests {
			refs = append(refs, request.Ref)
		}
		return refs
	}
	require.Equal(t, []string{child.ShortID}, inboxRefs())
	execute([]string{"notify", child.ShortID, "--to", "operator/consumer", "--clear"}, "")
	require.NoError(t, sweep.RunOnce(t.Context(), now))
	require.Empty(t, inboxRefs())
	require.NoError(t, sweep.RunOnce(t.Context(), now.Add(2*time.Hour)))
	children, e = env.DB.ListIssues(t.Context(), db.ListIssuesParams{ProjectID: project.ID})
	require.NoError(t, e)
	require.Len(t, children, 3)
	nextRefs := inboxRefs()
	require.Len(t, nextRefs, 1)
	require.NotEqual(t, child.ShortID, nextRefs[0])
	parent, e = env.DB.IssueByID(t.Context(), parent.ID)
	require.NoError(t, e)
	require.Equal(t, "open", parent.Status)
}
