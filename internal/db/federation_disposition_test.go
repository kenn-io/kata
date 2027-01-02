package db

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestShouldKeepSkippedEventUnits(t *testing.T) {
	const (
		projA = int64(1)
		projB = int64(2)
		u1    = "01H00000000000000000000001"
		u2    = "01H00000000000000000000002"
		uMov  = "01H00000000000000000000003"
		uNew  = "01H00000000000000000000004"
		uGone = "01H00000000000000000000005"
	)
	state := skippedResetState{
		projectID:       projA,
		issueProjects:   map[string]int64{u1: projA, u2: projA, uMov: projB, uNew: projA},
		movedIssues:     map[string]bool{uMov: true},
		unsentCreations: map[string]bool{uNew: true},
		currentLabels:   map[string]map[string]bool{u1: {"keep": true}},
		currentLinks: map[FoldLinkKey]bool{
			normalizeResetLinkKey(u1, u2, "blocks"):  true,
			normalizeResetLinkKey(u1, u2, "related"): true,
		},
	}

	// Unsent local creation keeps all its events, including scalar updates.
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: uNew, typ: "issue.created"}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: uNew, typ: "issue.updated"}, state))

	// Shared task: comments stay; scalar edits drop; labels & links follow live tables.
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.commented"}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.updated"}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.labeled", payload: jsontext.Value(`{"label":"keep"}`)}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.labeled", payload: jsontext.Value(`{"label":"removed"}`)}, state))

	// Exact link matching: direction & type matter for blocks; related is undirected.
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u1 + `","to_uid":"` + u2 + `","type":"blocks"}`)}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u2 + `","to_uid":"` + u1 + `","type":"blocks"}`)}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u1 + `","to_uid":"` + u2 + `","type":"parent"}`)}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u2, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u2 + `","to_uid":"` + u1 + `","type":"related"}`)}, state))

	// issue.links_changed: kept only when no removals and every addition is still live.
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.links_changed", payload: jsontext.Value(`{"blocks_added_uids":["` + u2 + `"]}`)}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.links_changed", payload: jsontext.Value(`{"blocks_added_uids":["` + u2 + `"],"related_removed_uids":["` + u2 + `"]}`)}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.links_changed", payload: jsontext.Value(`{"parent_set_uid":"` + u2 + `"}`)}, state))

	// Issue owned by another project is left alone during projA's reset; purged issue drops
	// unless a prior reset already saved the keep decision (mid-download second reset).
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: uMov, typ: "issue.updated"}, state))
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: uGone, typ: "issue.commented"}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: uGone, typ: "issue.commented", keptByReset: true}, state))
	// When the issue is present in the projection, a saved keep decision still drops a later-removed label.
	require.False(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.labeled", payload: jsontext.Value(`{"label":"removed"}`), keptByReset: true}, state))
	// A link to a peer absent from the projection (such as another project mid-reset)
	// survives even on the first reset so back-to-back cross-project resets keep it.
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u1 + `","to_uid":"` + uGone + `","type":"blocks"}`)}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.links_changed", payload: jsontext.Value(`{"blocks_added_uids":["` + uGone + `"]}`)}, state))
	require.True(t, shouldKeepSkippedEvent(skippedResetCandidate{issueUID: u1, typ: "issue.linked", payload: jsontext.Value(`{"from_uid":"` + u1 + `","to_uid":"` + uGone + `","type":"blocks"}`), keptByReset: true}, state))
}

// Exhaustively explores the purge / reset / quarantine-skip / read-only-rejoin /
// hub-move / local-move state machine for one task and verifies three safety
// and liveness invariants across every reachable state:
//  1. PurgedTasksNeverReturn: once the hub purges a task it knew about and the
//     spoke resets, that task never reappears on the spoke or hub.
//  2. UnsharedWorkNeverSent: no skipped or local-only comment/title/task is
//     ever sent to the hub by push or by an allowed local move.
//  3. MovesEventuallyUnblock: from every state without surviving local-only
//     work, a purge+reset (or destination reset for skipped scalar/moved work)
//     unblocks local moves.
func TestFederationPurgeResetMoveStateMachineInvariants(t *testing.T) {
	type taskKind uint8
	const (
		kindHub taskKind = iota
		kindSpokeAcked
		kindSpokeUnsent
	)
	type mode uint8
	const (
		modePush mode = iota
		modeDetached
		modeReadOnly
	)
	type modelState struct {
		kind             taskKind
		mode             mode
		hubHasTask       bool
		hubPurged        bool
		spokeHasTask     bool
		project          uint8 // 0 = projA, 1 = projB
		everMoved        bool
		creationDisp     FederationEventDisposition // "" = unresolved
		commentDisp      FederationEventDisposition // "" = none/unresolved
		hasComment       bool
		commentGuardMeta bool
		titleDisp        FederationEventDisposition // "" = none/unresolved
		hasSkippedTitle  bool
		// Independent ground-truth flags tracking whether the local projection
		// holds content the hub has never received (decoupled from disposition
		// guards so the leak assertion is not tautological).
		unsharedCreation bool
		unsharedComment  bool
		unsharedTitle    bool
		leakedUnshared   bool
		purgedReturned   bool
	}

	moveBlocked := func(s modelState, checkTitleGuard bool) bool {
		if !s.spokeHasTask {
			return false
		}
		if s.commentGuardMeta {
			return true
		}
		if s.creationDisp == FederationDispositionLocalOnly || s.creationDisp == FederationDispositionSkipped || s.creationDisp == FederationDispositionPrivate {
			return true
		}
		if s.hasComment && (s.commentDisp == FederationDispositionLocalOnly || s.commentDisp == FederationDispositionSkipped) {
			return true
		}
		if checkTitleGuard && s.hasSkippedTitle && (s.titleDisp == FederationDispositionLocalOnly || s.titleDisp == FederationDispositionSkipped) {
			return true
		}
		return false
	}

	applyReset := func(s modelState, resetProj uint8) modelState {
		// Push-enabled spoke refuses reset while unresolved events exist.
		if s.mode == modePush {
			if s.spokeHasTask && s.creationDisp == "" && s.kind == kindSpokeUnsent {
				return s
			}
			if s.hasComment && s.commentDisp == "" {
				return s
			}
			if s.hasSkippedTitle && s.titleDisp == "" {
				return s
			}
		}
		if s.mode == modeDetached {
			return s
		}
		// Resetting a former project leaves events for an issue owned by resetProj!=s.project alone.
		if s.spokeHasTask && s.project != resetProj {
			return s
		}
		// Evaluate skipped retention via the production shouldKeepSkippedEvent rule.
		issueUID := "task"
		st := skippedResetState{
			projectID:     int64(resetProj) + 1,
			issueProjects: map[string]int64{},
			movedIssues:   map[string]bool{issueUID: s.everMoved},
			unsentCreations: map[string]bool{
				issueUID: s.spokeHasTask && !s.everMoved && s.kind == kindSpokeUnsent && s.creationDisp == FederationDispositionSkipped,
			},
		}
		if s.spokeHasTask {
			st.issueProjects[issueUID] = int64(s.project) + 1
		}

		keepCreation := false
		if s.spokeHasTask && s.kind == kindSpokeUnsent && !s.everMoved {
			switch s.creationDisp {
			case FederationDispositionLocalOnly:
				keepCreation = true
			case FederationDispositionSkipped:
				keepCreation = shouldKeepSkippedEvent(skippedResetCandidate{issueUID: issueUID, typ: "issue.created"}, st)
			case "":
				keepCreation = s.mode == modeReadOnly
			}
		}

		keepComment := false
		if s.hasComment {
			switch s.commentDisp {
			case FederationDispositionLocalOnly:
				keepComment = true
			case FederationDispositionSkipped:
				keepComment = shouldKeepSkippedEvent(skippedResetCandidate{issueUID: issueUID, typ: "issue.commented"}, st)
			case "":
				keepComment = s.mode == modeReadOnly
			}
		}

		keepTitle := false
		if s.hasSkippedTitle {
			switch s.titleDisp {
			case FederationDispositionLocalOnly:
				keepTitle = true
			case FederationDispositionSkipped:
				keepTitle = shouldKeepSkippedEvent(skippedResetCandidate{issueUID: issueUID, typ: "issue.updated"}, st)
			case "":
				keepTitle = s.mode == modeReadOnly
			}
		}

		// clearDroppedSkippedCommentGuards removes the guard when no retained unshared comment survives.
		if !keepComment || (s.commentDisp != FederationDispositionLocalOnly && s.commentDisp != FederationDispositionSkipped) {
			s.commentGuardMeta = false
		}

		// Rebuild from hub baseline + surviving events.
		s.spokeHasTask = s.hubHasTask || keepCreation
		if !s.spokeHasTask {
			s.hasComment = false
			s.commentDisp = ""
			s.unsharedComment = false
			s.hasSkippedTitle = false
			s.titleDisp = ""
			s.unsharedTitle = false
			s.creationDisp = ""
			s.unsharedCreation = false
		} else {
			if !keepCreation {
				s.unsharedCreation = false
			}
			if !keepComment {
				s.hasComment = false
				s.commentDisp = ""
				s.unsharedComment = false
			}
			if !keepTitle {
				s.hasSkippedTitle = false
				s.titleDisp = ""
				s.unsharedTitle = false
			}
		}
		if s.hubPurged && s.spokeHasTask {
			s.purgedReturned = true
		}
		return s
	}

	runBFS := func(checkTitleGuard bool) (visitedCount int, foundLeak, foundPurgedReturn, reachedReadOnlyKeep, reachedSkipKeep, reachedLocalOnly, reachedPrivate, reachedUnblockedAfterReset bool) {
		step := func(s modelState) []modelState {
			var next []modelState
			// 1. Spoke adds comment or edits title (when writable & task exists).
			if s.spokeHasTask && s.mode != modeReadOnly {
				if !s.hasComment {
					c := s
					c.hasComment = true
					c.commentDisp = ""
					c.unsharedComment = true
					next = append(next, c)
				}
				if !s.hasSkippedTitle {
					e := s
					e.hasSkippedTitle = true
					e.titleDisp = ""
					e.unsharedTitle = true
					next = append(next, e)
				}
			}
			// 2. Quarantine skip (only when push-enabled and unresolved work exists).
			if s.mode == modePush && s.spokeHasTask {
				if s.creationDisp == "" && s.kind == kindSpokeUnsent || (s.hasComment && s.commentDisp == "") || (s.hasSkippedTitle && s.titleDisp == "") {
					sk := s
					if sk.creationDisp == "" && sk.kind == kindSpokeUnsent {
						sk.creationDisp = FederationDispositionSkipped
					}
					if sk.hasComment && sk.commentDisp == "" {
						sk.commentDisp = FederationDispositionSkipped
						sk.commentGuardMeta = true
					}
					if sk.hasSkippedTitle && sk.titleDisp == "" {
						sk.titleDisp = FederationDispositionSkipped
					}
					next = append(next, sk)
				}
			}
			// 3. Push accepted by hub (only unresolved work when push-enabled and hub accepts).
			if s.mode == modePush && s.spokeHasTask && !s.hubPurged {
				if s.kind == kindSpokeUnsent && s.creationDisp == "" {
					p := s
					p.kind = kindSpokeAcked
					p.hubHasTask = true
					p.creationDisp = FederationDispositionAccepted
					p.unsharedCreation = false
					next = append(next, p)
				}
				if s.hubHasTask && s.hasComment && s.commentDisp == "" {
					p := s
					p.commentDisp = FederationDispositionAccepted
					p.unsharedComment = false
					next = append(next, p)
				}
				if s.hubHasTask && s.hasSkippedTitle && s.titleDisp == "" {
					p := s
					p.titleDisp = FederationDispositionAccepted
					p.unsharedTitle = false
					next = append(next, p)
				}
			}
			// 3b. Actor-change rejoin refusal marks unresolved work local-only, and moving to a private project marks it private.
			if s.mode == modePush && s.spokeHasTask {
				if (s.creationDisp == "" && s.kind == kindSpokeUnsent) || (s.hasComment && s.commentDisp == "") || (s.hasSkippedTitle && s.titleDisp == "") {
					lo := s
					if lo.creationDisp == "" && lo.kind == kindSpokeUnsent {
						lo.creationDisp = FederationDispositionLocalOnly
					}
					if lo.hasComment && lo.commentDisp == "" {
						lo.commentDisp = FederationDispositionLocalOnly
						lo.commentGuardMeta = true
					}
					if lo.hasSkippedTitle && lo.titleDisp == "" {
						lo.titleDisp = FederationDispositionLocalOnly
					}
					next = append(next, lo)
				}
				if s.kind == kindSpokeUnsent && s.creationDisp == "" && !s.hasComment && !s.hasSkippedTitle {
					pr := s
					pr.creationDisp = FederationDispositionPrivate
					next = append(next, pr)
				}
			}
			// 4. Leave / rejoin read-only / enable push.
			if s.mode == modePush {
				l := s
				l.mode = modeDetached
				next = append(next, l)
			}
			if s.mode == modeDetached {
				ro := s
				ro.mode = modeReadOnly
				next = append(next, ro)
				rw := s
				rw.mode = modePush
				next = append(next, rw)
			}
			if s.mode == modeReadOnly {
				rw := s
				rw.mode = modePush
				next = append(next, rw)
			}
			// 5. Hub purges the task (if hub has it).
			if s.hubHasTask {
				p := s
				p.hubHasTask = false
				p.hubPurged = true
				next = append(next, p)
			}
			// 6. Hub moves the task between projA (0) and projB (1).
			if s.hubHasTask && s.spokeHasTask {
				m := s
				m.project = 1 - m.project
				m.everMoved = true
				next = append(next, m)
			}
			// 7. Local move (only when push-enabled and not blocked by CheckFederationKeptIssueMove).
			// Check the independent ground-truth unshared flags rather than mirroring moveBlocked.
			if s.mode == modePush && s.spokeHasTask && !moveBlocked(s, checkTitleGuard) {
				m := s
				if (m.unsharedCreation && m.creationDisp != "") ||
					(m.unsharedComment && m.commentDisp != "") ||
					(m.unsharedTitle && m.titleDisp != "") {
					m.leakedUnshared = true
				}
				m.project = 1 - m.project
				m.everMoved = true
				next = append(next, m)
			}
			// 8. Spoke resets project 0 or project 1.
			next = append(next, applyReset(s, 0), applyReset(s, 1))
			return next
		}

		starts := []modelState{
			{kind: kindHub, mode: modePush, hubHasTask: true, spokeHasTask: true, creationDisp: FederationDispositionAccepted},
			{kind: kindSpokeAcked, mode: modePush, hubHasTask: true, spokeHasTask: true, creationDisp: FederationDispositionAccepted},
			{kind: kindSpokeUnsent, mode: modePush, hubHasTask: false, spokeHasTask: true, creationDisp: "", unsharedCreation: true},
		}
		visited := map[modelState]bool{}
		queue := append([]modelState(nil), starts...)
		for _, s := range starts {
			visited[s] = true
		}

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]

			if cur.purgedReturned {
				foundPurgedReturn = true
			}
			if cur.leakedUnshared {
				foundLeak = true
			}
			if cur.kind == kindSpokeUnsent && cur.mode == modeReadOnly && cur.spokeHasTask && !cur.hubHasTask {
				reachedReadOnlyKeep = true
			}
			if cur.kind == kindSpokeUnsent && cur.creationDisp == FederationDispositionSkipped && cur.spokeHasTask {
				reachedSkipKeep = true
			}
			if cur.creationDisp == FederationDispositionLocalOnly || cur.commentDisp == FederationDispositionLocalOnly || cur.titleDisp == FederationDispositionLocalOnly {
				reachedLocalOnly = true
			}
			if cur.creationDisp == FederationDispositionPrivate {
				reachedPrivate = true
			}
			if cur.everMoved && cur.spokeHasTask && !moveBlocked(cur, checkTitleGuard) {
				reachedUnblockedAfterReset = true
			}

			// Invariant 3: When a hub-known task has only skipped work (no unresolved
			// push blockers) and the hub resets its current project after a move,
			// resetting unblocks local moves.
			if checkTitleGuard && cur.hubHasTask && cur.spokeHasTask && cur.mode == modePush && cur.everMoved &&
				moveBlocked(cur, true) &&
				cur.commentDisp != FederationDispositionLocalOnly && cur.titleDisp != FederationDispositionLocalOnly &&
				cur.commentDisp != "" && cur.titleDisp != "" {
				after := applyReset(cur, cur.project)
				require.False(t, moveBlocked(after, true), "moved task stayed move-blocked after current-project reset: before=%+v after=%+v", cur, after)
			}

			for _, nxt := range step(cur) {
				if !visited[nxt] {
					visited[nxt] = true
					queue = append(queue, nxt)
				}
			}
		}
		return len(visited), foundLeak, foundPurgedReturn, reachedReadOnlyKeep, reachedSkipKeep, reachedLocalOnly, reachedPrivate, reachedUnblockedAfterReset
	}

	visitedCount, foundLeak, foundPurgedReturn, reachedReadOnlyKeep, reachedSkipKeep, reachedLocalOnly, reachedPrivate, reachedUnblockedAfterReset := runBFS(true)
	require.False(t, foundPurgedReturn, "purged task returned")
	require.False(t, foundLeak, "unshared work leaked via move")
	require.True(t, reachedReadOnlyKeep, "model must reach read-only held task retention")
	require.True(t, reachedSkipKeep, "model must reach skipped local task retention")
	require.True(t, reachedLocalOnly, "model must reach local-only disposition")
	require.True(t, reachedPrivate, "model must reach private disposition")
	require.True(t, reachedUnblockedAfterReset, "model must reach unblocked moves after reset")

	// Negative control: removing the skipped-title guard must expose a leak.
	_, controlLeak, _, _, _, _, _, _ := runBFS(false)
	require.True(t, controlLeak, "negative control without skipped-title guard must detect unshared leak")
	t.Logf("verified %d reachable states across purge/reset/skip/rejoin/private/move state space", visitedCount)
}

func TestFederationDispositionNamesAreDistinct(t *testing.T) {
	seen := map[FederationEventDisposition]bool{}
	for _, d := range []FederationEventDisposition{
		FederationDispositionAccepted,
		FederationDispositionLocalOnly,
		FederationDispositionSkipped,
		FederationDispositionPrivate,
		federationDispositionSkippedKept,
	} {
		require.NotEmpty(t, d)
		require.False(t, seen[d], fmt.Sprintf("duplicate disposition value %q", d))
		seen[d] = true
	}
}
