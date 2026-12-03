package hooks

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestPrune_StartupSeed_TotalsBytesInDir(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 1, 0, 100, 50)
	mustWrite(t, filepath.Join(dir, "2.0.out"), 200)
	p := setupSeededPruner(t, dir, 1024)
	if got := p.Total(); got != 350 {
		t.Fatalf("seed total = %d, want 350", got)
	}
}

func TestPrune_MaybeSweep_OldestGroupFirst(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 50)
	writeHookLogs(t, dir, 20, 0, 100, 50)
	writeHookLogs(t, dir, 30, 0, 100, 50)
	p := setupSeededPruner(t, dir, 250)
	p.MaybeSweep()
	// 450 -> cap 250 -> must delete oldest groups (10.0 and 20.0) leaving 150.
	assertPruned(t, filepath.Join(dir, "10.0.out"))
	assertRetained(t, filepath.Join(dir, "30.0.out"))
}

func TestPrune_AtomicGroup_DeletesOutAndErrTogether(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 50)
	writeHookLogs(t, dir, 20, 0, 100, 50)
	p := setupSeededPruner(t, dir, 100)
	p.MaybeSweep()
	assertPruned(t, filepath.Join(dir, "10.0.out"))
	assertPruned(t, filepath.Join(dir, "10.0.err"))
}

func TestPrune_PartialGroup_NotFatal(t *testing.T) {
	dir := t.TempDir()
	// Only .out exists for this group; .err is missing.
	mustWrite(t, filepath.Join(dir, "10.0.out"), 100)
	writeHookLogs(t, dir, 20, 0, 100, 50)
	p := setupSeededPruner(t, dir, 100)
	p.MaybeSweep()
	assertPruned(t, filepath.Join(dir, "10.0.out"))
}

func TestPrune_AddAfterRun_TriggersSweep(t *testing.T) {
	dir := t.TempDir()
	p := setupSeededPruner(t, dir, 100)
	writeHookLogs(t, dir, 1, 0, 80, 0)
	p.AddRun(groupKey{eventID: 1, hookIndex: 0}, 80, 0, nil)
	writeHookLogs(t, dir, 2, 0, 80, 0)
	p.AddRun(groupKey{eventID: 2, hookIndex: 0}, 80, 0, nil)
	// Total now 160 over cap 100 -> after second AddRun, sweep should run
	// and delete oldest (1.0) leaving 80.
	assertPruned(t, filepath.Join(dir, "1.0.out"))
}

// TestPrune_SkipsActiveGroup pins the contract that MaybeSweep never
// unlinks an in-flight group's .out/.err. Marking 10.0 active blocks
// the oldest group from being deleted; the next-oldest is taken
// instead even though it lives newer in the (event_id, hook_index)
// ordering.
func TestPrune_SkipsActiveGroup(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 50)
	writeHookLogs(t, dir, 20, 0, 100, 50)
	writeHookLogs(t, dir, 30, 0, 100, 50)
	p := setupSeededPruner(t, dir, 200)
	p.SetActiveCheck(func(k groupKey) bool {
		return k.eventID == 10
	})
	p.MaybeSweep()
	assertRetained(t, filepath.Join(dir, "10.0.out"))
	assertPruned(t, filepath.Join(dir, "20.0.out"))
}

// TestPrune_StaleScan_NoDoubleDecrement guards the
// removeStreamLocked accounting: when a file disappears between scan
// and remove (stat-locked path), p.total must not be decremented for
// it. Hand-rolled by faking a stale groupInfo whose file never existed.
func TestPrune_StaleScan_NoDoubleDecrement(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "1.0.out"), 100)
	p := setupSeededPruner(t, dir, 1024)
	startTotal := p.Total()
	stale := groupInfo{
		key:     groupKey{eventID: 999, hookIndex: 0},
		outPath: filepath.Join(dir, "999.0.out"),
	}
	p.mu.Lock()
	p.removeStreamLocked(stale.key, stale.outPath)
	p.mu.Unlock()
	if got := p.Total(); got != startTotal {
		t.Fatalf("stale missing-file delete decremented total: %d -> %d", startTotal, got)
	}
}

// TestPrune_GrownStream_DecrementsFinalOnDiskSize pins that the size a
// deletion subtracts is the one read under p.mu, not the one observed during
// the scan. A worker that is still writing when scanGroups runs must not
// leave p.total permanently above the bytes actually on disk.
func TestPrune_GrownStream_DecrementsFinalOnDiskSize(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "1.0.out"), 100)
	p := setupSeededPruner(t, dir, 1024)

	groups, err := scanGroups(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 {
		t.Fatalf("scanGroups returned %d groups, want 1", len(groups))
	}
	mustWrite(t, filepath.Join(dir, "1.0.out"), 250)

	p.mu.Lock()
	p.total = 250
	p.deleteGroupLocked(groups[0])
	total := p.total
	p.mu.Unlock()

	if total != 0 {
		t.Fatalf("total after deleting a grown stream = %d, want 0", total)
	}
}

// TestPrune_ConcurrentSweep_TotalMatchesDisk pins the spec contract
// that two finishers calling MaybeSweep concurrently never corrupt the
// running total. The deletion phase is serialized under p.mu, so the
// post-condition is that p.total equals the sum of bytes still on disk.
func TestPrune_ConcurrentSweep_TotalMatchesDisk(t *testing.T) {
	dir := t.TempDir()
	const groups = 12
	const perStream = 100
	for i := 1; i <= groups; i++ {
		writeHookLogs(t, dir, i, 0, perStream, perStream)
	}
	p := setupSeededPruner(t, dir, 400)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { ; p.MaybeSweep() })
	}
	wg.Wait()

	var diskBytes int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		diskBytes += info.Size()
	}
	if got := p.Total(); got != diskBytes {
		t.Fatalf("p.Total()=%d, disk=%d (concurrent sweepers got out of sync)", got, diskBytes)
	}
	if diskBytes > 400 {
		t.Fatalf("disk bytes %d > cap 400 after sweeps", diskBytes)
	}
}

func TestPrune_SeedContext_StopsWhenCanceled(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 1, 0, 100, 50)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := newPruner(dir, 1024, log.New(&bytes.Buffer{}, "", 0))
	if err := p.SeedContext(ctx); err == nil {
		t.Fatal("expected canceled error from SeedContext")
	}
	if got := p.Total(); got != 0 {
		t.Fatalf("canceled SeedContext mutated total to %d, want 0", got)
	}
}

func TestPrune_SeedContext_SweepsWhenRunLandedBeforeSeed(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 0)
	writeHookLogs(t, dir, 20, 0, 100, 0)
	p := newPruner(dir, 150, log.New(&bytes.Buffer{}, "", 0))

	// A run finishes before seeding starts; by itself it is under the cap, so
	// AddRun does not sweep yet. Once SeedContext totals pre-existing files, it
	// must sweep down to the cap.
	writeHookLogs(t, dir, 30, 0, 80, 0)
	p.AddRun(groupKey{eventID: 30, hookIndex: 0}, 80, 0, nil)
	assertRetained(t, filepath.Join(dir, "10.0.out"))

	if err := p.SeedContext(t.Context()); err != nil {
		t.Fatalf("SeedContext: %v", err)
	}
	assertPruned(t, filepath.Join(dir, "10.0.out"))
	assertPruned(t, filepath.Join(dir, "20.0.out"))
	assertRetained(t, filepath.Join(dir, "30.0.out"))
	if got := p.Total(); got != 80 {
		t.Fatalf("total after post-seed sweep = %d, want 80", got)
	}
}

func TestPrune_SeedContext_SkipsActiveGroupDuringWalk(t *testing.T) {
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 0)
	// Group 20.0 is currently being written; SeedContext must skip it so the
	// finishing AddRun counts its final bytes once rather than twice.
	writeHookLogs(t, dir, 20, 0, 60, 0)
	p := newPruner(dir, 1024, log.New(&bytes.Buffer{}, "", 0))
	p.SetActiveCheck(func(k groupKey) bool {
		return k.eventID == 20
	})

	if err := p.SeedContext(t.Context()); err != nil {
		t.Fatalf("SeedContext: %v", err)
	}
	if got := p.Total(); got != 100 {
		t.Fatalf("seed total with active group = %d, want 100", got)
	}
	p.SetActiveCheck(nil)
	p.AddRun(groupKey{eventID: 20, hookIndex: 0}, 90, 0, nil)
	if got := p.Total(); got != 190 {
		t.Fatalf("total after active group finished = %d, want 190", got)
	}
}

func TestPrune_SeedContext_CountsMidWalkCompletionOnce(t *testing.T) {
	t.Run("under_cap_retains_all_groups", func(t *testing.T) {
		dir := t.TempDir()
		writeHookLogs(t, dir, 10, 0, 50, 0)
		writeHookLogs(t, dir, 20, 0, 80, 0)
		// 50 + 80 = 130 <= 150. Double-counting 20.0 would reach 210 and prune both groups.
		p := newPruner(dir, 150, log.New(&bytes.Buffer{}, "", 0))
		finished := false
		p.SetActiveCheck(func(k groupKey) bool {
			if k.eventID == 20 && !finished {
				finished = true
				p.AddRun(groupKey{eventID: 20, hookIndex: 0}, 80, 0, nil)
			}
			return false
		})

		if err := p.SeedContext(t.Context()); err != nil {
			t.Fatalf("SeedContext: %v", err)
		}
		assertRetained(t, filepath.Join(dir, "10.0.out"))
		assertRetained(t, filepath.Join(dir, "20.0.out"))
		if got := p.Total(); got != 130 {
			t.Fatalf("total after mid-walk completion = %d, want 130", got)
		}
	})

	t.Run("over_cap_sweeps_oldest_and_matches_disk", func(t *testing.T) {
		dir := t.TempDir()
		writeHookLogs(t, dir, 10, 0, 100, 0)
		writeHookLogs(t, dir, 20, 0, 50, 0)
		p := newPruner(dir, 120, log.New(&bytes.Buffer{}, "", 0))
		finished := false
		p.SetActiveCheck(func(k groupKey) bool {
			if k.eventID == 20 && !finished {
				finished = true
				p.AddRun(groupKey{eventID: 20, hookIndex: 0}, 50, 0, nil)
			}
			return false
		})

		if err := p.SeedContext(t.Context()); err != nil {
			t.Fatalf("SeedContext: %v", err)
		}
		assertPruned(t, filepath.Join(dir, "10.0.out"))
		assertRetained(t, filepath.Join(dir, "20.0.out"))
		if got := p.Total(); got != 50 {
			t.Fatalf("total after mid-walk AddRun sweep = %d, want 50", got)
		}
	})
}

func TestPrune_SeedContext_RetainsFailedRemovalBytes(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory unlink failure requires non-root POSIX permissions")
	}
	dir := t.TempDir()
	writeHookLogs(t, dir, 10, 0, 100, 0)
	writeHookLogs(t, dir, 20, 0, 120, 0)
	p := newPruner(dir, 100, log.New(&bytes.Buffer{}, "", 0))

	triggered := false
	p.SetActiveCheck(func(k groupKey) bool {
		if k.eventID == 20 && !triggered {
			triggered = true
			// Deny unlink in dir so the mid-seed sweep fails to delete 10.0.out;
			// its bytes remain on disk and must stay accounted in p.Total().
			if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: owner-only read/traverse directory mode in test TempDir
				t.Errorf("chmod read-only: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: restore owner-only directory mode for TempDir cleanup
			p.AddRun(groupKey{eventID: 20, hookIndex: 0}, 120, 0, nil)
		}
		return false
	})

	if err := p.SeedContext(t.Context()); err != nil {
		t.Fatalf("SeedContext: %v", err)
	}
	assertRetained(t, filepath.Join(dir, "10.0.out"))
	assertRetained(t, filepath.Join(dir, "20.0.out"))
	if got := p.Total(); got != 220 {
		t.Fatalf("total after failed mid-seed removal = %d, want 220", got)
	}
}

func mustWrite(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setupSeededPruner builds a pruner with a discarded-log writer and
// runs SeedContext, failing the test if seeding errors.
func setupSeededPruner(t *testing.T, dir string, capBytes int64) *pruner {
	t.Helper()
	p := newPruner(dir, capBytes, log.New(&bytes.Buffer{}, "", 0))
	if err := p.SeedContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeHookLogs writes the .out and .err pair for a (eventID, hookIndex)
// group with the given byte sizes.
func writeHookLogs(t *testing.T, dir string, eventID, hookIndex, outSize, errSize int) {
	t.Helper()
	mustWrite(t, filepath.Join(dir, fmt.Sprintf("%d.%d.out", eventID, hookIndex)), outSize)
	mustWrite(t, filepath.Join(dir, fmt.Sprintf("%d.%d.err", eventID, hookIndex)), errSize)
}

// assertPruned fails the test if path still exists on disk.
func assertPruned(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("expected %s to be pruned, but it still exists", path)
	}
}

// assertRetained fails the test if path does not exist on disk.
func assertRetained(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected %s to be retained: %v", path, err)
	}
}
