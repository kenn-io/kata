package federation

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPartitionRelayPushUnitsAndBatchPrepExhaustive(t *testing.T) {
	t.Run("close reopen spans are indivisible and overlapping spans merge", func(t *testing.T) {
		events := []relayPushUnitEvent{
			{Sequence: 1, Type: "issue.updated", IssueUID: "h1", Subject: "h1"},
			{Sequence: 2, Type: "issue.closed", IssueUID: "a", Subject: "a"},
			{Sequence: 3, Type: "issue.closed", IssueUID: "b", Subject: "b"},
			{Sequence: 4, Type: "issue.reopened", IssueUID: "a", Subject: "a"},
			{Sequence: 5, Type: "issue.updated", IssueUID: "h2", Subject: "h2"},
			{Sequence: 6, Type: "issue.reopened", IssueUID: "b", Subject: "b"},
			{Sequence: 7, Type: "issue.updated", IssueUID: "h3", Subject: "h3"},
		}
		units := partitionRelayPushUnits(events)
		require.Equal(t, []relayPushUnit{
			{Start: 0, End: 1},
			{Start: 1, End: 6}, // overlapping [1,4) and [2,6) merged into [1,6)
			{Start: 6, End: 7},
		}, units)
	})

	t.Run("claim cutoff stops safely whenever close/reopen crosses cutoff or batch cap", func(t *testing.T) {
		// Case 1: close/reopen unit crosses ClaimCutIdx inside pending.
		events := []relayPushUnitEvent{
			{Sequence: 1, Type: "issue.updated", IssueUID: "g1", Subject: "g1"},
			{Sequence: 2, Type: "issue.closed", IssueUID: "g2", Subject: "g2"},
			{Sequence: 3, Type: "issue.updated", IssueUID: "g3", Subject: "g3"},
			{Sequence: 4, Type: "issue.reopened", IssueUID: "g2", Subject: "g2"},
		}
		units := partitionRelayPushUnits(events)
		for cutIdx := 2; cutIdx <= 3; cutIdx++ {
			dec := planRelayBatchPrep(relayBatchPrepInput{
				BatchLen:          len(events),
				MaxBatchEnvelopes: 10,
				FitPrefixLen:      len(events),
				HasClaimCutoff:    true,
				ClaimCutIdx:       cutIdx,
				Units:             units,
				TrailingSpanStart: -1,
			})
			require.Equal(t, relayBatchStopClaim, dec.Action, "cutIdx=%d must stop claim instead of deferring or splitting", cutIdx)
		}

		// Case 2: trailing reopen after pending crosses claim cutoff.
		dec := planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:             3,
			MaxBatchEnvelopes:    10,
			FitPrefixLen:         3,
			HasClaimCutoff:       true,
			ClaimCutIdx:          3,
			Units:                []relayPushUnit{{0, 1}, {1, 2}, {2, 3}},
			TrailingSpanStart:    1,
			TrailingExtra:        2,
			TrailingIssues:       []string{"g2"},
			TrailingCrossesClaim: true,
		})
		require.Equal(t, relayBatchStopClaim, dec.Action)

		// Case 3: trailing reopen within claim cutoff but exceeding MaxBatchEnvelopes.
		dec = planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:             3,
			MaxBatchEnvelopes:    4,
			FitPrefixLen:         3,
			HasClaimCutoff:       true,
			ClaimCutIdx:          3,
			Units:                []relayPushUnit{{0, 1}, {1, 2}, {2, 3}},
			TrailingSpanStart:    0,
			TrailingExtra:        2,
			TrailingIssues:       []string{"g1"},
			TrailingCrossesClaim: false,
		})
		require.Equal(t, relayBatchStopClaim, dec.Action)

		// Case 4: trailing reopen within claim cutoff and within MaxBatchEnvelopes extends cleanly.
		dec = planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:             3,
			MaxBatchEnvelopes:    5,
			FitPrefixLen:         3,
			HasClaimCutoff:       true,
			ClaimCutIdx:          3,
			Units:                []relayPushUnit{{0, 1}, {1, 2}, {2, 3}},
			TrailingSpanStart:    0,
			TrailingExtra:        2,
			TrailingIssues:       []string{"g1"},
			TrailingCrossesClaim: false,
		})
		require.Equal(t, relayBatchExtend, dec.Action)
		require.Equal(t, 5, dec.Count)
	})

	t.Run("normal sync trims, extends, or defers without splitting close/reopen", func(t *testing.T) {
		// Trailing span starting at index > 0 trims before the span.
		dec := planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:          4,
			MaxBatchEnvelopes: 4,
			FitPrefixLen:      4,
			Units:             []relayPushUnit{{0, 1}, {1, 2}, {2, 3}, {3, 4}},
			TrailingSpanStart: 2,
			TrailingExtra:     2,
			TrailingIssues:    []string{"r1"},
		})
		require.Equal(t, relayBatchTrim, dec.Action)
		require.Equal(t, 2, dec.Count)

		// Trailing span starting at index 0 that fits in MaxBatchEnvelopes extends.
		dec = planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:          3,
			MaxBatchEnvelopes: 5,
			FitPrefixLen:      3,
			Units:             []relayPushUnit{{0, 1}, {1, 2}, {2, 3}},
			TrailingSpanStart: 0,
			TrailingExtra:     2,
			TrailingIssues:    []string{"r1"},
		})
		require.Equal(t, relayBatchExtend, dec.Action)
		require.Equal(t, 5, dec.Count)

		// Trailing span starting at index 0 exceeding MaxBatchEnvelopes defers.
		dec = planRelayBatchPrep(relayBatchPrepInput{
			BatchLen:          4,
			MaxBatchEnvelopes: 4,
			FitPrefixLen:      4,
			Units:             []relayPushUnit{{0, 1}, {1, 2}, {2, 3}, {3, 4}},
			TrailingSpanStart: 0,
			TrailingExtra:     2,
			TrailingIssues:    []string{"r1"},
		})
		require.Equal(t, relayBatchDefer, dec.Action)
		require.Equal(t, []string{"r1"}, dec.DeferSubjects)
	})
}

// Executable state-machine model verifying relay push holds, retry, lost reply,
// hub backup rewind, unrelated epoch reset, cross-page close/reopen deferral,
// and interactive claim cutoffs across all combinations of fault injections.
type modelEvent struct {
	localID   int
	sourceUID string
	evType    string
	subject   string
	joined    string
	poisoned  bool
}

type modelOutboxRow struct {
	seq     int64
	epoch   int64
	ev      modelEvent
	emitted bool
	acked   bool
}

type modelHold struct {
	id        int
	epoch     int64
	subjects  map[string]bool
	envelopes []modelOutboxRow
}

type modelSim struct {
	t                 *testing.T
	epoch             int64
	nextSeq           int64
	nextHoldID        int
	pageLimit         int
	maxAccept         int
	outbox            []modelOutboxRow
	emittedThrough    map[int64]int64
	ackedThrough      map[int64]int64
	holds             []*modelHold
	hubAccepted       map[int64]int64
	hubInbox          map[string]bool
	hubPoisonDisabled map[string]bool
	allEvents         []modelEvent
}

func newModelSim(t *testing.T, pageLimit, maxAccept int, events []modelEvent) *modelSim {
	t.Helper()
	s := &modelSim{
		t:                 t,
		epoch:             1,
		pageLimit:         pageLimit,
		maxAccept:         maxAccept,
		emittedThrough:    map[int64]int64{},
		ackedThrough:      map[int64]int64{},
		hubAccepted:       map[int64]int64{},
		hubInbox:          map[string]bool{},
		hubPoisonDisabled: map[string]bool{},
		allEvents:         slices.Clone(events),
	}
	for _, ev := range events {
		s.enqueue(ev)
	}
	s.assertInvariants("init")
	return s
}

func (s *modelSim) enqueue(ev modelEvent) {
	s.nextSeq++
	s.outbox = append(s.outbox, modelOutboxRow{seq: s.nextSeq, epoch: s.epoch, ev: ev})
}

func (s *modelSim) heldSourceUIDs() map[string]bool {
	held := map[string]bool{}
	for _, h := range s.holds {
		for _, r := range h.envelopes {
			held[r.ev.sourceUID] = true
		}
	}
	return held
}

func (s *modelSim) assertInvariants(step string) {
	s.t.Helper()
	// 1. Backup cursor invariant: acknowledged_through <= emitted_through for every epoch.
	for ep, ack := range s.ackedThrough {
		require.LessOrEqual(s.t, ack, s.emittedThrough[ep], "%s: epoch %d acked %d > emitted %d", step, ep, ack, s.emittedThrough[ep])
	}
	// 2. Backup outbox invariant: no row is acknowledged without being emitted,
	// and no held row is ever marked acknowledged.
	held := s.heldSourceUIDs()
	for _, r := range s.outbox {
		if r.acked {
			require.True(s.t, r.emitted, "%s: seq %d acked without emitted", step, r.seq)
			require.False(s.t, held[r.ev.sourceUID], "%s: held source %s marked acked", step, r.ev.sourceUID)
		}
	}
}

func (s *modelSim) pending(limit int) []modelOutboxRow {
	held := s.heldSourceUIDs()
	var out []modelOutboxRow
	for i := range s.outbox {
		r := &s.outbox[i]
		if r.epoch != s.epoch || r.acked || held[r.ev.sourceUID] {
			continue
		}
		out = append(out, *r)
		if len(out) == limit {
			break
		}
	}
	for _, r := range out {
		for i := range s.outbox {
			if s.outbox[i].seq == r.seq {
				s.outbox[i].emitted = true
			}
		}
		if r.seq > s.emittedThrough[s.epoch] {
			s.emittedThrough[s.epoch] = r.seq
		}
	}
	s.assertInvariants("pending")
	return out
}

func (s *modelSim) ack(through int64) {
	if through <= s.ackedThrough[s.epoch] {
		return
	}
	held := s.heldSourceUIDs()
	for i := range s.outbox {
		r := &s.outbox[i]
		if r.epoch != s.epoch || r.acked || r.seq <= s.ackedThrough[s.epoch] || r.seq > through {
			continue
		}
		if held[r.ev.sourceUID] {
			continue
		}
		require.True(s.t, r.emitted, "ack skips unemitted seq %d", r.seq)
		r.acked = true
	}
	s.ackedThrough[s.epoch] = through
	s.assertInvariants("ack")
}

func (s *modelSim) hubAccept(batch []modelOutboxRow) (int64, bool) {
	// Verify no sent batch splits a close from a pending reopen of the same issue.
	openClose := map[string]bool{}
	for _, r := range batch {
		switch r.ev.evType {
		case "issue.closed":
			openClose[r.ev.subject] = true
		case "issue.reopened":
			delete(openClose, r.ev.subject)
		}
	}
	if len(openClose) > 0 {
		held := s.heldSourceUIDs()
		lastSeq := batch[len(batch)-1].seq
		for _, r := range s.outbox {
			if r.epoch == s.epoch && !r.acked && !held[r.ev.sourceUID] && r.seq > lastSeq && r.ev.evType == "issue.reopened" && openClose[r.ev.subject] {
				s.t.Fatalf("sent batch split issue.closed(%s) from pending issue.reopened at seq %d", r.ev.subject, r.seq)
			}
		}
	}
	// Reject if any unaccepted event is currently poisoned.
	for _, r := range batch {
		if r.seq <= s.hubAccepted[s.epoch] {
			continue
		}
		if r.ev.poisoned && !s.hubPoisonDisabled[r.ev.sourceUID] {
			return s.hubAccepted[s.epoch], false
		}
	}
	through := s.hubAccepted[s.epoch]
	for _, r := range batch {
		if r.seq > through {
			through = r.seq
			s.hubInbox[r.ev.sourceUID] = true
		}
	}
	s.hubAccepted[s.epoch] = through
	return through, true
}

func (s *modelSim) holdGroup(seedSubjects []string, explicitSeqs map[int64]bool) {
	subj := map[string]bool{}
	for _, x := range seedSubjects {
		subj[x] = true
	}
	held := s.heldSourceUIDs()
	var unacked []modelOutboxRow
	for _, r := range s.outbox {
		if r.epoch == s.epoch && !r.acked && !held[r.ev.sourceUID] {
			unacked = append(unacked, r)
		}
	}
	matched := map[int64]bool{}
	for _, r := range unacked {
		if explicitSeqs[r.seq] {
			matched[r.seq] = true
			subj[r.ev.subject] = true
			if r.ev.joined != "" {
				subj[r.ev.joined] = true
			}
		}
	}
	for {
		changed := false
		for _, r := range unacked {
			if matched[r.seq] {
				continue
			}
			if subj[r.ev.subject] || (r.ev.joined != "" && subj[r.ev.joined]) {
				matched[r.seq] = true
				subj[r.ev.subject] = true
				if r.ev.joined != "" {
					subj[r.ev.joined] = true
				}
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	var envs []modelOutboxRow
	for _, r := range unacked {
		if matched[r.seq] {
			envs = append(envs, r)
		}
	}
	s.nextHoldID++
	s.holds = append(s.holds, &modelHold{
		id:        s.nextHoldID,
		epoch:     s.epoch,
		subjects:  subj,
		envelopes: envs,
	})
	s.assertInvariants("hold")
}

func (s *modelSim) deferGroup(subjects []string) {
	subj := map[string]bool{}
	for _, x := range subjects {
		subj[x] = true
	}
	held := s.heldSourceUIDs()
	var moved []modelOutboxRow
	var kept []modelOutboxRow
	for _, r := range s.outbox {
		if r.epoch == s.epoch && !r.acked && !held[r.ev.sourceUID] && (subj[r.ev.subject] || (r.ev.joined != "" && subj[r.ev.joined])) {
			moved = append(moved, r)
		} else {
			kept = append(kept, r)
		}
	}
	require.NotEmpty(s.t, moved)
	s.outbox = kept
	for _, r := range moved {
		s.enqueue(r.ev)
	}
	s.assertInvariants("defer")
}

func (s *modelSim) retryAllHolds() {
	holds := s.holds
	s.holds = nil
	for _, h := range holds {
		inPlace := h.epoch == s.epoch
		if inPlace {
			for _, env := range h.envelopes {
				if env.seq <= s.ackedThrough[s.epoch] {
					inPlace = false
					break
				}
			}
		}
		if inPlace {
			continue
		}
		drop := map[string]bool{}
		for _, env := range h.envelopes {
			drop[env.ev.sourceUID] = true
		}
		s.outbox = slices.DeleteFunc(s.outbox, func(r modelOutboxRow) bool {
			return !r.acked && drop[r.ev.sourceUID]
		})
		for _, env := range h.envelopes {
			if !s.hubInbox[env.ev.sourceUID] {
				s.enqueue(env.ev)
			}
		}
	}
	s.assertInvariants("retryAllHolds")
}

func (s *modelSim) hubBackupRewind(toSeq int64) {
	s.hubAccepted[s.epoch] = toSeq
	for i := range s.outbox {
		r := &s.outbox[i]
		if r.epoch == s.epoch && r.seq > toSeq {
			r.acked = false
			r.emitted = false
			delete(s.hubInbox, r.ev.sourceUID)
		}
	}
	if s.ackedThrough[s.epoch] > toSeq {
		s.ackedThrough[s.epoch] = toSeq
		s.emittedThrough[s.epoch] = toSeq
	}
	s.assertInvariants("hubBackupRewind")
}

func (s *modelSim) unrelatedRootReset() {
	s.epoch++
	s.assertInvariants("unrelatedRootReset")
}

func (s *modelSim) syncStep(claimCutoff int, dropFirstAck bool) error {
	// Lost-ACK reconciliation when emitted > acked during claim or after failure.
	if claimCutoff > 0 && s.emittedThrough[s.epoch] > s.ackedThrough[s.epoch] {
		if s.hubAccepted[s.epoch] > s.ackedThrough[s.epoch] {
			s.ack(s.hubAccepted[s.epoch])
		}
	}
	pend := s.pending(min(s.pageLimit, s.maxAccept))
	if len(pend) == 0 {
		return nil
	}
	unitEvents := make([]relayPushUnitEvent, len(pend))
	claimCutIdx := len(pend)
	for i, r := range pend {
		unitEvents[i] = relayPushUnitEvent{Sequence: r.seq, Type: r.ev.evType, IssueUID: r.ev.subject, Subject: r.ev.subject}
		if claimCutoff > 0 && r.ev.localID > claimCutoff && claimCutIdx == len(pend) {
			claimCutIdx = i
		}
	}
	units := partitionRelayPushUnits(unitEvents)
	scope := unitEvents
	if claimCutoff > 0 && claimCutIdx < len(unitEvents) {
		scope = unitEvents[:claimCutIdx]
	}
	closedIssues, earliestOpen := unmatchedClosedRelayIssues(scope)
	trailingStart, trailingExtra := -1, 0
	var trailingIssues []string
	trailingCrossesClaim := false
	if len(closedIssues) > 0 {
		held := s.heldSourceUIDs()
		lastSeq := pend[len(pend)-1].seq
		seed := map[string]bool{}
		for _, c := range closedIssues {
			seed[c] = true
		}
		var reopenSeq int64
		var reopenLocalID int
		for _, r := range s.outbox {
			if r.epoch == s.epoch && !r.acked && !held[r.ev.sourceUID] && r.seq > lastSeq && r.ev.evType == "issue.reopened" && seed[r.ev.subject] {
				if r.seq > reopenSeq {
					reopenSeq = r.seq
					reopenLocalID = r.ev.localID
				}
				if !slices.Contains(trailingIssues, r.ev.subject) {
					trailingIssues = append(trailingIssues, r.ev.subject)
				}
			}
		}
		if reopenSeq > 0 {
			for _, r := range s.outbox {
				if r.epoch == s.epoch && !r.acked && !held[r.ev.sourceUID] && r.seq > lastSeq && r.seq <= reopenSeq {
					trailingExtra++
				}
			}
			for _, u := range trailingIssues {
				if idx, ok := earliestOpen[u]; ok && (trailingStart < 0 || idx < trailingStart) {
					trailingStart = idx
				}
			}
			if claimCutoff > 0 && (claimCutIdx < len(pend) || reopenLocalID > claimCutoff) {
				trailingCrossesClaim = true
			}
		}
	}

	dec := planRelayBatchPrep(relayBatchPrepInput{
		BatchLen:             len(pend),
		MaxBatchEnvelopes:    s.maxAccept,
		FitPrefixLen:         len(pend),
		HasClaimCutoff:       claimCutoff > 0,
		ClaimCutIdx:          claimCutIdx,
		Units:                units,
		TrailingSpanStart:    trailingStart,
		TrailingExtra:        trailingExtra,
		TrailingIssues:       trailingIssues,
		TrailingCrossesClaim: trailingCrossesClaim,
	})
	switch dec.Action {
	case relayBatchStopClaim:
		return fmt.Errorf("claim stopped safely")
	case relayBatchTrim:
		if dec.Count == 0 {
			return nil
		}
		pend = pend[:dec.Count]
	case relayBatchExtend:
		pend = s.pending(dec.Count)
	case relayBatchDefer:
		s.deferGroup(dec.DeferSubjects)
		return nil
	}

	through, ok := s.hubAccept(pend)
	if ok {
		if !dropFirstAck {
			s.ack(through)
		}
		return nil
	}
	// Reconcile hub cursor before bisecting.
	if s.hubAccepted[s.epoch] > s.ackedThrough[s.epoch] {
		s.ack(s.hubAccepted[s.epoch])
		return nil
	}
	// Binary search over atomic units.
	uEvents := make([]relayPushUnitEvent, len(pend))
	for i, r := range pend {
		uEvents[i] = relayPushUnitEvent{Sequence: r.seq, Type: r.ev.evType, IssueUID: r.ev.subject, Subject: r.ev.subject}
	}
	bUnits := partitionRelayPushUnits(uEvents)
	lo, hi := 0, len(bUnits)
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		left := pend[bUnits[lo].Start:bUnits[mid-1].End]
		if t, accepted := s.hubAccept(left); accepted {
			s.ack(t)
			lo = mid
		} else {
			hi = mid
		}
	}
	failUnit := bUnits[lo]
	failRows := pend[failUnit.Start:failUnit.End]
	explicit := map[int64]bool{}
	var seeds []string
	for _, r := range failRows {
		explicit[r.seq] = true
		seeds = append(seeds, r.ev.subject)
		if r.ev.joined != "" {
			seeds = append(seeds, r.ev.joined)
		}
	}
	s.holdGroup(seeds, explicit)
	return nil
}

func TestRelayPushHoldStateMachineModel(t *testing.T) {
	// Scenario matrix exercising hold, retry (Case A & Case B), lost ACK,
	// hub backup rewind, unrelated root reset, overlapping close/reopen spans,
	// and >= 3 task group claim cutoffs.
	scenarios := []struct {
		name               string
		events             []modelEvent
		poisonInsideSpan   bool
		claimCutoff        int
		claimMustStopAbove int
	}{
		{
			name: "poison_outside_span",
			events: []modelEvent{
				{localID: 1, sourceUID: "e1", evType: "issue.created", subject: "healthy1"},
				{localID: 2, sourceUID: "e2", evType: "issue.closed", subject: "recA"},
				{localID: 3, sourceUID: "e3", evType: "issue.updated", subject: "healthy2"},
				{localID: 4, sourceUID: "e4", evType: "issue.updated", subject: "healthy3"},
				{localID: 5, sourceUID: "e5", evType: "issue.reopened", subject: "recA"},
				{localID: 6, sourceUID: "e6", evType: "issue.updated", subject: "badB", poisoned: true},
				{localID: 7, sourceUID: "e7", evType: "issue.linked", subject: "linkedL", joined: "badB"},
				{localID: 8, sourceUID: "e8", evType: "issue.created", subject: "healthy4"},
			},
			poisonInsideSpan:   false,
			claimCutoff:        3,
			claimMustStopAbove: 3,
		},
		{
			name: "poison_inside_span",
			events: []modelEvent{
				{localID: 1, sourceUID: "e1", evType: "issue.created", subject: "healthy1"},
				{localID: 2, sourceUID: "e2", evType: "issue.closed", subject: "recA"},
				{localID: 3, sourceUID: "e3", evType: "issue.updated", subject: "badB", poisoned: true},
				{localID: 4, sourceUID: "e4", evType: "issue.updated", subject: "healthy2"},
				{localID: 5, sourceUID: "e5", evType: "issue.updated", subject: "healthy3"},
				{localID: 6, sourceUID: "e6", evType: "issue.reopened", subject: "recA"},
				{localID: 7, sourceUID: "e7", evType: "issue.linked", subject: "linkedL", joined: "badB"},
				{localID: 8, sourceUID: "e8", evType: "issue.created", subject: "healthy4"},
			},
			poisonInsideSpan:   true,
			claimCutoff:        3,
			claimMustStopAbove: 4,
		},
	}

	for _, sc := range scenarios {
		for _, pageLimit := range []int{2, 3, 4, 8} {
			for _, maxAccept := range []int{4, 8} {
				if pageLimit > maxAccept {
					continue
				}
				for _, withLostAck := range []bool{false, true} {
					for _, withRewind := range []bool{false, true} {
						for _, withReset := range []bool{false, true} {
							name := fmt.Sprintf("%s/page=%d/max=%d/lostAck=%v/rewind=%v/reset=%v", sc.name, pageLimit, maxAccept, withLostAck, withRewind, withReset)
							t.Run(name, func(t *testing.T) {
								sim := newModelSim(t, pageLimit, maxAccept, sc.events)

								// 1. Claim cutoff inside a close/reopen span must stop safely
								// rather than deferring or silently skipping required pre-cutoff changes.
								err := sim.syncStep(sc.claimCutoff, false)
								if pageLimit >= sc.claimMustStopAbove {
									require.Error(t, err)
								}

								// 2. Normal sync with optional lost ACK drains healthy tasks and holds poisoned group.
								for i := range 30 {
									require.NoError(t, sim.syncStep(0, withLostAck && i == 0))
								}
								require.True(t, sim.hubInbox["e1"], "healthy1 must sync")
								require.True(t, sim.hubInbox["e8"], "healthy4 must sync")
								require.False(t, sim.hubInbox["e7"], "linkedL must remain held with badB")
								require.NotEmpty(t, sim.holds)
								if !sc.poisonInsideSpan {
									require.True(t, sim.hubInbox["e2"], "recA close must sync")
									require.True(t, sim.hubInbox["e5"], "recA reopen must sync")
									require.True(t, sim.hubInbox["e3"], "healthy2 must sync")
									require.True(t, sim.hubInbox["e4"], "healthy3 must sync")
									require.False(t, sim.hubInbox["e6"], "poisoned badB must remain held")
								} else {
									require.False(t, sim.hubInbox["e3"], "poisoned badB must remain held")
									// Close/reopen span is never split: either deferred and synced whole
									// (when span > maxAccept) or held whole with the poisoned event inside it.
									require.Equal(t, sim.hubInbox["e2"], sim.hubInbox["e6"], "close/reopen span must never split")
									if maxAccept == 4 {
										require.True(t, sim.hubInbox["e2"], "deferred recA must sync when span > maxAccept")
										require.True(t, sim.hubInbox["e4"], "healthy2 must sync after recA defers")
										require.True(t, sim.hubInbox["e5"], "healthy3 must sync after recA defers")
									} else {
										require.False(t, sim.hubInbox["e2"], "overlapping close/reopen span containing poison must be held whole")
									}
								}

								// 3. Optional hub backup rewind reopens healthy work without violating invariants.
								if withRewind {
									sim.hubBackupRewind(1)
									for range 30 {
										require.NoError(t, sim.syncStep(0, false))
									}
									require.True(t, sim.hubInbox["e8"])
								}

								// 4. Optional unrelated root reset advances epoch while holds survive.
								if withReset {
									sim.unrelatedRootReset()
								}

								// 5. Clear poison, retry holds (exercising Case B tail re-queue across
								// advanced cursor or epoch), and verify 100% convergence.
								if sc.poisonInsideSpan {
									sim.hubPoisonDisabled["e3"] = true
								} else {
									sim.hubPoisonDisabled["e6"] = true
								}
								sim.retryAllHolds()
								for range 30 {
									require.NoError(t, sim.syncStep(0, false))
								}
								for _, ev := range sc.events {
									require.True(t, sim.hubInbox[ev.sourceUID], "event %s must converge after retry", ev.sourceUID)
								}
								sim.assertInvariants("final")
							})
						}
					}
				}
			}
		}
	}
}
