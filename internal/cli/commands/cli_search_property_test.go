//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package commands

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/kata/internal/cli/clitest"
)

// Equivalent native selectors must produce identical envelopes for every task,
// including malformed/empty tasks. -- keeps task words out of flag parsing.
func TestCLISearchJSONSelectorsAgree(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		query := hegel.Draw(ht, hegel.Text())
		limit := strconv.Itoa(hegel.Draw(ht, hegel.Integers(1, 20)))
		out, stderr, err := clitest.ExecuteRootCapture(t, t.Context(), "cli", "search", "--json", "--limit", limit, "--", query)
		selector := hegel.Draw(ht, hegel.SampledFrom([][]string{
			{"--format", "json"}, {"--format=json"}, {"--json=true"},
			{"--json=false", "--format", "json"}, {"--agent=false", "--json"},
			{"--json", "--format", "json", "--format=json"},
		}))
		position := hegel.Draw(ht, hegel.Integers(0, 2))
		parts := [][]string{{"cli"}, {"search"}, {"--limit", limit, "--", query}}
		parts[position] = append(selector, parts[position]...)
		args := append(append(parts[0], parts[1]...), parts[2]...)
		other, otherStderr, otherErr := clitest.ExecuteRootCapture(t, t.Context(), args...)
		require.Equal(ht, out, other)
		require.Equal(ht, stderr, otherStderr)
		if err != nil {
			require.EqualError(ht, otherErr, err.Error())
		} else {
			require.NoError(ht, otherErr)
		}
	})
}

func TestCLISearchResultsEligibleProperty(t *testing.T) {
	root := clitest.NewRootCmd()
	hegel.Test(t, func(ht *hegel.T) {
		if query := hegel.Draw(ht, hegel.Text()); strings.TrimSpace(query) != "" { // Blank queries are a usage error.
			checkCLISearchResultsEligible(t, ht, root, query)
		}
	})
}
