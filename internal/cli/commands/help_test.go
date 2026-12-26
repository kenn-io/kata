package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentguide"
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
				if err := clitest.ValidateHelpCommand(line); err != nil {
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
		if err := clitest.ValidateHelpCommand(line); err != nil {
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
		if err := clitest.ValidateHelpCommand(line); err == nil {
			t.Errorf("accepted stale example: %s", line)
		}
	}
	for _, line := range []string{
		`kata close abc4 --done -m "a message with  # and > inside"  # note`,
		`kata openapi --format yaml > openapi.yaml`,
	} {
		if err := clitest.ValidateHelpCommand(line); err != nil {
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

func TestAgentWorkflowHelpFollowsContract(t *testing.T) {
	help := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--help"))
	_, workflow, found := strings.Cut(help, "Agent workflow (add --agent to each command):\n")
	require.True(t, found, "root help must include the agent workflow")
	require.True(t, strings.HasPrefix(workflow, "  kata agent setup "))
	workflow, _, found = strings.Cut(workflow, "Full agent contract:")
	require.True(t, found, "the workflow must link to the full contract")

	for _, surface := range []string{workflow, agentguide.Contract} {
		assert.Contains(t, surface, `kata search "<one or two distinctive words>" --agent`)
		assert.Contains(t, surface, `--test "<command>" --agent`)
	}

	// Valid commands can still fall outside the short workflow. Check every
	// advertised command against the contract, including nested command paths.
	commands, err := clitest.HelpCommandLines(workflow, true)
	require.NoError(t, err)
	require.NotEmpty(t, commands, "workflow must advertise commands")
	for _, command := range commands {
		argv, err := clitest.SplitHelpWords(command)
		require.NoError(t, err)
		cmd, _, err := clitest.NewRootCmd().Find(argv[1:])
		require.NoError(t, err)
		if cmd.CommandPath() != "kata agent setup" {
			assert.Contains(t, agentguide.Contract, cmd.CommandPath(), "workflow command must appear in the short contract")
		}
	}

	// Prose can mention metadata without adding a command.
	assert.NotContains(t, workflow, "work.attention")
}

// The team and project-access commands belong to the administration group,
// which the root help renders for agents that rarely need it. Their help text
// and examples are validated with every other command by TestHelpExamplesParse.
func TestAgentFriendlyHelpGroupsAdministrationCommands(t *testing.T) {
	root := clitest.NewRootCmd()
	for _, path := range [][]string{{"teams"}, {"federation"}} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("find %v command: %v", path, err)
		}
		if cmd.GroupID != "admin" {
			t.Errorf("%v GroupID = %q, want %q", path, cmd.GroupID, "admin")
		}
	}
	if !root.ContainsGroup("admin") {
		t.Error("root command does not define the admin command group")
	}
	rootHelp := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--help"))
	if !strings.Contains(rootHelp, "Administer (rarely needed by agents):") {
		t.Error("root help does not render the admin command group")
	}
}

// Product contract: every CLI guide says comments carry findings,
// keeps live status in work.attention_msg, corrects a comment by editing it,
// treats an open, unmerged PR as unfinished, and passes comment text through a
// quoted heredoc whose terminator ends stdin.
func TestGuidesSayCommentsCarryFindings(t *testing.T) {
	guides := map[string]string{}
	for _, format := range []string{"human", "agent", "contract"} {
		clitest.ResetFlags(t)
		out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "quickstart", "--format", format)
		guides["quickstart "+format] = string(out)
	}
	for name, text := range guides {
		beforeClaim, _, found := strings.Cut(text, "kata claim <ref>")
		require.True(t, found, name)
		assert.Contains(t, beforeClaim, "without its conversation history or brief", name)
		assert.Contains(t, beforeClaim, "kata brief <ref> --agent", name)
		assert.Contains(t, text, "kata meta set <ref> work.attention_msg \"<what remains>\"", name)
		assert.Contains(t, text, "leave the issue open, update work.attention and work.attention_msg", name)
		assert.Contains(t, text, "kata label add <ref> needs-review", name)
		assert.Contains(t, text, "kata comment edit", name)
		assert.Contains(t, text, "kata meta set <ref> work.pr_url <url>", name)
		assert.Contains(t, text, "--pr <url>", name)
		assert.Contains(t, text, "not merged", name)
		if name != "quickstart contract" {
			clitest.AssertClosedBodyStdinHeredoc(t, name, text)
		}
	}
	t.Run("contract heredoc", func(t *testing.T) {
		bash, err := exec.LookPath("bash")
		if err != nil {
			t.Skip("bash unavailable")
		}
		output := guides["quickstart contract"]
		start := strings.Index(output, "kata comment <ref> --body-stdin --agent <<-'EOF'\n")
		require.NotEqual(t, -1, start)
		example := output[start:]
		end := strings.Index(example, "\n\tEOF\n")
		require.NotEqual(t, -1, end)
		example = example[:end+len("\n\tEOF\n")]
		example = strings.Replace(example, "<ref>", "abc4", 1)
		example = strings.Replace(example, "<finding>", "The `printf changed` result costs $HOME.", 1)
		script := "kata() { cat; }\n" + example + "printf 'next command\\n'\n"
		cmd := exec.CommandContext(t.Context(), bash, "-c", script) //nolint:gosec // The script contains a controlled example and fixture text.
		got, err := cmd.CombinedOutput()
		require.NoError(t, err, string(got))
		assert.Equal(t, "The `printf changed` result costs $HOME.\nnext command\n", string(got))
	})
	// The retry after a failed mutation comment, and the edit example, carry
	// comment text, so they use the quoted heredoc too.
	assert.Contains(t, guides["quickstart human"], "retry with a quoted heredoc:\n\n   kata comment <ref> --body-stdin <<-'EOF'\n")
	assert.NotContains(t, guides["quickstart human"], "--body ...")
	clitest.ResetFlags(t)
	commentHelp := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "comment", "--help"))
	assert.Contains(t, commentHelp, "findings a later reader needs")
	assert.Contains(t, commentHelp, "work.attention_msg")
	assert.Contains(t, commentHelp, "kata comment edit")
	assert.Contains(t, commentHelp, "unmerged PR is unfinished")
	assert.Contains(t, commentHelp, "needs-review")
	clitest.AssertClosedBodyStdinHeredoc(t, "comment help", commentHelp)
	guides["comment help"] = commentHelp
	clitest.ResetFlags(t)
	editHelp := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "comment", "edit", "--help"))
	assert.Contains(t, editHelp, "kata comment edit abc4 <comment-uid> --body-stdin --agent <<-'EOF'")
	assert.NotContains(t, editHelp, "-m \"")
	clitest.AssertClosedBodyStdinHeredoc(t, "comment edit help", editHelp)
	for _, args := range [][]string{{"--help"}, {"meta", "--help"}, {"close", "--help"}, {"label", "add", "--help"}, {"claim", "--help"}, {"assign", "--help"}} {
		clitest.ResetFlags(t)
		guides[strings.Join(args, " ")] = string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...))
	}
	assert.Contains(t, guides["meta --help"], "work.pr_url")
	assert.Contains(t, guides["meta --help"], "refresh work.pr_state")
	assert.Contains(t, guides["meta --help"], "open | merged | closed")
	// The guides teach timed claims and renewal without --if-unowned.
	for _, name := range []string{"quickstart human", "quickstart agent", "quickstart contract", "--help", "claim --help", "assign --help"} {
		clitest.AssertClaimsCarryTTL(t, name, guides[name])
		if name != "assign --help" {
			assert.Contains(t, guides[name], "without --if-unowned", name)
		}
	}
	for _, path := range []string{"docs/get-started/quickstart.md", "docs/workflows/agents.md", "docs/operations/agent-orchestration.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", path)) //nolint:gosec // G304: paths are fixed documentation files.
		require.NoError(t, err)
		clitest.AssertClaimsCarryTTL(t, path, string(raw))
		assert.Contains(t, string(raw), "work.pr_url", path)
		assert.Contains(t, string(raw), "--pr <url>", path)
	}
	assert.NotContains(t, guides["claim --help"], `--comment "starting on the Safari path"`)
	for name, text := range guides {
		assert.NotRegexp(t, `\bprogress\b`, text, name)
		assert.NotContains(t, text, "needs-review --comment", name)
	}
}
