package gctune_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/gctune"
)

// childEnv marks a re-executed test binary. gctune works on process-wide
// runtime state set during package init, and Restore can run only once per
// process, so each scenario runs in a fresh copy of this binary.
const childEnv = "GCTUNE_TEST_CHILD"

// report is what a child observes, in order.
type report struct {
	BeforeRestore int64 // GC percent left by package init
	AfterRestore  int64 // GC percent right after Restore
	AfterFirstGC  int64 // GC percent once the first collection's cleanups ran
}

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		runChild()
		return
	}
	// The parent's own tests must not run with the collector off.
	gctune.Restore()
	os.Exit(m.Run())
}

// gcPercent reads the configured percent without writing it, so it cannot
// race with gctune's cleanup setting it; -1 means off.
func gcPercent() int64 {
	s := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64()) //nolint:gosec // G115: the runtime reports off (-1) as its uint64 bit pattern.
}

func runChild() {
	r := report{BeforeRestore: gcPercent()}
	gctune.Restore()
	r.AfterRestore = gcPercent()
	want := r.AfterRestore
	if v := os.Getenv("WANT_AFTER_GC"); v != "" {
		_, _ = fmt.Sscan(v, &want)
	}
	// Exactly one collection. gctune's cleanup runs asynchronously after it,
	// so watch the setting until the expected value appears or a generous
	// deadline passes.
	runtime.GC()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	giveUp := time.After(5 * time.Second)
watch:
	for r.AfterFirstGC = gcPercent(); r.AfterFirstGC != want; r.AfterFirstGC = gcPercent() {
		select {
		case <-tick.C:
		case <-giveUp:
			break watch
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(r)
}

// runScenario runs a child with GOGC taken only from env, so the caller's own
// setting cannot leak into the scenario.
func runScenario(t *testing.T, env ...string) report {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$") //nolint:gosec // G204: re-executes the current test binary with fixed arguments.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOGC=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, childEnv+"=1")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.Output()
	require.NoError(t, err)
	var r report
	require.NoError(t, json.Unmarshal(out, &r), "child output: %s", out)
	return r
}

func TestInitDisablesTheCollectorAndRestoreReinstatesTheConfiguredPercent(t *testing.T) {
	tests := []struct {
		name string
		gogc string
		want report
	}{
		{
			name: "default GOGC keeps a loose goal until the first collection",
			want: report{BeforeRestore: -1, AfterRestore: 400, AfterFirstGC: 100},
		},
		{
			name: "a low GOGC from the environment comes back after the first collection",
			gogc: "50",
			want: report{BeforeRestore: -1, AfterRestore: 400, AfterFirstGC: 50},
		},
		{
			name: "a GOGC above the startup goal applies at once",
			gogc: "800",
			want: report{BeforeRestore: -1, AfterRestore: 800, AfterFirstGC: 800},
		},
		{
			name: "GOGC=off stays off",
			gogc: "off",
			want: report{BeforeRestore: -1, AfterRestore: -1, AfterFirstGC: -1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := []string{fmt.Sprintf("WANT_AFTER_GC=%d", tt.want.AfterFirstGC)}
			if tt.gogc != "" {
				env = append(env, "GOGC="+tt.gogc)
			}
			got := runScenario(t, env...)
			assert.Equal(t, tt.want.BeforeRestore, got.BeforeRestore, "GC percent during package init")
			assert.Equal(t, tt.want.AfterRestore, got.AfterRestore, "GC percent right after Restore")
			assert.Equal(t, tt.want.AfterFirstGC, got.AfterFirstGC, "GC percent after the first collection")
		})
	}
}
