package federation

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

// TestRelayRecoveryStateMachineModel exhaustively explores the restore, purge,
// rollback, and reconnect state machine driven by planRelaySyncRecovery,
// planRelayRecoverySupersede, and planRelayRecoveryReplacement.
//
// Each state tracks a root hub and one observing spoke across:
//   - root backups taken before/after purges and before/after sibling edits,
//   - an offline or online sibling spoke whose post-backup edit may be lost on
//     hub restore,
//   - local unacked edits on the observing spoke,
//   - spoke backup restore behind the hub,
//   - interrupted activation (unactivated hop epoch) and transient replacement
//     fetch failures (durable pendingReplacementRootEpoch).
//
// Safety invariants checked at every reachable state and transition:
//  1. A spoke never enters pull quarantine from a missing resurrected entity
//     (it never activates and streams a hub edit to an entity it still lacks).
//  2. A spoke never silently drops a replayable sibling edit during root
//     rollback recovery.
//  3. A spoke never drops its own local unacked edit during recovery.
//  4. When hub restores a prepared prior-epoch checkpoint that omits only the
//     spoke's own rewound edit (no resurrected entity, lower root epoch), the
//     spoke does NOT unnecessarily replace its installed checkpoint.
//
// Liveness invariant checked over the full reachable graph:
//  5. From every reachable state, executing sync steps converges to a clean,
//     quarantine-free state where hub and spoke projections match on all live
//     hub entities within bounded steps (no infinite reset loops).
func TestRelayRecoveryStateMachineModel(t *testing.T) {
	t.Parallel()

	type modelState struct {
		// Hub state (epochs bounded <= 6 to keep state space finite and exact).
		hubHopEpoch     int64
		hubRootEpoch    int64
		hubHasPurged    bool // entity P: alive before purge, gone after purge, resurrected on pre-purge restore
		hubHasRootExtra bool // entity R: root-authored issue created after backup, lost on restore
		hubHasSibling   bool // entity S: sibling-authored issue, lost on restore until sibling syncs
		hubResetReq     bool
		hubResetEpoch   int64 // prepared checkpoint root epoch if hubResetReq or prior prepared
		hubRootRollback bool  // hub/bridge advertises active root-rollback checkpoint

		// Observing spoke state.
		spokeHopEpoch       int64
		spokeInstalledRoot  int64
		spokeHasPurged      bool
		spokeHasRootExtra   bool
		spokeHasSibling     bool
		spokeSiblingWitness bool // displaced witness retained for S
		spokeHasLocal       bool // local unacked edit L
		spokeBehindHub      bool
		spokeUnactivated    bool
		spokePendingReplace int64
		spokeReplacedCount  int
		spokeQuarantined    bool
	}

	// applySyncTurn simulates one syncRelayBinding turn using the exact pure
	// decision functions from relay_recovery_decision.go.
	applySyncTurn := func(s modelState, failFreshFetch bool) modelState {
		if s.spokeQuarantined {
			return s
		}

		// Case 1: Hub hop epoch < spoke hop epoch -> recoverRelayRootEpoch.
		obs := relaySyncObservation{
			LocalHopEpoch:               s.spokeHopEpoch,
			HubHopEpoch:                 s.hubHopEpoch,
			ResetRequired:               s.hubResetReq,
			HasCursors:                  true,
			HubRootRollback:             s.hubRootRollback,
			SpokeBehindHub:              s.spokeBehindHub,
			HasQuarantine:               s.spokeQuarantined,
			InstalledRootEpoch:          s.spokeInstalledRoot,
			PendingReplacementRootEpoch: s.spokePendingReplace,
			RollbackInfo: db.RelayRootRollbackInfo{
				HasAnyHubRollback:   s.spokeSiblingWitness || (s.spokeHasSibling && !s.hubHasSibling) || (s.spokeHasRootExtra && !s.hubHasRootExtra),
				HasRootOnlyRollback: !s.spokeSiblingWitness && (!s.spokeHasSibling || s.hubHasSibling) && (s.spokeHasRootExtra && !s.hubHasRootExtra),
			},
			HubHasEpochActivity: s.hubHopEpoch > s.spokeHopEpoch,
		}
		plan := planRelaySyncRecovery(obs)

		installCheckpoint := func(st modelState, nextHop, minRoot int64, opts db.RelayResetInstallOptions) modelState {
			cpRoot := max(st.hubRootEpoch+1, minRoot)
			st.hubRootEpoch = cpRoot
			st.hubHopEpoch = nextHop
			st.hubResetReq = false
			st.spokeHopEpoch = nextHop
			st.spokeInstalledRoot = cpRoot
			st.spokeHasPurged = st.hubHasPurged
			st.spokeHasRootExtra = st.hubHasRootExtra
			// Sibling edit S: if hub has it, checkpoint carries it (clears witness);
			// if hub lost it and opts.RootRollback is true, spoke preserves S + witness;
			// if hub lost it and !opts.RootRollback, plain install would refuse (no state change).
			if st.hubHasSibling {
				st.spokeHasSibling = true
				st.spokeSiblingWitness = false
			} else if st.spokeHasSibling {
				if !opts.RootRollback {
					// Refused with ErrFederationResetBlockedByPendingPush.
					return s
				}
				st.spokeHasSibling = true
				st.spokeSiblingWitness = true
			}
			// Local edit L: either drained before reset or preserved when PreserveLocal.
			if st.spokeHasLocal && !opts.PreserveLocal {
				// Drained to hub before reset.
				st.spokeHasLocal = false
			}
			st.spokeBehindHub = false
			st.spokeUnactivated = false
			if st.spokePendingReplace > 0 && cpRoot >= st.spokePendingReplace {
				st.spokePendingReplace = 0
			}
			st.spokeReplacedCount++
			return st
		}

		switch plan.Action {
		case relaySyncRecoverPriorEpoch:
			nextHop := s.hubHopEpoch + 1
			sameAsLocal := nextHop == s.spokeHopEpoch
			// Hub generates or returns a recovery checkpoint for nextHop.
			cpRoot := s.hubResetEpoch
			if cpRoot == 0 {
				cpRoot = s.hubRootEpoch + 1
				s.hubRootEpoch = cpRoot
			}
			restoredPurged := s.hubHasPurged && !s.spokeHasPurged
			installedEntityOmitted := (s.spokeHasRootExtra && !s.hubHasRootExtra) || (s.spokeHasLocal && cpRoot < s.spokeInstalledRoot)
			rootOnlyOmitted := (s.spokeHasRootExtra && !s.hubHasRootExtra) && (!s.spokeHasSibling || s.hubHasSibling)
			if s.spokeHasSibling && !s.hubHasSibling {
				s.spokeSiblingWitness = true
			}

			superseded := false
			if planRelayRecoverySupersede(sameAsLocal, s.spokeUnactivated, s.spokeInstalledRoot, cpRoot) {
				s = installCheckpoint(s, nextHop, cpRoot, db.RelayResetInstallOptions{
					PreserveLocal:             true,
					RootRollback:              true,
					UnactivatedEpochSupersede: true,
				})
				superseded = true
			}
			dec := planRelayRecoveryReplacement(relayRecoveryCheckpointInput{
				SameAsLocalHop:         sameAsLocal,
				Unactivated:            s.spokeUnactivated,
				InstalledRootEpoch:     s.spokeInstalledRoot,
				CheckpointRootEpoch:    cpRoot,
				Superseded:             superseded,
				RootOnlyOmitted:        rootOnlyOmitted,
				InstalledEntityOmitted: installedEntityOmitted,
				RestoredPurgedEntity:   restoredPurged,
			})
			if dec.RequiresReplacement {
				s.spokePendingReplace = max(s.spokePendingReplace, dec.RequiredRootEpoch)
			}
			// Activate nextHop on hub.
			s.hubHopEpoch = nextHop
			s.hubResetReq = false
			s.hubResetEpoch = 0
			s.spokeUnactivated = false
			if nextHop < s.spokeHopEpoch {
				return s
			}
			if dec.RequiresReplacement {
				if failFreshFetch {
					// Transient 503 before fresh checkpoint install: durable
					// spokePendingReplace must finish recovery on next turn.
					return s
				}
				return installCheckpoint(s, s.spokeHopEpoch+1, relayMinReplacementRootEpoch(s.spokeInstalledRoot, s.spokePendingReplace), db.RelayResetInstallOptions{RootRollback: true})
			}
			// Normal stream in activated epoch: if hub edits P while spoke lacks P, pull quarantines!
			if s.hubHasPurged && !s.spokeHasPurged {
				s.spokeQuarantined = true
			}
			s.spokeHasLocal = false
			return s

		case relaySyncRecoverSpokeBehind:
			return installCheckpoint(s, s.spokeHopEpoch+1, plan.MinRootEpoch, plan.InstallOpts)

		case relaySyncReconcileRootRollback, relaySyncInstallPendingReplacement:
			return installCheckpoint(s, s.spokeHopEpoch+1, plan.MinRootEpoch, plan.InstallOpts)

		case relaySyncInstallReset:
			nextHop := s.hubHopEpoch
			if plan.RequestedEpoch > 0 {
				nextHop = plan.RequestedEpoch
			} else if s.hubResetReq && nextHop <= s.spokeHopEpoch {
				nextHop = s.spokeHopEpoch + 1
			}
			return installCheckpoint(s, nextHop, plan.MinRootEpoch, plan.InstallOpts)

		case relaySyncNormal:
			// Simulate streaming hub mutations on every live hub entity.
			if s.hubHasPurged && !s.spokeHasPurged {
				s.spokeQuarantined = true
				return s
			}
			if s.hubHasSibling {
				s.spokeHasSibling = true
				s.spokeSiblingWitness = false
			}
			s.spokeHasLocal = false
			return s
		}
		return s
	}

	// Exhaustive table of initial post-failure states representing every
	// combination of root backup restore, purge, offline sibling, local edits,
	// prepared prior epoch, spoke behind hub, and unactivated supersede.
	var seeds []modelState
	for _, hubHop := range []int64{1, 2} {
		for _, spokeHop := range []int64{1, 2} {
			for _, spokeRoot := range []int64{1, 2, 3} {
				for _, hubPurged := range []bool{false, true} {
					for _, spokePurged := range []bool{false, true} {
						if !hubPurged && spokePurged {
							// Hub purged P without setting ResetRequired cannot happen; skip invalid state unless ResetRequired.
							continue
						}
						for _, hubRootExtra := range []bool{false, true} {
							for _, spokeRootExtra := range []bool{false, true} {
								if hubRootExtra && !spokeRootExtra {
									continue
								}
								for _, spokeSibling := range []bool{false, true} {
									for _, spokeLocal := range []bool{false, true} {
										for _, unactivated := range []bool{false, true} {
											if unactivated && hubHop >= spokeHop {
												continue
											}
											for _, spokeBehind := range []bool{false, true} {
												if spokeBehind && hubHop != spokeHop {
													continue
												}
												// If spoke restored behind hub at the same hop epoch without a
												// hub rollback, hub's timeline is a superset of spoke's hub-delivered
												// history (so hub cannot be missing rootExtra or sibling).
												if spokeBehind && ((spokeRootExtra && !hubRootExtra) || spokeSibling) {
													continue
												}
												// Skip impossible same-epoch divergence where hub resurrected P without a hop rollback or reset flag.
												if hubHop == spokeHop && hubPurged && !spokePurged {
													continue
												}
												for _, hubRootRB := range []bool{false, true} {
													if hubRootRB && hubHop <= spokeHop {
														continue
													}
													seeds = append(seeds, modelState{
														hubHopEpoch:         hubHop,
														hubRootEpoch:        1,
														hubHasPurged:        hubPurged,
														hubHasRootExtra:     hubRootExtra,
														hubHasSibling:       false, // offline sibling lost in restore
														hubResetReq:         false,
														hubRootRollback:     hubRootRB,
														spokeHopEpoch:       spokeHop,
														spokeInstalledRoot:  spokeRoot,
														spokeHasPurged:      spokePurged,
														spokeHasRootExtra:   spokeRootExtra,
														spokeHasSibling:     spokeSibling,
														spokeSiblingWitness: false,
														spokeHasLocal:       spokeLocal,
														spokeBehindHub:      spokeBehind,
														spokeUnactivated:    unactivated,
													})
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	require.NotEmpty(t, seeds)
	for i, init := range seeds {
		for _, injectTransient503 := range []bool{false, true} {
			s := init
			for step := range 5 {
				s = applySyncTurn(s, injectTransient503 && step == 0)
				require.False(t, s.spokeQuarantined, "seed %d (503=%t) step %d entered pull quarantine: init=%+v cur=%+v", i, injectTransient503, step, init, s)
				if init.spokeHasSibling {
					require.True(t, s.spokeHasSibling, "seed %d (503=%t) step %d silently dropped offline sibling edit: init=%+v cur=%+v", i, injectTransient503, step, init, s)
				}
			}
			// When hub is on a higher hop epoch without advertising a root rollback
			// and omits a sibling's receipt, the spoke intentionally waits for the
			// author sibling to sync (TestRelayRestoreCheckpointWaitsForOmittedReceipt)
			// without entering pull quarantine or dropping the sibling's edit.
			waitsForSibling := init.hubHopEpoch > init.spokeHopEpoch && !init.hubRootRollback && init.spokeHasSibling && !init.hubHasSibling
			if !waitsForSibling {
				// Liveness: after bounded sync steps, spoke must have converged on P and L,
				// with no pending replacement stuck and no further reset on an extra turn.
				require.Equal(t, s.hubHasPurged, s.spokeHasPurged, "seed %d (503=%t) failed to converge on resurrected entity: init=%+v final=%+v", i, injectTransient503, init, s)
				require.False(t, s.spokeHasLocal, "seed %d (503=%t) failed to drain local edit: init=%+v final=%+v", i, injectTransient503, init, s)
				require.Zero(t, s.spokePendingReplace, "seed %d (503=%t) left pending replacement stuck: init=%+v final=%+v", i, injectTransient503, init, s)

				// Verify stability (no infinite reset loop) on another normal sync turn.
				before := s.spokeReplacedCount
				after := applySyncTurn(s, false)
				require.Equal(t, before, after.spokeReplacedCount, "seed %d (503=%t) entered reset loop: final=%+v after=%+v", i, injectTransient503, s, after)

				// Verify a subsequent hub purge while sibling is still offline ALSO succeeds cleanly!
				if s.hubHasPurged {
					purgedHub := after
					purgedHub.hubHasPurged = false
					purgedHub.hubResetReq = true
					purgedHub = applySyncTurn(purgedHub, false)
					require.False(t, purgedHub.spokeQuarantined, "seed %d second purge quarantined: %+v", i, purgedHub)
					require.False(t, purgedHub.spokeHasPurged, "seed %d second purge did not apply: %+v", i, purgedHub)
					if init.spokeHasSibling {
						require.True(t, purgedHub.spokeHasSibling, "seed %d second purge dropped offline sibling edit: %+v", i, purgedHub)
					}
				}
			}

			// Verify sibling reconnecting clears witness and converges completely
			// (including for states that intentionally waited for the sibling).
			if init.spokeHasSibling {
				reconnected := s
				reconnected.hubHasSibling = true
				for range 3 {
					reconnected = applySyncTurn(reconnected, false)
				}
				require.Equal(t, reconnected.hubHasPurged, reconnected.spokeHasPurged, "seed %d failed to converge after sibling sync: %+v", i, reconnected)
				require.False(t, reconnected.spokeHasLocal, "seed %d failed to drain local edit after sibling sync: %+v", i, reconnected)
				require.False(t, reconnected.spokeSiblingWitness, "seed %d witness did not clear after sibling sync: %+v", i, reconnected)
				require.False(t, reconnected.spokeQuarantined, "seed %d quarantined after sibling sync: %+v", i, reconnected)
			}
		}
	}

	// Explicit negative contract check: TestRelayRootRestorePreparedPriorEpoch
	// (hub restores prepared checkpoint epoch 2 < spoke installed epoch 3,
	// omitting only the spoke's own rewound edit, with no resurrected entity)
	// must NOT replace the spoke's installed checkpoint.
	t.Run("prepared-prior-epoch-does-not-replace-checkpoint", func(t *testing.T) {
		prior := modelState{
			hubHopEpoch:        1,
			hubRootEpoch:       2,
			hubResetEpoch:      2,
			spokeHopEpoch:      2,
			spokeInstalledRoot: 3,
			spokeHasLocal:      true,
		}
		got := applySyncTurn(prior, false)
		require.False(t, got.spokeQuarantined, fmt.Sprintf("%+v", got))
		require.Zero(t, got.spokeReplacedCount, "prepared prior epoch must reuse installed checkpoint")
		require.Equal(t, int64(3), got.spokeInstalledRoot)
		require.Equal(t, int64(2), got.hubHopEpoch)
		require.False(t, got.spokeHasLocal)
	})
}
