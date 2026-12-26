package issuecmd

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// Another writer picks these names, so the terminal must never see their
// control characters: here one sets the window title and one clears the screen.
func TestHumanOutputStripsControlsFromNames(t *testing.T) {
	const hostile = `mal\u001b]0;owned\u0007lo\u001b[2Jry\u009b\u202e`
	tests := []struct {
		name, body, want string
		print            func(*cobra.Command, []byte) error
	}{
		{
			name: "events",
			body: `{"events":[{"event_id":1,"type":"issue.created","project_id":1,"issue_short_id":"abc4","actor":"` + hostile + `","created_at":"now"}]}`,
			want: "by mallory  now",
			print: func(cmd *cobra.Command, bs []byte) error {
				return printEventsHuman(cmd, bs, eventsPollOptions{})
			},
		},
		{
			name:  "audit closes",
			body:  `{"rows":[{"time":"now","actor":"` + hostile + `","issue":"abc4","reason":"done"}]}`,
			want:  "now                   mallory       abc4",
			print: printAuditClosesTable,
		},
		{
			name: "assign",
			body: `{"issue":{"short_id":"abc4","owner":"` + hostile + `"},"changed":true}`,
			want: "abc4 assigned to mallory\n",
			print: func(cmd *cobra.Command, bs []byte) error {
				return printAssignMutation(cmd, bs, false, "")
			},
		},
		{
			name: "claim",
			body: `{"issue":{"short_id":"abc4","owner":"me"},"previous_owner":"` + hostile + `","changed":true}`,
			want: "(was: mallory)\n",
			print: func(cmd *cobra.Command, bs []byte) error {
				return printClaimMutation(cmd, bs, "")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			cli.Flags.Mode = cli.OutputHuman
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			require.NoError(t, tc.print(cmd, []byte(tc.body)))
			assert.Contains(t, out.String(), tc.want)
			assert.NotContains(t, out.String(), "\x1b")
			assert.NotContains(t, out.String(), "\u009b")
			assert.NotContains(t, out.String(), "\u202e")
		})
	}
}
