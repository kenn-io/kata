package hooks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type pruner struct {
	mu       sync.Mutex
	dir      string
	capBytes int64
	total    int64
	runSeq   uint64
	// completedDuringSeed is non-nil while SeedContext is walking p.dir and
	// maps each group finished during the walk to its remaining on-disk bytes.
	completedDuringSeed map[groupKey]int64
	// removedDuringSeed records individual stream paths confirmed gone during
	// a concurrent SeedContext walk so failed removals stay counted.
	removedDuringSeed map[string]struct{}
	daemonLog         *log.Logger
	// isActive returns true for (event_id, hook_index) pairs that still
	// have a running worker writing to .out/.err. The dispatcher wires
	// this to its in-flight registry; tests that don't care can leave
	// it nil (treated as "no group is active").
	isActive func(groupKey) bool
}

func newPruner(dir string, capBytes int64, daemonLog *log.Logger) *pruner {
	if daemonLog == nil {
		daemonLog = log.New(io.Discard, "", 0)
	}
	return &pruner{dir: dir, capBytes: capBytes, daemonLog: daemonLog}
}

// SetActiveCheck wires in the dispatcher's "is this group still being
// written?" predicate. Must be called before workers start running so
// MaybeSweep observes a consistent view. nil clears the predicate.
func (p *pruner) SetActiveCheck(fn func(groupKey) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isActive = fn
}

type walkedFile struct {
	path    string
	key     groupKey
	isGroup bool
	size    int64
}

// SeedContext walks the output dir once, totaling current bytes while honoring
// cancellation. Runs that finish during the walk are reconciled by group key,
// and removals are reconciled per stream path so each remaining file is counted
// once. If hook runs completed before or during the walk and disk usage exceeds
// the cap, it triggers a sweep once seeding finishes.
func (p *pruner) SeedContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("seed pruner: %w", err)
	}
	p.mu.Lock()
	p.completedDuringSeed = make(map[groupKey]int64)
	p.removedDuringSeed = make(map[string]struct{})
	isActive := p.isActive
	p.mu.Unlock()

	var walked []walkedFile
	err := filepath.WalkDir(p.dir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		key, _, isGroup := classifyEntry(d.Name())
		if isGroup && isActive != nil && isActive(key) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		walked = append(walked, walkedFile{path: path, key: key, isGroup: isGroup, size: info.Size()})
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.mu.Lock()
		p.completedDuringSeed = nil
		p.removedDuringSeed = nil
		p.mu.Unlock()
		return fmt.Errorf("seed pruner: %w", err)
	}
	p.mu.Lock()
	completed := p.completedDuringSeed
	removed := p.removedDuringSeed
	p.completedDuringSeed = nil
	p.removedDuringSeed = nil

	var total int64
	for _, f := range walked {
		if _, gone := removed[f.path]; gone {
			continue
		}
		if f.isGroup {
			if _, finished := completed[f.key]; finished {
				continue
			}
		}
		total += f.size
	}
	for _, size := range completed {
		total += size
	}
	p.total = total
	shouldSweep := p.runSeq > 0 && p.total > p.capBytes
	p.mu.Unlock()
	if shouldSweep {
		p.MaybeSweep()
	}
	return nil
}

func (p *pruner) Total() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// AddRun records the byte counts produced by one finished run and, if over cap,
// triggers MaybeSweep. When clearActive is non-nil, it runs under p.mu so
// clearing the active marker and updating seed/total accounting happen
// atomically with respect to SeedContext.
func (p *pruner) AddRun(key groupKey, outBytes, errBytes int64, clearActive func()) {
	delta := outBytes + errBytes
	p.mu.Lock()
	if clearActive != nil {
		clearActive()
	}
	p.runSeq++
	if p.completedDuringSeed != nil {
		p.completedDuringSeed[key] += delta
	}
	p.total += delta
	over := p.total > p.capBytes
	p.mu.Unlock()
	if over {
		p.MaybeSweep()
	}
}

type groupKey struct {
	eventID   int64
	hookIndex int
}

type groupInfo struct {
	key     groupKey
	outPath string
	errPath string
}

// MaybeSweep is a no-op if total <= cap. Otherwise it rescans the dir,
// sorts groups by (event_id, hook_index) ascending (oldest first),
// and deletes groups until total <= cap. Active (in-flight) groups
// are skipped so a finishing run never deletes another worker's
// still-open .out/.err files. Errors are logged but never returned.
func (p *pruner) MaybeSweep() {
	p.mu.Lock()
	if p.total <= p.capBytes {
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()

	groups, err := scanGroups(p.dir)
	if err != nil {
		p.daemonLog.Printf("hooks: prune scan: %v", err)
		return
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].key.eventID != groups[j].key.eventID {
			return groups[i].key.eventID < groups[j].key.eventID
		}
		return groups[i].key.hookIndex < groups[j].key.hookIndex
	})

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range groups {
		if p.total <= p.capBytes {
			return
		}
		if p.isActive != nil && p.isActive(g.key) {
			continue
		}
		p.deleteGroupLocked(g)
	}
}

// deleteGroupLocked removes the .out and .err of one group. Caller
// holds p.mu so total accounting stays consistent. Missing files are
// silent (already gone is fine); other errors are logged.
func (p *pruner) deleteGroupLocked(g groupInfo) {
	p.removeStreamLocked(g.key, g.outPath)
	p.removeStreamLocked(g.key, g.errPath)
}

// removeStreamLocked removes one captured stream file and decrements
// the running total by its current on-disk size. Caller holds p.mu.
// The size is re-stat'd inside the lock so a stale scan can't
// double-subtract bytes already removed by a concurrent sweep:
// ErrNotExist short-circuits with no decrement, and a successful
// remove subtracts whatever the file weighed at the moment we owned it.
func (p *pruner) removeStreamLocked(key groupKey, path string) {
	if path == "" {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if p.removedDuringSeed != nil {
				p.removedDuringSeed[path] = struct{}{}
			}
		} else {
			p.daemonLog.Printf("hooks: prune stat %s: %v", path, err)
		}
		return
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if p.removedDuringSeed != nil {
				p.removedDuringSeed[path] = struct{}{}
			}
		} else {
			p.daemonLog.Printf("hooks: prune remove %s: %v", path, err)
		}
		return
	}
	p.total -= st.Size()
	if p.removedDuringSeed != nil {
		p.removedDuringSeed[path] = struct{}{}
	}
	if p.completedDuringSeed != nil {
		if remaining, ok := p.completedDuringSeed[key]; ok {
			p.completedDuringSeed[key] = max(0, remaining-st.Size())
		}
	}
}

// parseStem splits "<event_id>.<hook_index>" into its key. Returns
// false for any name that doesn't match (caller skips silently).
func parseStem(stem string) (groupKey, bool) {
	dot := strings.IndexByte(stem, '.')
	if dot <= 0 {
		return groupKey{}, false
	}
	evID, err1 := strconv.ParseInt(stem[:dot], 10, 64)
	hookIdx, err2 := strconv.Atoi(stem[dot+1:])
	if err1 != nil || err2 != nil {
		return groupKey{}, false
	}
	return groupKey{eventID: evID, hookIndex: hookIdx}, true
}

// classifyEntry pulls the (.out|.err) suffix and the parsed key from a
// directory entry. The bool is false for unrelated files (no suffix
// or unparseable stem).
func classifyEntry(name string) (key groupKey, stream string, ok bool) {
	var stem string
	switch {
	case strings.HasSuffix(name, ".out"):
		stream = "out"
		stem = strings.TrimSuffix(name, ".out")
	case strings.HasSuffix(name, ".err"):
		stream = "err"
		stem = strings.TrimSuffix(name, ".err")
	default:
		return groupKey{}, "", false
	}
	k, ok := parseStem(stem)
	if !ok {
		return groupKey{}, "", false
	}
	return k, stream, true
}

// scanGroups lists output files and groups by (event_id, hook_index).
// Filenames are <event_id>.<hook_index>.{out,err}. Files that don't
// match the pattern are ignored.
func scanGroups(dir string) ([]groupInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	byKey := make(map[groupKey]*groupInfo)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		key, stream, ok := classifyEntry(e.Name())
		if !ok {
			continue
		}
		recordEntry(byKey, dir, e.Name(), key, stream)
	}
	out := make([]groupInfo, 0, len(byKey))
	for _, g := range byKey {
		out = append(out, *g)
	}
	return out, nil
}

func recordEntry(byKey map[groupKey]*groupInfo, dir, name string, k groupKey, stream string) {
	g := byKey[k]
	if g == nil {
		g = &groupInfo{key: k}
		byKey[k] = g
	}
	full := filepath.Join(dir, name)
	if stream == "out" {
		g.outPath = full
	} else {
		g.errPath = full
	}
}
