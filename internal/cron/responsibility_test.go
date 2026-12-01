package cron

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

// Preferences identify configuration, never a responsible actor or installation.
func TestDefinitionResponsibilityPreferences(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		adapter := hegel.Draw(ht, hegel.Text())
		executor := hegel.Draw(ht, hegel.Text())
		got, ok := DefinitionResponsibility(1, adapter, executor, false)
		require.True(ht, ok)
		require.Nil(ht, got.Actor)
		require.Nil(ht, got.Runtime)
		require.Equal(ht, "unknown", got.RuntimeStatus)
		for _, pair := range []struct {
			input  string
			output *string
		}{{adapter, got.Adapter}, {executor, got.Executor}} {
			if strings.TrimSpace(pair.input) == "" {
				require.Nil(ht, pair.output)
			} else {
				require.Equal(ht, pair.input, *pair.output)
			}
		}
	}, hegel.WithTestCases(1000))
}

func TestDefinitionResponsibilityUnusablePreferences(t *testing.T) {
	for _, value := range []any{nil, 42.0, true, map[string]any{"adapter": "nested-runtime"}, []any{"runtime"}, " \t"} {
		got, ok := DefinitionResponsibility(1, value, value, false)
		require.True(t, ok)
		require.Nil(t, got.Adapter, value)
		require.Nil(t, got.Executor, value)
		require.Nil(t, got.Runtime, value)
		require.Equal(t, "unknown", got.RuntimeStatus, value)
	}
}

func TestNativeResponsibilityDoesNotInventIdentity(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		got, ok := DefinitionResponsibility(1, hegel.Draw(ht, hegel.Text()), nil, true)
		require.True(ht, ok)
		require.Nil(ht, got.Actor)
		require.Equal(ht, "owning daemon", *got.Runtime)
		require.Equal(ht, "daemon", got.RuntimeStatus)
	}, hegel.WithTestCases(1000))
}

// Only version 1 has known semantics; any other version infers nothing.
func TestDefinitionResponsibilityRefusesOtherVersions(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		version := hegel.Draw(ht, hegel.Integers[int64](-1000, 1000))
		native := hegel.Draw(ht, hegel.Booleans())
		got, ok := DefinitionResponsibility(version, "adapter-a", "executor-a", native)
		require.Equal(ht, version == 1, ok)
		if !ok {
			require.Equal(ht, Responsibility{}, got)
		}
	}, hegel.WithTestCases(1000))
}

func TestRunResponsibilityPreservesReportedEvidence(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		actor := hegel.Draw(ht, hegel.Text())
		label := hegel.Draw(ht, hegel.Text())
		got := RunResponsibility(actor, &label)
		require.Equal(ht, actor, *got.Actor)
		if strings.TrimSpace(label) == "" {
			require.Nil(ht, got.Runtime)
			require.Equal(ht, "unreported", got.RuntimeStatus)
		} else {
			require.Equal(ht, label, *got.Runtime)
			require.Equal(ht, "reported", got.RuntimeStatus)
		}
	}, hegel.WithTestCases(1000))
	got := RunResponsibility("worker", nil)
	require.Nil(t, got.Runtime)
	require.Equal(t, "unreported", got.RuntimeStatus)
}
