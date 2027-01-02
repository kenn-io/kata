package federation

import (
	"maps"
	"slices"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

// relayPushUnitEvent is the minimal per-envelope view needed by the pure
// relay push batching and close/reopen atomicity planner.
type relayPushUnitEvent struct {
	Sequence int64
	Type     string
	IssueUID string
	Subject  string
	Joined   []string
}

// relayPushUnit is one indivisible contiguous slice [Start, End) of a push
// batch. Units never split an issue.closed from its matching issue.reopened.
type relayPushUnit struct {
	Start int
	End   int // exclusive
}

func relayPushUnitEventsFromEnvelopes(envelopes []db.RelayEnvelope) ([]relayPushUnitEvent, error) {
	out := make([]relayPushUnitEvent, len(envelopes))
	for i, env := range envelopes {
		source, err := db.DecodeRelaySourceEvent(env.Body)
		if err != nil {
			return nil, err
		}
		subj, joined, err := feddb.RelayEnvelopeSubjects(env)
		if err != nil {
			return nil, err
		}
		issueUID := ""
		if source.IssueUID != nil {
			issueUID = *source.IssueUID
		}
		out[i] = relayPushUnitEvent{
			Sequence: env.Sequence,
			Type:     source.Type,
			IssueUID: issueUID,
			Subject:  subj,
			Joined:   joined,
		}
	}
	return out, nil
}

// partitionRelayPushUnits divides events into contiguous, non-overlapping
// atomic units where any issue.closed .. matching issue.reopened span (and
// any overlapping close/reopen spans) forms a single unit.
func partitionRelayPushUnits(events []relayPushUnitEvent) []relayPushUnit {
	if len(events) == 0 {
		return nil
	}
	openClose := map[string]int{}
	var spans []relayPushUnit
	for i, ev := range events {
		if ev.IssueUID == "" {
			continue
		}
		switch ev.Type {
		case "issue.closed":
			if _, ok := openClose[ev.IssueUID]; !ok {
				openClose[ev.IssueUID] = i
			}
		case "issue.reopened":
			if start, ok := openClose[ev.IssueUID]; ok {
				spans = append(spans, relayPushUnit{Start: start, End: i + 1})
				delete(openClose, ev.IssueUID)
			}
		}
	}
	if len(spans) == 0 {
		units := make([]relayPushUnit, len(events))
		for i := range events {
			units[i] = relayPushUnit{Start: i, End: i + 1}
		}
		return units
	}
	slices.SortFunc(spans, func(a, b relayPushUnit) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}
		return a.End - b.End
	})
	merged := spans[:0]
	for _, s := range spans {
		if len(merged) == 0 || s.Start >= merged[len(merged)-1].End {
			merged = append(merged, s)
		} else if s.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = s.End
		}
	}
	var units []relayPushUnit
	pos := 0
	for _, s := range merged {
		for pos < s.Start {
			units = append(units, relayPushUnit{Start: pos, End: pos + 1})
			pos++
		}
		units = append(units, s)
		pos = s.End
	}
	for pos < len(events) {
		units = append(units, relayPushUnit{Start: pos, End: pos + 1})
		pos++
	}
	return units
}

// unmatchedClosedRelayIssues returns sorted issue UIDs that have an unmatched
// issue.closed in events, along with the index of the earliest such close for
// each issue.
func unmatchedClosedRelayIssues(events []relayPushUnitEvent) ([]string, map[string]int) {
	open := map[string]int{}
	for i, ev := range events {
		if ev.IssueUID == "" {
			continue
		}
		switch ev.Type {
		case "issue.closed":
			if _, ok := open[ev.IssueUID]; !ok {
				open[ev.IssueUID] = i
			}
		case "issue.reopened":
			delete(open, ev.IssueUID)
		}
	}
	if len(open) == 0 {
		return nil, nil
	}
	uids := slices.Collect(maps.Keys(open))
	slices.Sort(uids)
	return uids, open
}

type relayBatchPrepAction int

const (
	relayBatchSend relayBatchPrepAction = iota
	relayBatchTrim
	relayBatchExtend
	relayBatchDefer
	relayBatchStopClaim
)

type relayBatchPrepInput struct {
	BatchLen             int
	MaxBatchEnvelopes    int
	FitPrefixLen         int // longest wire-byte-fitting prefix (1..BatchLen)
	HasClaimCutoff       bool
	ClaimCutIdx          int // first index with event.ID > cutoff (or BatchLen)
	Units                []relayPushUnit
	TrailingSpanStart    int      // earliest index in [0, BatchLen) of an unmatched close that reopens later (-1 if none)
	TrailingExtra        int      // non-held envelopes after BatchLen needed to include the reopen
	TrailingIssues       []string // issue UIDs whose close/reopen crosses the boundary
	TrailingCrossesClaim bool     // true if any reopen in the trailing span has event.ID > claim cutoff
}

type relayBatchPrepDecision struct {
	Action        relayBatchPrepAction
	Count         int      // send/trim/extend count
	DeferSubjects []string // subjects to defer to outbox tail (normal sync only)
}

func snapToUnitBoundary(units []relayPushUnit, limit int) int {
	snapped := 0
	for _, u := range units {
		if u.End <= limit {
			snapped = u.End
		} else {
			break
		}
	}
	return snapped
}

func unitContainingIndex(units []relayPushUnit, idx int) relayPushUnit {
	for _, u := range units {
		if idx >= u.Start && idx < u.End {
			return u
		}
	}
	return relayPushUnit{Start: idx, End: idx + 1}
}

// planRelayBatchPrep decides how to send, trim, extend, defer, or safely stop
// a relay push batch while preserving close/reopen atomicity and never
// silently skipping pre-cutoff changes during an interactive claim.
func planRelayBatchPrep(in relayBatchPrepInput) relayBatchPrepDecision {
	if in.BatchLen == 0 {
		return relayBatchPrepDecision{Action: relayBatchTrim, Count: 0}
	}
	if in.HasClaimCutoff {
		if in.ClaimCutIdx <= 0 {
			return relayBatchPrepDecision{Action: relayBatchTrim, Count: 0}
		}
		// Never split an atomic close/reopen unit across the claim cutoff.
		for _, u := range in.Units {
			if u.Start < in.ClaimCutIdx && u.End > in.ClaimCutIdx {
				return relayBatchPrepDecision{Action: relayBatchStopClaim}
			}
		}
		if in.TrailingSpanStart >= 0 && in.TrailingSpanStart < in.ClaimCutIdx {
			if in.TrailingCrossesClaim || in.BatchLen+in.TrailingExtra > in.MaxBatchEnvelopes {
				return relayBatchPrepDecision{Action: relayBatchStopClaim}
			}
			return relayBatchPrepDecision{Action: relayBatchExtend, Count: in.BatchLen + in.TrailingExtra}
		}
		if in.FitPrefixLen < in.ClaimCutIdx {
			snapped := snapToUnitBoundary(in.Units, in.FitPrefixLen)
			if snapped == 0 {
				if len(in.Units) > 0 && in.Units[0].End-in.Units[0].Start == 1 {
					return relayBatchPrepDecision{Action: relayBatchSend, Count: 1}
				}
				return relayBatchPrepDecision{Action: relayBatchStopClaim}
			}
			return relayBatchPrepDecision{Action: relayBatchTrim, Count: snapped}
		}
		return relayBatchPrepDecision{Action: relayBatchSend, Count: in.ClaimCutIdx}
	}

	// Normal sync (no claim cutoff).
	if in.TrailingSpanStart >= 0 {
		spanStart := unitContainingIndex(in.Units, in.TrailingSpanStart).Start
		if spanStart > 0 {
			return relayBatchPrepDecision{Action: relayBatchTrim, Count: spanStart}
		}
		if in.BatchLen+in.TrailingExtra <= in.MaxBatchEnvelopes && in.FitPrefixLen == in.BatchLen {
			return relayBatchPrepDecision{Action: relayBatchExtend, Count: in.BatchLen + in.TrailingExtra}
		}
		return relayBatchPrepDecision{Action: relayBatchDefer, DeferSubjects: slices.Clone(in.TrailingIssues)}
	}

	if in.FitPrefixLen < in.BatchLen {
		snapped := snapToUnitBoundary(in.Units, in.FitPrefixLen)
		if snapped > 0 {
			return relayBatchPrepDecision{Action: relayBatchTrim, Count: snapped}
		}
		if len(in.Units) > 0 && in.Units[0].End-in.Units[0].Start == 1 {
			return relayBatchPrepDecision{Action: relayBatchSend, Count: 1}
		}
		return relayBatchPrepDecision{Action: relayBatchDefer}
	}

	return relayBatchPrepDecision{Action: relayBatchSend, Count: in.BatchLen}
}
