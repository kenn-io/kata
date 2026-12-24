package commands

import (
	"fmt"
	"testing"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// Help examples are copied verbatim by agents, so every advertised kata
// command must still parse: the subcommand exists, the flags exist, and the
// positional argument count is accepted. Nothing is executed.
func TestHelpExamplesParse(t *testing.T) {
	root := clitest.NewRootCmd()
	walkVisibleHelp(root, func(cmd *cobra.Command) {
		for i, source := range []string{cmd.Long, cmd.Example} {
			lines, err := clitest.HelpCommandLines(source, i == 0)
			if err != nil {
				t.Errorf("%s: %v", cmd.CommandPath(), err)
				continue
			}
			for _, line := range lines {
				if err := validateHelpCommand(line); err != nil {
					t.Errorf("%s: %q: %v", cmd.CommandPath(), line, err)
				}
			}
		}
	})
	// Only full quickstart output lists commands on their own lines; the
	// contract and compact guidance embed them in prose and DOT labels.
	out, _, err := clitest.ExecuteRootCapture(t, t.Context(), "quickstart")
	if err != nil {
		t.Fatal(err)
	}
	lines, err := clitest.HelpCommandLines(out, true)
	if err != nil || len(lines) == 0 {
		t.Fatalf("quickstart commands: %v, %v", lines, err)
	}
	for _, line := range lines {
		if err := validateHelpCommand(line); err != nil {
			t.Errorf("quickstart: %q: %v", line, err)
		}
	}
}

// Keeps TestHelpExamplesParse from passing vacuously. The first case is the
// stale close-help advice this check found.
func TestValidateHelpCommandRejectsStaleExamples(t *testing.T) {
	for _, line := range []string{
		`kata edit abc4 --label needs-review`,
		`kata meta made-up`,
		`kata unassign abc4 --expect-owner your actor`,
		`kata comment abc4 -m "unfinished`,
	} {
		if err := validateHelpCommand(line); err == nil {
			t.Errorf("accepted stale example: %s", line)
		}
	}
	for _, line := range []string{
		`kata close abc4 --done -m "a message with  # and > inside"  # note`,
		`kata openapi --format yaml > openapi.yaml`,
	} {
		if err := validateHelpCommand(line); err != nil {
			t.Errorf("rejected valid example %s: %v", line, err)
		}
	}
}

// kataCommandGroups is keyed by command name, so a new or renamed command
// would otherwise fall into an "Additional Commands" section.
func TestHelpTopLevelCommandsHaveGroups(t *testing.T) {
	for _, cmd := range clitest.NewRootCmd().Commands() {
		if cmd.IsAvailableCommand() && cmd.GroupID == "" {
			t.Errorf("%s has no help group in kataCommandGroups", cmd.Name())
		}
	}
}

func TestKataGlobalFlags(t *testing.T) {
	root := &cobra.Command{Use: "kata"}
	root.PersistentFlags().Bool("agent", false, "")
	root.PersistentFlags().BoolP("quiet", "q", false, "")
	root.PersistentFlags().String("project", "", "")
	root.PersistentFlags().String("internal", "", "")
	if err := root.PersistentFlags().MarkHidden("internal"); err != nil {
		t.Fatal(err)
	}
	child := &cobra.Command{Use: "create"}
	root.AddCommand(child)
	if got, want := cli.KataGlobalFlags(child), "--agent, --project <string>, -q/--quiet"; got != want {
		t.Fatalf("kataGlobalFlags = %q, want %q", got, want)
	}
}

func walkVisibleHelp(cmd *cobra.Command, visit func(*cobra.Command)) {
	if cmd.Hidden {
		return
	}
	visit(cmd)
	for _, child := range cmd.Commands() {
		walkVisibleHelp(child, visit)
	}
}

func validateHelpCommand(line string) error {
	argv, err := clitest.SplitHelpWords(line)
	if err != nil {
		return err
	}
	if len(argv) == 0 || argv[0] != "kata" {
		return fmt.Errorf("expected kata command")
	}
	root := clitest.NewRootCmd()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	cmd, rest, err := root.Find(argv[1:])
	if err != nil {
		return err
	}
	cmd.InitDefaultHelpFlag()
	if err := cmd.ParseFlags(rest); err != nil {
		return err
	}
	args := cmd.Flags().Args()
	// Find stops at the deepest known command, leaving a mistyped
	// subcommand as a positional argument of a non-runnable parent.
	if (!cmd.Runnable() || cmd == root) && len(args) > 0 {
		return fmt.Errorf("unresolved command path: %v", args)
	}
	if err := cmd.ValidateArgs(args); err != nil {
		return err
	}
	// An advertised command must also carry every flag it requires.
	return cmd.ValidateRequiredFlags()
}
