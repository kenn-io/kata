package cron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

const bundleTestUID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
const bundleWorkflowUID = "01ARZ3NDEKTSV4RRFFQ69G5FAW"

func testBundle() Bundle {
	return Bundle{Format: "kata.cron.bundle", Version: 1, Source: BundleSource{ProjectUID: bundleTestUID, ProjectName: "source-project", ExportedAt: "2026-11-04T00:00:00Z"}, Jobs: []BundleDefinition{}, Workflows: []BundleDefinition{{UID: bundleWorkflowUID, Name: "Inspect", Definition: jsontext.Value(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`)}}}
}

func TestBundleRejectsMalformedEnvelope(t *testing.T) {
	cases := map[string]func(*Bundle){
		"format": func(b *Bundle) { b.Format = "other" }, "version": func(b *Bundle) { b.Version = 2 },
		"source UID":  func(b *Bundle) { b.Source.ProjectUID = strings.ToLower(bundleTestUID) },
		"source name": func(b *Bundle) { b.Source.ProjectName = " " }, "timestamp": func(b *Bundle) { b.Source.ExportedAt = "yesterday" },
		"entry UID":          func(b *Bundle) { b.Workflows[0].UID = "bad" },
		"name":               func(b *Bundle) { b.Workflows[0].Name = strings.Repeat("x", 257) },
		"missing definition": func(b *Bundle) { b.Workflows[0].Definition = nil },
		"null definition":    func(b *Bundle) { b.Workflows[0].Definition = []byte("null") },
		"duplicate identity": func(b *Bundle) { b.Workflows = append(b.Workflows, b.Workflows[0]) },
		"unknown definition": func(b *Bundle) { b.Workflows[0].Definition = []byte(`{"version":1,"unknown":1}`) },
		"definition size": func(b *Bundle) {
			b.Workflows[0].Definition = []byte(`{"about":"` + strings.Repeat("x", DefinitionLimit) + `"}`)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) { b := testBundle(); mutate(&b); require.Error(t, b.Validate()) })
	}
}

func TestBundleHistoricalDefinitionsAndKindScopedIdentity(t *testing.T) {
	b := testBundle()
	b.Workflows[0].Definition = []byte(`{"version":1,"steps":[]}`)
	b.Jobs = append(b.Jobs, BundleDefinition{UID: bundleWorkflowUID, Name: "Historical", Definition: []byte(`{"version":1,"action":{"workflow_uid":"` + bundleWorkflowUID + `"}}`)})
	require.NoError(t, b.Validate(), "archives use structural read validation, not current write validation")
	b.Workflows = nil
	require.ErrorContains(t, b.Validate(), "workflow")
}

func TestBundleCountAndEncodedLimit(t *testing.T) {
	b := testBundle()
	b.Workflows = nil
	for i := range 1000 {
		b.Workflows = append(b.Workflows, BundleDefinition{UID: fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ69G%04d", i), Name: "Inspect", Definition: []byte(`{"version":1,"steps":[]}`)})
	}
	require.NoError(t, b.Validate())
	b.Jobs = append(b.Jobs, BundleDefinition{UID: bundleWorkflowUID, Name: "Inspect", Definition: []byte(`{"version":1}`)})
	require.ErrorContains(t, b.Validate(), "1000 definitions")
	b.Jobs = nil
	for i := range b.Workflows {
		b.Workflows[i].Definition = []byte(`{"about":"` + strings.Repeat("x", 17000) + `","version":1,"steps":[]}`)
	}
	require.ErrorContains(t, b.Validate(), "size")
	b.Workflows = nil
	require.NoError(t, b.Validate(), "empty export is valid")
}

func TestBundleTimestampGrammar(t *testing.T) {
	for _, stamp := range []string{"2026-11-04T1:00:00Z", "2026-11-04T00:00:00,5Z", "2026-11-04T00:00:00+24:00", "2026-11-04T00:00:00+01:60", "2026-02-30T00:00:00Z"} {
		b := testBundle()
		b.Source.ExportedAt = stamp
		require.Error(t, b.Validate(), stamp)
	}
	for _, stamp := range []string{"2026-11-04T01:00:00Z", "2024-02-29T00:00:00.123456789-03:30"} {
		b := testBundle()
		b.Source.ExportedAt = stamp
		require.NoError(t, b.Validate(), stamp)
	}
}

func TestBundleOpaqueNumericTokensProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers[uint64](0, ^uint64(0)))
		token := fmt.Sprintf("%d", n)
		spelling := hegel.Draw(ht, hegel.SampledFrom([]string{token, token + ".0", token + "e9999", "-0", "123456789012345678901234567890"}))
		b := testBundle()
		b.Workflows[0].Definition = []byte(`{"version":1,"options":{"n":` + spelling + `},"steps":[{"options":{"n":` + spelling + `}}]}`)
		b.Jobs = []BundleDefinition{{UID: bundleTestUID, Name: "Historical", Definition: []byte(`{"version":1,"options":{"n":` + spelling + `}}`)}}
		raw, err := json.Marshal(b)
		require.NoError(ht, err)
		var parsed Bundle
		require.NoError(ht, json.Unmarshal(raw, &parsed))
		require.Equal(ht, b.Workflows[0].Definition, parsed.Workflows[0].Definition)
		require.Equal(ht, b.Jobs[0].Definition, parsed.Jobs[0].Definition)
	}, hegel.WithTestCases(100))
}

func TestBundleValidationDoesNotMutateProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b := testBundle()
		text := hegel.Draw(ht, hegel.Text())
		raw, err := json.Marshal(map[string]any{"version": 1, "about": text})
		require.NoError(ht, err)
		b.Workflows[0].Definition = raw
		before, err := json.Marshal(b)
		require.NoError(ht, err)
		_ = b.Validate()
		after, err := json.Marshal(b)
		require.NoError(ht, err)
		require.Equal(ht, before, after)
	}, hegel.WithTestCases(100))
}

func TestBundleNameByteBoundsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		b := testBundle()
		name := hegel.Draw(ht, hegel.Text())
		b.Workflows[0].Name = name
		size := len(strings.TrimSpace(name))
		err := b.Validate()
		if size >= 1 && size <= 256 {
			require.NoError(ht, err)
		} else {
			require.ErrorIs(ht, err, ErrInvalid)
		}
	}, hegel.WithTestCases(100))
	for _, size := range []int{255, 256, 257} {
		b := testBundle()
		b.Workflows[0].Name = " \t" + strings.Repeat("é", size/2) + strings.Repeat("x", size%2) + "\n"
		if size <= 256 {
			require.NoError(t, b.Validate())
		} else {
			require.Error(t, b.Validate())
		}
	}
}

func TestBundleNestedStructuralStrictness(t *testing.T) {
	for _, document := range []string{
		`{"version":1,"options":{"x":1,"x":2}}`,
		`{"version":1,"action":{"unknown":true}}`,
		`{"version":1,"trigger":{"unknown":true}}`,
		`{"version":1,"issue":{"unknown":true}}`,
	} {
		b := testBundle()
		b.Jobs = []BundleDefinition{{UID: bundleTestUID, Name: "Inspect", Definition: []byte(document)}}
		require.ErrorIs(t, b.Validate(), ErrInvalid, document)
	}
	b := testBundle()
	b.Workflows[0].Definition = []byte(`{"version":1,"steps":[{"unknown":true}]}`)
	require.ErrorIs(t, b.Validate(), ErrInvalid)
}
