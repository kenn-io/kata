package federation

import (
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

type relaySyncAction int

const (
	relaySyncNormal relaySyncAction = iota
	relaySyncRecoverPriorEpoch
	relaySyncRecoverSpokeBehind
	relaySyncReconcileRootRollback
	relaySyncInstallPendingReplacement
	relaySyncInstallReset
)

// relaySyncObservation captures the durable local and handshake facts needed
// to decide how one relay sync turn should recover, reset, or stream.
type relaySyncObservation struct {
	LocalHopEpoch               int64
	HubHopEpoch                 int64
	ResetRequired               bool
	HasCursors                  bool
	HubRootRollback             bool
	HubAcceptedEventThrough     int64
	HubAcceptedArtifactThrough  int64
	LocalEventAcknowledged      int64
	LocalArtifactAcknowledged   int64
	SpokeBehindHub              bool
	HasQuarantine               bool
	RollbackInfo                db.RelayRootRollbackInfo
	InstalledRootEpoch          int64
	PendingReplacementRootEpoch int64
	HubHasEpochActivity         bool
}

// relaySyncPlan is the pure decision produced from relaySyncObservation.
type relaySyncPlan struct {
	Action           relaySyncAction
	RewindArtifacts  bool
	RewindEvents     bool
	DrainBeforeReset bool
	RequestedEpoch   int64
	MinRootEpoch     int64
	InstallOpts      db.RelayResetInstallOptions
}

func relayHandshakeHasEpochActivity(h *api.RelayHandshake) bool {
	if h == nil || !h.HasCursors {
		return false
	}
	return h.EventAcknowledgedThrough > 0 ||
		h.ReceiptAcknowledgedThrough > 0 ||
		h.AcceptedEventThrough > 0 ||
		h.ArtifactAcknowledgedThrough > 0 ||
		h.AcceptedArtifactThrough > 0 ||
		h.OfferedArtifactThrough > 0
}

func relayMinReplacementRootEpoch(installedRootEpoch, pendingReplacementRootEpoch int64) int64 {
	var minRoot int64
	if installedRootEpoch > 0 {
		minRoot = installedRootEpoch + 1
	}
	if pendingReplacementRootEpoch > minRoot {
		minRoot = pendingReplacementRootEpoch
	}
	return minRoot
}

// planRelaySyncRecovery maps observed hub handshake and local durable state to
// the exact recovery/reset action for this sync turn.
func planRelaySyncRecovery(obs relaySyncObservation) relaySyncPlan {
	if obs.HubHopEpoch > 0 && obs.HubHopEpoch < obs.LocalHopEpoch {
		return relaySyncPlan{Action: relaySyncRecoverPriorEpoch}
	}

	var plan relaySyncPlan
	sameEpoch := obs.HubHopEpoch == obs.LocalHopEpoch
	if sameEpoch && obs.HasCursors && !obs.HasQuarantine {
		plan.RewindArtifacts = obs.HubAcceptedArtifactThrough < obs.LocalArtifactAcknowledged
		plan.RewindEvents = obs.HubAcceptedEventThrough < obs.LocalEventAcknowledged
	}

	if sameEpoch && !obs.ResetRequired && !obs.HasQuarantine {
		if obs.HasCursors && obs.SpokeBehindHub {
			plan.Action = relaySyncRecoverSpokeBehind
			plan.MinRootEpoch = relayMinReplacementRootEpoch(obs.InstalledRootEpoch, obs.PendingReplacementRootEpoch)
			plan.InstallOpts = db.RelayResetInstallOptions{
				PreserveLocal: true,
				RootRollback:  obs.HubRootRollback || obs.RollbackInfo.HasAnyHubRollback,
			}
			return plan
		}
		if obs.HasCursors && obs.RollbackInfo.HasRootOnlyRollback {
			plan.Action = relaySyncReconcileRootRollback
			plan.MinRootEpoch = relayMinReplacementRootEpoch(obs.InstalledRootEpoch, obs.PendingReplacementRootEpoch)
			plan.InstallOpts = db.RelayResetInstallOptions{RootRollback: true}
			return plan
		}
		if obs.PendingReplacementRootEpoch > 0 && obs.PendingReplacementRootEpoch > obs.InstalledRootEpoch {
			plan.Action = relaySyncInstallPendingReplacement
			plan.MinRootEpoch = relayMinReplacementRootEpoch(obs.InstalledRootEpoch, obs.PendingReplacementRootEpoch)
			plan.InstallOpts = db.RelayResetInstallOptions{RootRollback: true}
			return plan
		}
	}

	if obs.ResetRequired || !sameEpoch {
		plan.Action = relaySyncInstallReset
		plan.DrainBeforeReset = obs.ResetRequired && sameEpoch && !obs.SpokeBehindHub
		if obs.HubHopEpoch > obs.LocalHopEpoch && obs.HasCursors && obs.HubHasEpochActivity {
			plan.RequestedEpoch = obs.HubHopEpoch + 1
		}
		if obs.ResetRequired || plan.RequestedEpoch > 0 {
			plan.MinRootEpoch = relayMinReplacementRootEpoch(obs.InstalledRootEpoch, obs.PendingReplacementRootEpoch)
		}
		plan.InstallOpts = db.RelayResetInstallOptions{
			PreserveLocal: (obs.ResetRequired && sameEpoch && obs.SpokeBehindHub) || obs.HubHopEpoch > obs.LocalHopEpoch,
			RootRollback:  obs.HubRootRollback || (obs.ResetRequired && sameEpoch && !obs.HasQuarantine && obs.RollbackInfo.HasAnyHubRollback),
		}
		return plan
	}

	plan.Action = relaySyncNormal
	return plan
}

// relayRecoveryCheckpointInput describes the comparison between the local
// installed root checkpoint and the recovery checkpoint returned while
// re-activating a hub that rolled back to an earlier hop epoch.
type relayRecoveryCheckpointInput struct {
	SameAsLocalHop         bool
	Unactivated            bool
	InstalledRootEpoch     int64
	CheckpointRootEpoch    int64
	Superseded             bool
	SupersededBlocked      bool
	RootOnlyOmitted        bool
	InstalledEntityOmitted bool
	RestoredPurgedEntity   bool
}

// relayRecoveryCheckpointPlan decides whether an in-place supersede or a
// follow-up replacement checkpoint is needed after activating a recovered hop.
type relayRecoveryCheckpointPlan struct {
	TryUnactivatedSupersede bool
	RequiresReplacement     bool
	RequiredRootEpoch       int64
}

func planRelayRecoverySupersede(sameAsLocalHop, unactivated bool, installedRootEpoch, checkpointRootEpoch int64) bool {
	return sameAsLocalHop && unactivated && installedRootEpoch > 0 && checkpointRootEpoch > installedRootEpoch
}

func planRelayRecoveryReplacement(in relayRecoveryCheckpointInput) relayRecoveryCheckpointPlan {
	plan := relayRecoveryCheckpointPlan{
		TryUnactivatedSupersede: planRelayRecoverySupersede(in.SameAsLocalHop, in.Unactivated, in.InstalledRootEpoch, in.CheckpointRootEpoch),
	}
	if !in.SameAsLocalHop || in.Superseded {
		return plan
	}
	// Require replacement when:
	// - upstream moved to a strictly newer root epoch,
	// - a restored pre-purge backup resurrected an entity missing from this
	//   spoke's installed checkpoint (even when the restored root generated a
	//   lower manifest epoch than this spoke previously installed),
	// - an entity from the same root epoch was omitted, or
	// - root-only omissions / a blocked unactivated supersede require a fresh
	//   checkpoint.
	// Note: when CheckpointRootEpoch < InstalledRootEpoch and only an
	// installed entity was omitted (RestoredPurgedEntity == false), the
	// restored root returned an earlier prepared checkpoint (e.g. before this
	// relay pushed its own edit), so resending rewound deliveries converges
	// without replacing the checkpoint.
	manifestRequiresReplacement := in.CheckpointRootEpoch > in.InstalledRootEpoch ||
		(in.InstalledRootEpoch > 0 && in.RestoredPurgedEntity) ||
		(in.InstalledRootEpoch > 0 && in.CheckpointRootEpoch == in.InstalledRootEpoch && in.InstalledEntityOmitted)
	if in.RootOnlyOmitted || in.SupersededBlocked || manifestRequiresReplacement {
		plan.RequiresReplacement = true
		plan.RequiredRootEpoch = max(in.InstalledRootEpoch+1, in.CheckpointRootEpoch)
	}
	return plan
}
