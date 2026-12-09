package main

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestEventsDisplayContribution(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	data := []byte(`{"events":[{"actor":"actor","attributed_teammate":"writer","type":"issue.updated"}]}`)
	require.NoError(t, printEventsHuman(cmd, data))
	require.Contains(t, out.String(), "actor / writer")
	out.Reset()
	require.NoError(t, printEventsAgent(cmd, data))
	require.Contains(t, out.String(), "attributed_teammate=writer")
}

func TestShowDisplayContribution(t *testing.T) {
	var response showResponseForCLI
	require.NoError(t, json.Unmarshal([]byte(`{"issue":{"uid":"issue","short_id":"abcd","title":"Review display contribution","status":"open","author":"coordinator","body":"Read the original contributor after edits and refreshes."},"comments":[{"uid":"comment-1","handle":"c:000001","author":"coordinator","teammate":"route","attributed_teammate":"writer","body":"Revised evidence from the original contributor.","edited_at":"2026-08-01T12:05:00Z"},{"uid":"comment-2","handle":"c:000002","author":"reviewer","teammate":"legacy","body":"Legacy explicit teammate remains readable."},{"uid":"comment-3","handle":"c:000003","author":"coordinator","teammate":"route","attributed_teammate":"","body":"Empty display has no contributor suffix."}]}`), &response))
	var human, agent bytes.Buffer
	require.NoError(t, printShowHuman(&human, response, "example-project", nil))
	require.NoError(t, printShowAgent(&agent, response, "example-project", "show"))
	require.Contains(t, human.String(), "coordinator / writer")
	require.NotContains(t, human.String(), "coordinator / route")
	require.Contains(t, human.String(), "reviewer / legacy")
	require.Contains(t, agent.String(), "attributed_teammate=writer")
	require.Contains(t, agent.String(), "teammate=route")

	display := "writer-1"
	empty := ""
	for _, testCase := range []struct {
		name           string
		value          *string
		wantAttributed []string
	}{
		{name: "absent"},
		{name: "empty", value: &empty, wantAttributed: []string{`attributed_teammate=""`}},
		{name: "nonempty", value: &display, wantAttributed: []string{"attributed_teammate=" + display}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := showResponseForCLI{
				Comments: []cliShowComment{{
					UID: "comment-1", Author: "coordinator", CreatedAt: "2026-11-04T12:00:00Z",
					AttributedTeammate: testCase.value,
					Teammate:           "route-worker",
				}},
			}
			var agent bytes.Buffer
			require.NoError(t, printShowAgent(&agent, response, "example-project", "show"))
			// Whole tokens keep the routing teammate from satisfying, or
			// leaking into, the contributor field.
			var attributed, routing []string
			for token := range strings.FieldsSeq(agent.String()) {
				switch {
				case strings.HasPrefix(token, "attributed_teammate="):
					attributed = append(attributed, token)
				case strings.HasPrefix(token, "teammate="):
					routing = append(routing, token)
				}
			}
			require.Equal(t, testCase.wantAttributed, attributed)
			require.Equal(t, []string{"teammate=route-worker"}, routing)
		})
	}
}
