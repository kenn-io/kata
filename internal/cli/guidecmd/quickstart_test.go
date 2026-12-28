package guidecmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestQuickstart_ExternalAgentOnboardingFormats(t *testing.T) {
	for _, format := range []string{"human", "agent", "json"} {
		t.Run(format, func(t *testing.T) {
			clitest.ResetFlags(t)
			t.Setenv("KATA_HOME", t.TempDir())
			out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "quickstart", "--format", format)
			instructions := string(out)
			if format == "json" {
				var payload struct {
					Quickstart string `json:"quickstart"`
				}
				require.NoError(t, json.Unmarshal(out, &payload))
				instructions = payload.Quickstart
			}
			assert.Contains(t, instructions, "kata federation identity")
			assert.Contains(t, instructions, "hub administrator")
			if format != "agent" {
				assert.Contains(t, instructions, "kata_comment and kata_create")
			}
			assert.Contains(t, instructions, "Keep the selected daemon pointed at the spoke")
			assert.Contains(t, instructions, "https://katatracker.com/docs/operations/federation/")
			assert.Contains(t, instructions, "https://katatracker.com/docs/guide/semantic-search/")

		})
	}
}

func TestQuickstart_HelpExplainsFormatsAndSessionSetup(t *testing.T) {
	for _, args := range [][]string{
		{"quickstart", "--help"},
		{"agent-instructions", "--help"},
		{"--agent", "quickstart", "--help"},
		{"--json", "quickstart", "--help"},
		{"quickstart", "--format", "contract", "--help"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...))
			for _, text := range []string{
				"Default: full instructions for agents using kata",
				"--agent: concise instructions for agent logs",
				"--json: instructions in a JSON response",
				"--format contract: the canonical managed contract",
				"exactly what kata agent-hook contract injects",
				"kata agent-hook install --all",
				"Without hooks, run kata quickstart at session start",
				"Setup guides cover federation enrollment and optional embeddings",
			} {
				assert.Contains(t, out, text)
			}
		})
	}
}

func TestQuickstart_PrintsAgentInstructions(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, NewQuickstartCmd()))
	assert.Contains(t, out, "kata agent quickstart")
	assert.Contains(t, out, "Search before creating")
	assert.Contains(t, out, "Track real work only, in a repository or not.")
	assert.Contains(t, out, "In a folder that is not a repository, use the project Kata resolves for it.")
	assert.Contains(t, out, "Do not create practice, tutorial, example, or scratchpad issues")
	assert.Contains(t, out, "Do not run delete or purge")
	assert.Contains(t, out, "Default to --agent for ordinary kata reads and mutations in agent logs.")
	assert.Contains(t, out, "Use --json only when your script needs complete structured data")
	assert.Contains(t, out, `kata search "login race" --agent`)
	assert.Contains(t, out, "kata next --unowned --agent")
	assert.Contains(t, out, "kata ready --unowned --label bug --no-label blocked --agent")
	assert.Contains(t, out, `kata events --after 0 --limit 100 --agent`)
	assert.Contains(t, out, "kata notify abc4 --to coordinator/teammate-1")
	assert.Contains(t, out, "kata inbox --for coordinator/teammate-1")
	assert.Contains(t, out, "kata inbox --for coordinator/teammate-1 --all")
	assert.Contains(t, out, "kata notify abc4 --to coordinator/teammate-1 --clear")
}

func TestQuickstart_GuardsOwnershipRelease(t *testing.T) {
	clitest.ResetFlags(t)
	plain := string(clitest.ExecuteRoot(t, NewQuickstartCmd()))
	jsonOutput := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "quickstart")
	var decoded struct {
		Quickstart string `json:"quickstart"`
	}
	require.NoError(t, json.Unmarshal(jsonOutput, &decoded))

	for _, output := range []string{plain, decoded.Quickstart} {
		step := strings.SplitN(output, "6. Find and claim available work", 2)
		require.Len(t, step, 2)
		step6 := strings.SplitN(step[1], "7. Use native planning dates", 2)
		require.Len(t, step6, 2)
		assert.Contains(t, step6[0], "kata unassign <ref> --expect-owner <your-actor>")
		assert.NotContains(t, step6[0], "\n   kata unassign <ref>\n")
		assert.Contains(t, step6[0], "A bare unassign clears the current owner")
		assert.Contains(t, step6[0], "kata status <ref>")
		assert.Contains(t, step6[0], "current owner and your effective actor")
		assert.Contains(t, step6[0], "[open] by <name>")
		assert.Contains(t, step6[0], "author, not the owner")
	}
}

func TestQuickstartExplainsTeammateFlow(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "quickstart"))
	for _, text := range []string{
		"KATA_TEAMMATE=teammate-1",
		"alice / claude",
		"alice / codex",
		"KATA_TEAMMATE= to opt out",
		"send requests to alice, not alice/codex",
		"KATA_INBOX_USER=coordinator/teammate-1",
		"metadata.teammate",
		"kata comment abc4 --body-stdin <<-'EOF'\n\tThe retry path reuses the original export ID.\n\tEOF\n",
		"kata create \"Check retry behavior\" --parent abc4 --idempotency-key retry-teammate-1",
		"kata --teammate=teammate-2 comment abc4 --body-stdin <<-'EOF'\n\tA retry after a timeout creates a second export.\n\tEOF\n",
		"kata --teammate='' comment abc4 --body-stdin <<-'EOF'\n\tBoth retry findings trace to the missing export ID check.\n\tEOF\n",
		"kata notify abc4 --to coordinator --message \"Please decide\"",
		"kata notify abc4 --to coordinator/teammate-1",
		"kata inbox --for coordinator/teammate-1",
		"kata notify abc4 --to coordinator/teammate-1 --clear",
	} {
		require.Contains(t, out, text)
	}
	require.NotContains(t, out, "comment abc4 --body \"")
}

func TestQuickstart_IncludesScheduleDeadlineAndSomedayCommands(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, NewQuickstartCmd()))

	assert.Contains(t, out, "kata schedule <ref> <date-or-time>")
	assert.Contains(t, out, "kata deadline <ref> <date-or-time>")
	assert.Contains(t, out, "kata meta set <ref> someday true --json-value")
	assert.Contains(t, out, "kata meta unset <ref> someday")
	assert.Contains(t, out, "Reached schedules and deadlines use notify.*")
}

func TestQuickstart_PromotesCloseStep(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, NewQuickstartCmd()))
	idx := strings.Index(out, "kata close")
	require.GreaterOrEqual(t, idx, 0, "quickstart must mention kata close")
	require.LessOrEqual(t, idx, 800,
		"close discipline should appear early in the quickstart")
	assert.Contains(t, out, "asserts that the work is complete")
	assert.Contains(t, out, "--evidence")
	assert.Contains(t, out, "needs-review")
	assert.Contains(t, out, "valid evidence")
	assert.Contains(t, out, "not in a batch")
}

func TestQuickstart_JSON(t *testing.T) {
	clitest.ResetFlags(t)
	out := clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--json", "quickstart")
	var got struct {
		APIVersion int    `json:"kata_api_version"`
		Quickstart string `json:"quickstart"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 1, got.APIVersion)
	assert.Contains(t, got.Quickstart, "kata agent quickstart")
	assert.Contains(t, got.Quickstart, "Default to --agent for ordinary kata reads and mutations in agent logs.")
	assert.Contains(t, got.Quickstart, "Use --json only when your script needs complete structured data")
	assert.Contains(t, got.Quickstart, "kata next --unowned --agent")
	assert.Contains(t, got.Quickstart, "kata ready --unowned --label bug --no-label blocked --agent")
	assert.Contains(t, got.Quickstart, "kata events --after 0 --limit 100 --agent")
	assert.Contains(t, got.Quickstart, "kata notify abc4 --to coordinator/teammate-1")
	assert.Contains(t, got.Quickstart, "kata inbox --for coordinator/teammate-1")
	assert.Contains(t, got.Quickstart, "kata notify abc4 --to coordinator/teammate-1 --clear")
	assert.Contains(t, got.Quickstart, "KATA_TEAMMATE=teammate-1")
	assert.Contains(t, got.Quickstart, "KATA_INBOX_USER=coordinator/teammate-1")
	assert.Contains(t, got.Quickstart, "metadata.teammate")
}

func TestQuickstart_AgentOutput(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--agent", "quickstart"))
	assert.Truef(t, strings.HasPrefix(out, "OK quickstart\n"), "got %q", out)
	assert.NotContains(t, out, "# kata agent quickstart")
	assert.NotContains(t, out, "Remote daemon")
	assert.Contains(t, out, "Default to --agent for ordinary kata reads and mutations in agent logs.")
	assert.Contains(t, out, "Use --json only when your script needs complete structured data.")
	assert.Contains(t, out, "Do not create practice, tutorial, example, or scratchpad issues.")
	assert.Contains(t, out, "kata next --unowned --agent")
	assert.Contains(t, out, "kata ready --unowned --label bug --no-label blocked --agent")
	assert.Contains(t, out, "Close each verified issue promptly; valid evidence keeps sibling close bursts admissible by default.")
	assert.Contains(t, out, "--to <actor>[/<teammate>]")
	assert.Contains(t, out, "kata inbox --for <actor>[/<teammate>]")
	assert.Contains(t, out, "kata inbox --for <actor>[/<teammate>] --all")
	assert.Contains(t, out, "--to <actor>[/<teammate>] --clear")
	assert.Contains(t, out, "KATA_TEAMMATE=teammate-1")
	assert.Contains(t, out, "KATA_INBOX_USER=coordinator/teammate-1")
	assert.Contains(t, out, "metadata.teammate")
}

func TestQuickstart_ContractPrintsManagedWorkflowWithoutMarkers(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "quickstart", "--format", "contract"))

	assert.Equal(t, agentguide.Contract, out, "contract format prints the injected contract without markers or framing")
	// Hooks inject this text into every session in a kata workspace. Keep it
	// to the single-agent core; coordination detail belongs in kata quickstart.
	assert.LessOrEqual(t, len(out), 2000, "keep the per-session contract compact")
}

// The contract is rendered into other projects' AGENTS.md files, so it must
// describe kata itself rather than any single workspace's local conventions.
func TestQuickstart_ContractOmitsNonKataConcepts(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "quickstart", "--format", "contract"))

	for _, absent := range []string{
		"projects/<slug>", // labeling convention kata does not define
		"waiting.for",     // no such metadata key in kata
		"waiting.since",
		"tickler",
		"friction",
	} {
		assert.NotContains(t, out, absent)
	}
}

func TestQuickstart_ContractMatchesManagedBlockBody(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--format", "contract", "quickstart"))
	managed, _ := agentguide.ManagedBlock("cli")

	require.True(t, strings.HasPrefix(managed, agentguide.BlockBegin+"\n"))
	require.True(t, strings.HasSuffix(managed, agentguide.BlockEnd))
	body := strings.TrimPrefix(managed, agentguide.BlockBegin+"\n")
	body = strings.TrimSuffix(body, agentguide.BlockEnd)
	assert.Equal(t, out, body)
}

func TestQuickstart_ContractAliasAndSelectorsPreserveOutput(t *testing.T) {
	clitest.ResetFlags(t)
	want := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "--format", "contract", "quickstart"))

	for name, args := range map[string][]string{
		"alias":              {"agent-instructions", "--format", "contract"},
		"workspace selector": {"--workspace", "/path/that/does/not/exist", "quickstart", "--format", "contract"},
		"project selector":   {"quickstart", "--project", "spoke-project", "--format", "contract"},
	} {
		t.Run(name, func(t *testing.T) {
			clitest.ResetFlags(t)
			assert.Equal(t, want, string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...)))
		})
	}
}

func TestQuickstart_AgentInstructionsAliasMentionsAgentOutput(t *testing.T) {
	clitest.ResetFlags(t)
	out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), "agent-instructions"))
	assert.Contains(t, out, "Default to --agent for ordinary kata reads and mutations in agent logs.")
	assert.Contains(t, out, "Use --json only when your script needs complete structured data")
}

func TestQuickstartLocalProfileRecoveryGuidance(t *testing.T) {
	// Product contract: agents retain selected routing and diagnose stopped
	// spokes before attempting any initialization or target change.
	for _, args := range [][]string{{"quickstart"}, {"--agent", "quickstart"}, {"--json", "quickstart"}} {
		clitest.ResetFlags(t)
		out := string(clitest.ExecuteRoot(t, clitest.NewRootCmd(), args...))
		assert.Contains(t, out, "kata daemon diagnose")
		assert.Contains(t, out, "kata daemon recover")
		assert.Contains(t, out, "Never remove a workspace override to repair a stopped daemon")
		if len(args) == 1 {
			assert.Contains(t, out, "For stopped_local_profile, follow next_action")
		}
	}
}
