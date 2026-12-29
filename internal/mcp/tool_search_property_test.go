//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package mcpserver

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Generated task text and exact tool names exercise bounds, determinism,
// availability and uniqueness together, without copying the ranker's formula.
func TestToolSearchProperties(t *testing.T) {
	catalog, err := newToolSearchCatalog(discoveryOptions(t))
	require.NoError(t, err)
	names := make([]string, 0, len(catalog.tools))
	for name := range catalog.tools {
		names = append(names, name)
	}
	slices.Sort(names)
	hegel.Test(t, func(ht *hegel.T) {
		query := hegel.Draw(ht, hegel.OneOf(hegel.SampledFrom(names), hegel.Map(hegel.Lists(hegel.SampledFrom([]string{
			"issue", "comment", "deadline", "workflow", "cron", "read", "create", "猫", "___", "xyzzynotatool",
		})).MinSize(1).MaxSize(12), func(words []string) string { return strings.Join(words, " ") })))
		limit := hegel.Draw(ht, hegel.Integers(1, 10))
		input := ToolSearchInput{Query: query, Limit: &limit}
		require.NoError(ht, validateToolSearch(input))
		got := catalog.search(input)
		require.Equal(ht, got, catalog.search(input))
		require.LessOrEqual(ht, len(got.Results), limit)
		require.LessOrEqual(ht, len(mustJSON(t, got)), 32*1024)
		seen := make(map[string]bool)
		for _, result := range got.Results {
			require.Contains(ht, catalog.tools, internalToolName(result.Name))
			require.False(ht, seen[result.Name])
			seen[result.Name] = true
			require.NotContains(ht, result.Name, "kata_token_")
			require.NotContains(ht, result.Name, "kata_storage_")
		}
		if _, exact := catalog.tools[query]; exact {
			require.NotEmpty(ht, got.Results)
			require.Equal(ht, publicToolName(query), got.Results[0].Name)
		}
	})
}
