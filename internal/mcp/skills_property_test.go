//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package mcpserver

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func mutatedNameGen(names []string) hegel.Generator[string] {
	return hegel.Composite(func(tc hegel.TestCase) string {
		name := hegel.Draw(tc, hegel.SampledFrom(names))
		return hegel.Draw(tc, hegel.SampledFrom([]string{
			strings.ToUpper(name), " " + name + "\t", "\u00a0" + name + "\u2003",
			name[:1] + " " + name[1:], "../" + name, "/" + name, name + ".md", "x" + name, name + "x",
		}))
	})
}

func TestSkillsLookupOutcomes(t *testing.T) {
	names := []string{"setup", "quickstart", "workflow", "issues", "claiming", "closing", "teammates", "scheduling", "events", "cron", "sandbox"}
	gen := hegel.OneOf(hegel.Text(), hegel.SampledFrom(names), mutatedNameGen(names), hegel.SampledFrom([]string{"", "\t\n\u2003", "/tmp/guide.md", "..", "workflow\x00"}))
	hegel.Test(t, func(ht *hegel.T) {
		raw := hegel.Draw(ht, gen)
		res, out, err := (toolHandlers{}).skills(t.Context(), nil, SkillsInput{Name: raw})
		name := strings.TrimSpace(raw)
		if name != "" && !slices.Contains(names, name) {
			require.EqualError(ht, err, fmt.Sprintf("unknown guide %q; available: %s", name, strings.Join(names, ", ")))
			require.Nil(ht, res)
			require.Empty(ht, out.Skills)
			return
		}
		require.NoError(ht, err)
		require.Len(ht, res.Content, 1)
		text := res.Content[0].(*sdkmcp.TextContent).Text
		if name == "" {
			var got []string
			for _, summary := range out.Skills {
				got = append(got, summary.Name)
				require.Contains(ht, text, "- "+summary.Name+": "+summary.Title+". "+summary.Summary)
			}
			require.Equal(ht, names, got)
		} else {
			require.Len(ht, out.Skills, 1)
			require.Equal(ht, name, out.Skills[0].Name)
			md, _ := SkillMarkdown(name)
			require.Equal(ht, md, text)
		}
	}, hegel.WithTestCases(1000))
}
