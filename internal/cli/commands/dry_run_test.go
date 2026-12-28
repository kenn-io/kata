package commands

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/guidecmd"
	"go.kenn.io/kata/internal/cli/issuecmd"
	"go.kenn.io/kata/internal/cli/setupcmd"
)

func TestResolveDryRunFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    bool
		wantErr bool
	}{
		{name: "canonical", args: []string{"--dry-run"}, want: true},
		{name: "legacy", args: []string{"--dry"}, want: true},
		{name: "equal true", args: []string{"--dry-run=true", "--dry=true"}, want: true},
		{name: "equal false", args: []string{"--dry-run=false", "--dry=false"}},
		{name: "conflict", args: []string{"--dry-run=false", "--dry=true"}, wantErr: true},
		{name: "conflict reverse", args: []string{"--dry=true", "--dry-run=false"}, wantErr: true},
		{name: "repeated same true", args: []string{"--dry-run", "--dry-run=true"}, want: true},
		{name: "repeated same false", args: []string{"--dry-run=false", "--dry-run=false"}},
		{name: "repeated mixed", args: []string{"--dry-run=false", "--dry-run=true"}, wantErr: true},
		{name: "repeated mixed reverse", args: []string{"--dry-run=true", "--dry-run=false"}, wantErr: true},
		{name: "legacy mixed", args: []string{"--dry", "--dry=false"}, wantErr: true},
		{name: "invalid canonical", args: []string{"--dry-run=maybe"}, wantErr: true},
		{name: "invalid legacy", args: []string{"--dry=maybe"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			var got bool
			cli.RegisterDryRunFlags(cmd, &got, "")
			err := cmd.ParseFlags(tc.args)
			if tc.wantErr {
				require.Error(t, err)
				if tc.name == "conflict" || tc.name == "repeated mixed" {
					require.ErrorContains(t, err, "all occurrences of --dry-run and --dry must agree")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDryRunHelpBooleanValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"close", issuecmd.NewCloseCmd()},
		{"move", issuecmd.NewMoveCmd()},
		{"instructions install", guidecmd.NewAgentInstructionsActionCmd("install")},
		{"instructions uninstall", guidecmd.NewAgentInstructionsActionCmd("uninstall")},
		{"native install", setupcmd.NewNativeAgentHooksMutationCmd(false)},
		{"native uninstall", setupcmd.NewNativeAgentHooksMutationCmd(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, tc.cmd.Flags().FlagUsages(), "--dry-run[=true|false]")
			require.NotContains(t, tc.cmd.Flags().FlagUsages(), "--dry ")
			require.True(t, tc.cmd.Flags().Lookup("dry").Hidden)
			require.NoError(t, tc.cmd.ParseFlags([]string{"--dry-run", "false"}))
			require.Equal(t, []string{"false"}, tc.cmd.Flags().Args())
		})
	}
}
