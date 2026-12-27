package mcpserver

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/agentguide"
	"go.kenn.io/kata/internal/testenv"
	kataclient "go.kenn.io/kata/pkg/client"
)

// Contract: setup is an initial, read-only tool returning exact caller-owned
// edit content; it cannot accept client paths or claim to have installed files.
func TestNativeSetupBoundary(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "AGENTS.md")
	original := []byte("# Local rules\nKeep these exactly.\n")
	require.NoError(t, os.WriteFile(path, original, 0o600))
	session := connectRawTestServerWithOptions(t, Options{Client: inertTestClient(t), ProjectID: 42, ProjectName: "spoke-project", Actor: "example-agent", Version: "test"})
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Contains(t, toolNames(listed.Tools), "kata_skills")
	out := callWorkflowTool(t, session, "kata_skills", map[string]any{"name": "setup"})
	want, err := agentguide.ManagedBlock("mcp")
	require.NoError(t, err)
	require.Equal(t, want, out["managed_block"])
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: map[string]any{"name": "setup"}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	text := result.Content[0].(*sdkmcp.TextContent).Text
	require.Contains(t, text, want)
	for _, field := range []string{"path", "content", "workspace", "agent_mode"} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "kata_skills", Arguments: map[string]any{"name": "setup", field: path}})
		require.NoError(t, err)
		require.True(t, result.IsError, field)
	}
	got, err := os.ReadFile(path) //nolint:gosec // test fixture under t.TempDir
	require.NoError(t, err)
	require.Equal(t, original, got)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

type nativeExample struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

func nativeExamples(t *testing.T, name string) []nativeExample {
	t.Helper()
	md, ok := SkillMarkdown(name)
	require.True(t, ok, name)
	var examples []nativeExample
	for _, match := range regexp.MustCompile("(?s)```json\\n(.*?)\\n```").FindAllStringSubmatch(md, -1) {
		var example nativeExample
		require.NoError(t, json.Unmarshal([]byte(match[1]), &example), name)
		require.NotEmpty(t, example.Tool, name)
		require.NotNil(t, example.Arguments, name)
		examples = append(examples, example)
	}
	return examples
}

// Validate the published JSON against the actual loaded schemas, rather than
// grepping implementation text for the same hand-written argument names.
func TestNativeGuideExamplesMatchCatalog(t *testing.T) {
	session := connectTestServer(t)
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	byName := map[string]*sdkmcp.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"quickstart", "issues", "claiming", "closing", "teammates", "scheduling", "events"} {
		t.Run(name, func(t *testing.T) {
			examples := nativeExamples(t, name)
			require.NotEmpty(t, examples)
			for _, example := range examples {
				tool := byName[example.Tool]
				require.NotNil(t, tool, example.Tool)
				resolved := resolveToolInputSchema(t, tool.InputSchema)
				require.NoError(t, resolved.Validate(example.Arguments), "%s: %s", example.Tool, mustJSON(t, example.Arguments))
			}
		})
	}
	md, _ := SkillMarkdown("workflow")
	require.Contains(t, md, agentguide.MCPContract)
	require.LessOrEqual(t, len(agentguide.MCPContract), 2000)
	require.Contains(t, agentguide.MCPContract, "returned web_url")

	checkBrief := func(name, text, claim string) {
		t.Run(name+"/brief-before-claim", func(t *testing.T) {
			before, _, found := strings.Cut(text, claim)
			require.True(t, found, "missing %q", claim)
			require.Contains(t, before, agentguide.MCPBriefRule)
		})
	}
	checkBrief("MCPContract", agentguide.MCPContract, agentguide.MCPClaimRules)
	for _, name := range []string{"quickstart", "claiming"} {
		guide, ok := SkillMarkdown(name)
		require.True(t, ok, name)
		checkBrief(name, guide, `"tool":"kata_claim"`)
	}
}

// An MCP-only client follows the published quickstart using fixture state.
// It has no subprocess runner, so every step goes through MCP tools.
func TestNativeQuickstartNoShell(t *testing.T) {
	env := testenv.New(t)
	_, err := env.DB.CreateProject(t.Context(), "spoke-project")
	require.NoError(t, err)
	client, err := kataclient.NewWithHTTPClient(env.URL, env.HTTP)
	require.NoError(t, err)
	// Multi-project scope requires an explicit create project and qualified refs.
	session := connectRawTestServerWithOptions(t, Options{Client: client, Scope: NewAllScope(), Actor: "example-agent", Version: "test", StartupSections: ServeStartupSections()})
	callWorkflowTool(t, session, "kata_skills", map[string]any{"name": "workflow"})
	ref := ""
	examples := nativeExamples(t, "quickstart")
	require.NotEmpty(t, examples)
	var called []string
	for _, example := range examples {
		args := mustJSON(t, example.Arguments)
		args = bytes.ReplaceAll(args, []byte("spoke-project#abc4"), []byte(ref))
		var input map[string]any
		require.NoError(t, json.Unmarshal(args, &input))
		out := callWorkflowTool(t, session, example.Tool, input)
		called = append(called, example.Tool)
		if strings.HasPrefix(example.Tool, "kata_load_") {
			_, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
		}
		if example.Tool == "kata_create" {
			issue := out["issue"].(map[string]any)
			ref = issue["ref"].(string)
			// A transport retry reuses the same operation key and issue.
			again := callWorkflowTool(t, session, example.Tool, input)
			require.Equal(t, issue["uid"], again["issue"].(map[string]any)["uid"])
		}
		if example.Tool == "kata_comment" {
			again := callWorkflowTool(t, session, example.Tool, input)
			require.Equal(t, out["comment"].(map[string]any)["uid"], again["comment"].(map[string]any)["uid"])
		}
	}
	for _, name := range []string{"kata_search", "kata_create", "kata_claim", "kata_set_metadata", "kata_comment", "kata_close"} {
		require.Contains(t, called, name)
	}
	final := callWorkflowTool(t, session, "kata_show", map[string]any{"ref": ref})["issue"].(map[string]any)
	require.Equal(t, "closed", final["status"])
	require.Equal(t, "example-agent", final["owner"])
}

// Product contract: every MCP guide and the comment tools say
// comments carry findings, never progress.
func TestNativeGuidesSayCommentsCarryFindings(t *testing.T) {
	session := connectTestServer(t)
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	descriptions := map[string]string{}
	for _, tool := range listed.Tools {
		descriptions[tool.Name] = tool.Description
	}
	require.NotRegexp(t, `\bprogress\b`, session.InitializeResult().Instructions)
	require.Contains(t, descriptions["kata_comment"], "finding")
	require.Contains(t, descriptions["kata_edit_comment"], "correct")
	require.Contains(t, descriptions["kata_close"], "not merged")
	for _, name := range []string{"kata_comment", "kata_edit_comment", "kata_close"} {
		require.NotRegexp(t, `\bprogress\b`, descriptions[name], name)
	}
	for _, guide := range skillGuides {
		md, ok := SkillMarkdown(guide.name)
		require.True(t, ok, guide.name)
		if guide.name == "workflow" {
			require.Contains(t, md, "except work.pr_url and work.pr_state")
		}
		require.NotRegexp(t, `\bprogress\b`, md, guide.name)
		for _, text := range []string{"work.attention_msg", "kata_edit_comment", "needs-review", "work.pr_url", "pr evidence"} {
			require.Contains(t, md, text, guide.name)
		}
		require.Regexp(t, `update (work\.attention and work\.attention_msg|both attention fields)`, md, guide.name)
		require.Regexp(t, `not merged|unmerged`, md, guide.name)
		if guide.name == "quickstart" {
			unfinished := regexp.MustCompile(`(?s)If unfinished,.*?\n\n`).FindString(md + "\n\n")
			require.Regexp(t, `\bwork\.attention\b`, unfinished)
			require.Contains(t, unfinished, "work.attention_msg")
		}
	}
}

// Product contract: MCP instructions and claim guides teach timed claims and renewal.
func TestNativeGuidesSayClaimsHaveTTL(t *testing.T) {
	session := connectTestServer(t)
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	descriptions := map[string]string{}
	for _, tool := range listed.Tools {
		descriptions[tool.Name] = tool.Description
	}
	for _, text := range []string{session.InitializeResult().Instructions, descriptions["kata_claim"]} {
		require.Contains(t, text, "ttl_seconds")
		require.Contains(t, text, "without if_unowned")
	}
	for _, guide := range skillGuides {
		md, ok := SkillMarkdown(guide.name)
		require.True(t, ok, guide.name)
		if guide.name == "workflow" || guide.name == "quickstart" || guide.name == "claiming" {
			require.Contains(t, md, "ttl_seconds", guide.name)
			require.Contains(t, md, "without if_unowned", guide.name)
		}
		if guide.name == "quickstart" || guide.name == "claiming" {
			for _, example := range nativeExamples(t, guide.name) {
				if example.Tool == "kata_claim" {
					require.Contains(t, example.Arguments, "ttl_seconds", guide.name)
				}
			}
		}
	}
}
