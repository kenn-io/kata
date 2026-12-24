package commands

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

func TestDryRunParseErrorPreservesOutputMode(t *testing.T) {
	for _, flag := range []string{"--dry", "--dry-run"} {
		for _, mode := range []string{"--json", "--agent"} {
			t.Run(flag+"/"+mode, func(t *testing.T) {
				clitest.ResetRunEEntered(t)
				clitest.ResetFlags(t)
				_, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "close", flag, mode, "--bogus")
				require.Error(t, err)
				if mode == "--json" {
					got := clitest.ParseErrorEnvelope(t, []byte(stderr))
					assert.Equal(t, "usage", got.Error.Kind)
					assert.Contains(t, got.Error.Message, "unknown flag: --bogus")
				} else {
					assert.Truef(t, strings.HasPrefix(stderr, "ERR close usage:"), "got %q", stderr)
					assert.Contains(t, stderr, "unknown flag: --bogus")
				}
			})
		}
	}
}

// TestOutputModePrecedenceTable pins the user-visible --format/--json/--agent
// contract: how repeated and mixed selections resolve, when they conflict,
// which commands allow contract output, and how the import command's legacy
// --format kata|beads overload is skipped rather than rejected.
func TestOutputModePrecedenceTable(t *testing.T) {
	cases := []struct {
		name            string
		formats         []string
		json            bool
		agent           bool
		importLegacy    bool
		contractAllowed bool
		want            cli.OutputMode
		wantErr         string
	}{
		{name: "no selection is human", want: cli.OutputHuman},
		{name: "--json", json: true, want: cli.OutputJSON},
		{name: "--agent", agent: true, want: cli.OutputAgent},
		{name: "--format human", formats: []string{"human"}, want: cli.OutputHuman},
		{name: "--format json", formats: []string{"json"}, want: cli.OutputJSON},
		{name: "--format agent", formats: []string{"agent"}, want: cli.OutputAgent},
		{name: "repeated --format agreeing", formats: []string{"json", "json"}, want: cli.OutputJSON},
		{name: "repeated --format disagreeing", formats: []string{"human", "json"},
			wantErr: "conflicting output modes"},
		{name: "--format json with --agent", formats: []string{"json"}, agent: true,
			wantErr: "conflicting output modes"},
		{name: "--format human with --json", formats: []string{"human"}, json: true,
			wantErr: "conflicting output modes"},
		{name: "--format agent with --agent agrees", formats: []string{"agent"}, agent: true,
			want: cli.OutputAgent},
		{name: "--json with --agent", json: true, agent: true,
			wantErr: "conflicting output modes"},
		{name: "empty format value is skipped", formats: []string{""}, want: cli.OutputHuman},
		{name: "empty format value does not conflict", formats: []string{"", "json"}, want: cli.OutputJSON},
		{name: "unsupported format", formats: []string{"xml"},
			wantErr: `unsupported output format "xml"`},
		{name: "contract allowed", formats: []string{"contract"}, contractAllowed: true,
			want: cli.OutputContract},
		{name: "contract disallowed", formats: []string{"contract"},
			wantErr: `unsupported output format "contract"`},
		{name: "contract allowed with --json", formats: []string{"contract"}, contractAllowed: true,
			json: true, wantErr: "conflicting output modes"},
		{name: "contract allowed with --agent", formats: []string{"contract"}, contractAllowed: true,
			agent: true, wantErr: "conflicting output modes"},
		{name: "import legacy beads is skipped", formats: []string{"beads"}, importLegacy: true,
			want: cli.OutputHuman},
		{name: "import legacy kata is skipped", formats: []string{"kata"}, importLegacy: true,
			want: cli.OutputHuman},
		{name: "import legacy beads with --json still json", formats: []string{"beads"},
			importLegacy: true, json: true, want: cli.OutputJSON},
		{name: "beads outside import is unsupported", formats: []string{"beads"},
			wantErr: `unsupported output format "beads"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sel := cli.OutputSelection{Formats: tc.formats, JSON: tc.json, Agent: tc.agent}
			got, err := sel.Resolve(tc.importLegacy, tc.contractAllowed)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				var cliErr *cli.Error
				require.ErrorAs(t, err, &cliErr)
				assert.Equal(t, cli.ExitUsage, cliErr.ExitCode, "a bad output selection is a usage error")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestOutputSelectionResolveFallbackMode pins the mode resolve returns
// alongside an error. That mode is what EmitRootError renders the failure in,
// so an --agent caller whose other flag was bad still gets a parseable ERR
// line rather than human prose.
func TestOutputSelectionResolveFallbackMode(t *testing.T) {
	cases := []struct {
		name            string
		sel             cli.OutputSelection
		contractAllowed bool
		want            cli.OutputMode
	}{
		{
			name: "unsupported format alongside --agent falls back to agent",
			sel:  cli.OutputSelection{Formats: []string{"xml"}, Agent: true},
			want: cli.OutputAgent,
		},
		{
			name: "unsupported format alongside --json falls back to json",
			sel:  cli.OutputSelection{Formats: []string{"xml"}, JSON: true},
			want: cli.OutputJSON,
		},
		{
			name: "unsupported format alone falls back to human",
			sel:  cli.OutputSelection{Formats: []string{"xml"}},
			want: cli.OutputHuman,
		},
		{
			name: "conflicting selection falls back to human",
			sel:  cli.OutputSelection{Formats: []string{"json"}, Agent: true},
			want: cli.OutputHuman,
		},
		{
			name:            "contract conflict with --agent falls back to agent",
			sel:             cli.OutputSelection{Formats: []string{"contract"}, Agent: true},
			contractAllowed: true,
			want:            cli.OutputAgent,
		},
		{
			name:            "contract conflict with json format falls back to json",
			sel:             cli.OutputSelection{Formats: []string{"contract", "json"}},
			contractAllowed: true,
			want:            cli.OutputJSON,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.sel.Resolve(false, tc.contractAllowed)
			require.Error(t, err)
			assert.Equal(t, tc.want, got, "resolve must return a usable mode with its error")
		})
	}
}

// errorPathArgvCases are the argv shapes whose command selection and resolved
// output mode the error path must reproduce. -q is the shorthand case where
// the former argv walkers disagreed: one resolved `import` while the other
// abandoned command resolution at the shorthand and stayed on root.
var errorPathArgvCases = []struct {
	name        string
	args        []string
	wantCommand string
	wantSel     cli.OutputSelection
	wantMode    cli.OutputMode
}{
	{
		name: "shorthand before import with legacy format",
		args: []string{"-q", "import", "--format", "beads"},
		// beads is the legacy import-source value, skipped for mode selection.
		wantCommand: "import",
		wantSel:     cli.OutputSelection{Formats: []string{"beads"}},
		wantMode:    cli.OutputHuman,
	},
	{
		name:        "root string flag with value then subcommand flag",
		args:        []string{"--workspace", "/tmp/example-workspace", "list", "--json"},
		wantCommand: "list",
		wantSel:     cli.OutputSelection{JSON: true},
		wantMode:    cli.OutputJSON,
	},
	{
		name: "flags after the -- separator are positional",
		args: []string{"list", "--", "--json"},
		// --json after -- is a positional, so it must not select JSON.
		wantCommand: "list",
		wantSel:     cli.OutputSelection{},
		wantMode:    cli.OutputHuman,
	},
	{
		name:        "attached long-flag value before the command",
		args:        []string{"--format=agent", "show", "abc4"},
		wantCommand: "show",
		wantSel:     cli.OutputSelection{Formats: []string{"agent"}},
		wantMode:    cli.OutputAgent,
	},
	{
		name:        "quickstart contract format",
		args:        []string{"quickstart", "--format", "contract"},
		wantCommand: "quickstart",
		wantSel:     cli.OutputSelection{Formats: []string{"contract"}},
		wantMode:    cli.OutputContract,
	},
}

// TestErrorPathArgvSelectsCommand pins which command each argv shape selects
// and which output flags it carries. The command decides importLegacy and
// contractAllowed, which decide whether overloaded --format values are valid.
func TestErrorPathArgvSelectsCommand(t *testing.T) {
	for _, tc := range errorPathArgvCases {
		t.Run(tc.name, func(t *testing.T) {
			root := clitest.NewRootCmd()
			cmd, sel := cli.PreParse(root, tc.args)
			require.NotNil(t, cmd)
			assert.Equal(t, tc.wantCommand, cli.CommandLeaf(cmd))
			assert.Equal(t, tc.wantSel, sel)
		})
	}
}

// TestPreParseIsTotal covers the degenerate inputs the error path can hand
// PreParse: it must answer without panicking, since it runs after cobra has
// already failed.
func TestPreParseIsTotal(t *testing.T) {
	root := clitest.NewRootCmd()
	for _, args := range [][]string{
		nil,
		{},
		{"--"},
		{"--format"},                       // trailing flag with no value
		{"--json=notabool"},                // unparseable bool value
		{"-1"},                             // negative-number positional
		{"nonexistent", "--agent"},         // unknown command, flag still counts
		{"show", "abc4", "def5", "--json"}, // extra positionals do not stop flags
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			cmd, sel := cli.PreParse(root, args)
			assert.NotNil(t, cmd)
			mode, _ := sel.Resolve(cli.IsImportCommand(cmd), cli.SupportsContractOutput(cmd))
			assert.Contains(t, []cli.OutputMode{cli.OutputHuman, cli.OutputJSON, cli.OutputAgent, cli.OutputContract}, mode)
		})
	}
	cmd, sel := cli.PreParse(root, []string{"nonexistent", "--agent"})
	assert.Same(t, root, cmd, "an unknown command leaves the root selected")
	assert.True(t, sel.Agent, "flags after an unknown positional still count")

	cmd, sel = cli.PreParse(root, []string{"show", "abc4", "def5", "--json"})
	assert.Equal(t, "show", cli.CommandLeaf(cmd))
	assert.True(t, sel.JSON, "extra positionals stop command resolution, not flag scanning")

	_, sel = cli.PreParse(root, []string{"--json=notabool"})
	assert.False(t, sel.JSON, "an unparseable --json value leaves the selection untouched")
}

// TestErrorPathArgvResolvesMode pins the end-to-end error-path answer: the mode
// EmitRootError renders in when cobra failed before PersistentPreRunE could
// resolve one.
func TestErrorPathArgvResolvesMode(t *testing.T) {
	for _, tc := range errorPathArgvCases {
		t.Run(tc.name, func(t *testing.T) {
			clitest.ResetFlags(t)
			root := clitest.NewRootCmd()
			got, err := cli.ResolvedOutputModeForError(root, tc.args)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, got)
		})
	}
}

func TestAgentValue_Quoting(t *testing.T) {
	assert.Equal(t, "abc4", cli.AgentValue("abc4"))
	assert.Equal(t, strconv.Quote("Fix login race"), cli.AgentValue("Fix login race"))
	assert.Equal(t, strconv.Quote(`quoted "title"`), cli.AgentValue(`quoted "title"`))
	assert.Equal(t, strconv.Quote("bad\nline"), cli.AgentValue("bad\nline"))
}

func TestAgentText_KeepsVisibleJoiners(t *testing.T) {
	assert.Equal(t, "\"می\u200cشود 👨\u200d💻\"", cli.AgentText("می\u200cشود 👨\u200d💻"))
	assert.Equal(t, `"spelled out: \\u200d"`, cli.AgentText(`spelled out: \u200d`))
	assert.Equal(t, "میشود", cli.AgentValue("می\u200cشود"), "names never keep a joiner")
}

func TestAgentFencedText_ExtendsFenceForBackticks(t *testing.T) {
	got := cli.AgentFencedText("``` inside", 0)
	assert.Contains(t, got, "````text\n")
	assert.True(t, strings.HasSuffix(got, "\n````\n"))
}

func TestAgentFencedText_ChoosesFenceAfterSanitizing(t *testing.T) {
	got := cli.AgentFencedText("``\x00` inside", 0)
	assert.Contains(t, got, "````text\n")
	assert.Contains(t, got, "``` inside")
	assert.True(t, strings.HasSuffix(got, "\n````\n"))
}
