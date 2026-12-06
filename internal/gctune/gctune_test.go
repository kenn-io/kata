package gctune_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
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
	BeforeRestore      int // GC percent left by package init
	AfterRestore       int // GC percent right after Restore
	AfterFirstGC       int // GC percent once the first collection's finalizers ran
	ProcsBeforeRestore int
	ProcsAfterDelay    int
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

// gcPercent reads the current setting; the runtime only exposes it through Set.
func gcPercent() int {
	p := debug.SetGCPercent(-1)
	debug.SetGCPercent(p)
	return p
}

func runChild() {
	r := report{BeforeRestore: gcPercent(), ProcsBeforeRestore: runtime.GOMAXPROCS(0)}
	gctune.Restore()
	r.AfterRestore = gcPercent()
	// gctune reinstates the percent from a cleanup, which runs after a
	// collection. Collect until the expected percent appears, each time
	// waiting for a probe cleanup queued by the same collection to have run.
	// Without an expectation, one collection is enough.
	want, wait := r.AfterRestore, false
	if v := os.Getenv("WANT_AFTER_GC"); v != "" {
		_, _ = fmt.Sscan(v, &want)
		wait = true
	}
	giveUp := time.After(5 * time.Second)
collect:
	for {
		cleaned := make(chan struct{})
		runtime.AddCleanup(new(probe), func(done chan struct{}) { close(done) }, cleaned)
		runtime.GC()
		select {
		case <-cleaned:
		case <-giveUp:
			break collect
		}
		r.AfterFirstGC = gcPercent()
		if !wait || r.AfterFirstGC == want {
			break
		}
	}
	r.ProcsAfterDelay = waitForSchedulerWidth()
	_ = json.NewEncoder(os.Stdout).Encode(r)
}

type probe struct{ _ [16]byte }

// waitForSchedulerWidth returns the scheduler width once Restore's delayed
// reset has moved it off the single P that init ran on, or the width after a
// generous deadline when it never moves.
func waitForSchedulerWidth() int {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	giveUp := time.After(5 * time.Second)
	for {
		if n := runtime.GOMAXPROCS(0); n != 1 {
			return n
		}
		select {
		case <-tick.C:
		case <-giveUp:
			return runtime.GOMAXPROCS(0)
		}
	}
}

// runScenario runs a child with GOGC and GOMAXPROCS taken only from env, so the
// caller's own settings cannot leak into the scenario.
func runScenario(t *testing.T, env ...string) report {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$") //nolint:gosec // G204: re-executes the current test binary with fixed arguments.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOGC=") && !strings.HasPrefix(kv, "GOMAXPROCS=") {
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
			gogc: "",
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

func TestRestoreReturnsTheSchedulerWidthFromTheEnvironment(t *testing.T) {
	got := runScenario(t, "GOMAXPROCS=3")
	assert.Equal(t, 1, got.ProcsBeforeRestore, "package init runs on one P")
	assert.Equal(t, 3, got.ProcsAfterDelay)
}

func TestRestoreReturnsTheDefaultSchedulerWidth(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("needs at least 2 CPUs to tell the default width from the init width")
	}
	got := runScenario(t)
	assert.Equal(t, 1, got.ProcsBeforeRestore, "package init runs on one P")
	assert.Greater(t, got.ProcsAfterDelay, 1, "the default width, not the init width, after the delay")
}
