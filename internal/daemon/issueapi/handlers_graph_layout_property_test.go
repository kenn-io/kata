//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package issueapi

import (
	"strconv"
	"testing"

	"hegel.dev/go/hegel"

	"go.kenn.io/kata/internal/api"
)

func TestMarkTransitiveBlockLayoutOracleEquivalenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(1, 12))
		var edges []api.ReachableGraphEdge
		for from := range count {
			for to := range count {
				if from == to {
					continue
				}
				kind := hegel.Draw(ht, hegel.SampledFrom([]string{"", "", "", "blocks", "blocks", "parent", "related"}))
				if kind != "" && (kind != "related" || from < to) {
					edges = append(edges, api.ReachableGraphEdge{FromUID: strconv.Itoa(from), ToUID: strconv.Itoa(to), Kind: kind, Layout: true})
				}
			}
		}
		checkTransitiveBlockLayout(ht, edges, nil)
	})
}
