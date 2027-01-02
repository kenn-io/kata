package federation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// errRelayPushBatchAdvanced signals that probing the hub after a push failure
// revealed an already-accepted prefix (lost ACK) and advanced the local cursor,
// so the caller should reload pending deliveries without quarantining.
var errRelayPushBatchAdvanced = errors.New("relay push cursor advanced after hub probe")

// relayPushHoldState classifies active quarantines for one relay project into
// blocking quarantines (pull or non-hold project-wide push) vs per-task push
// holds that allow healthy tasks to keep syncing.
type relayPushHoldState struct {
	pullBlocked        bool
	projectWideBlocked bool
	holds              []db.RelayPushHold
}

func (s relayPushHoldState) hasBlockingQuarantine() bool {
	return s.pullBlocked || s.projectWideBlocked
}

func (s relayPushHoldState) blockingError() error {
	if s.pullBlocked {
		return db.ErrFederationPullQuarantined
	}
	if s.projectWideBlocked {
		return db.ErrFederationPushQuarantined
	}
	return nil
}

func (s relayPushHoldState) hasPushHolds() bool {
	return len(s.holds) > 0
}

func loadRelayPushHoldState(ctx context.Context, store db.Storage, binding db.FederationBinding) (relayPushHoldState, error) {
	quarantines, err := store.ActiveFederationQuarantinesByProject(ctx, binding.ProjectID)
	if err != nil {
		return relayPushHoldState{}, err
	}
	if len(quarantines) == 0 {
		return relayPushHoldState{}, nil
	}
	var holds []db.RelayPushHold
	if binding.RelayConfig != nil && binding.RelayConfig.BindingUID != "" {
		holds, err = store.ActiveRelayPushHolds(ctx, binding.RelayConfig.BindingUID)
		if err != nil {
			return relayPushHoldState{}, err
		}
	}
	holdByQID := make(map[int64]bool, len(holds))
	for _, h := range holds {
		holdByQID[h.QuarantineID] = true
	}
	state := relayPushHoldState{holds: holds}
	for _, q := range quarantines {
		if q.Direction == db.FederationQuarantineDirectionPull {
			state.pullBlocked = true
		} else if !holdByQID[q.ID] {
			state.projectWideBlocked = true
		}
	}
	return state, nil
}

// isRelayPoisonError reports whether syncErr represents a data refusal on a
// canonical event batch (as opposed to auth, transport, or schema skew).
func isRelayPoisonError(syncErr error) bool {
	if errors.Is(syncErr, db.ErrFederationIngestValidation) ||
		errors.Is(syncErr, db.ErrRemoteEventConflict) ||
		errors.Is(syncErr, db.ErrRemoteEventHashMismatch) {
		return true
	}
	status, ok := errors.AsType[*HubStatusError](syncErr)
	if !ok {
		return false
	}
	_, body, parsed := api.ParsePrefixedErrorEnvelope(status.Body)
	if !parsed {
		return false
	}
	return (status.StatusCode == http.StatusBadRequest && (body.Code == "relay_invalid" || body.Code == "cron_permission_denied")) ||
		(status.StatusCode == http.StatusConflict && body.Code == "relay_conflict")
}

// Only canonical event batches rejected as poisoned data become quarantine.
// Authentication, transient transport, schema skew, receipts and artifacts keep
// their existing retry/revocation behavior. No rejected prefix is acknowledged.
func recordRelayEventQuarantine(ctx context.Context, store db.Storage, binding db.FederationBinding, direction db.FederationQuarantineDirection, batch db.RelayBatch, syncErr error, validateLease func(context.Context) error) error {
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	if batch.Stream != db.RelayStreamEvent || len(batch.Envelopes) == 0 || len(batch.Envelopes) > db.RelayMaxAcceptEnvelopes() {
		return syncErr
	}
	if !isRelayPoisonError(syncErr) {
		return syncErr
	}
	c := binding.RelayConfig
	hop := db.RelayHopAuthority{BindingUID: c.BindingUID, ProjectUID: binding.HubProjectUID, AuthorityUID: c.AuthorityUID, SenderInstanceUID: store.InstanceUID(), ReceiverInstanceUID: c.UpstreamInstanceUID, Epoch: c.ResetEpoch}
	if direction == db.FederationQuarantineDirectionPull {
		hop.SenderInstanceUID, hop.ReceiverInstanceUID = hop.ReceiverInstanceUID, hop.SenderInstanceUID
	}
	uids := make([]string, 0, len(batch.Envelopes))
	var previous int64
	for _, envelope := range batch.Envelopes {
		if envelope.Stream != batch.Stream || envelope.Sequence <= previous || db.ValidateRelayEnvelope(hop, envelope) != nil {
			return syncErr
		}
		event, err := db.DecodeRelaySourceEvent(envelope.Body)
		if err != nil || event.ProjectUID != hop.ProjectUID || event.EventUID != envelope.SourceUID || event.ContentHash != envelope.SourceHash {
			return syncErr
		}
		previous = envelope.Sequence
		uids = append(uids, envelope.SourceUID)
	}
	_, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{
		ProjectID: binding.ProjectID, Direction: direction,
		FirstEventID: batch.Envelopes[0].Sequence, LastEventID: previous,
		EventUIDs: uids, Error: syncErr.Error(), CreatedAt: time.Now().UTC(),
		RelayBindingUID: c.BindingUID, RelayResetEpoch: c.ResetEpoch,
	})
	return errors.Join(syncErr, err)
}

// reconcileRelayHubAcceptedCursor probes the hub's current accepted event
// cursor for epoch and reconciles lost ACKs, hub backup rewinds, or
// spoke-behind-hub divergence before bisecting, absorbing, or deferring.
func reconcileRelayHubAcceptedCursor(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	remoteProjectID int64,
	client *Client,
	epoch int64,
	validateLease func(context.Context) error,
) (advanced bool, err error) {
	c := binding.RelayConfig
	probe, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{Stream: db.RelayStreamEvent})
	if err != nil {
		return false, err
	}
	local, err := store.RelayBindingCursorState(ctx, c.BindingUID, epoch)
	if err != nil {
		return false, err
	}
	if local.EventAcknowledged > 0 && probe.Through < local.EventAcknowledged {
		if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
			return false, leaseErr
		}
		n, rewindErr := store.RewindRelayDeliveries(ctx, c.BindingUID, epoch, probe.Through)
		if lost := errors.Join(rewindErr, relayLostAcknowledgements(n)); lost != nil {
			return false, lost
		}
		return true, nil
	}
	behind := probe.Through > local.EventEmitted
	if !behind && probe.Through > 0 && probe.Digest != "" {
		localDigest, found, dErr := store.RelayOutboxDigestAt(ctx, c.BindingUID, db.RelayStreamEvent, epoch, probe.Through)
		if dErr != nil {
			return false, dErr
		}
		if !found || localDigest != probe.Digest {
			behind = true
		}
	}
	if behind {
		if _, recErr := recoverRelaySpokeBehindHub(ctx, store, binding, remoteProjectID, client, db.RelayResetInstallOptions{PreserveLocal: true}, validateLease); recErr != nil {
			return false, recErr
		}
		return false, errRelayRecoveredNewEpoch
	}
	if probe.Through > local.EventAcknowledged {
		if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
			return false, leaseErr
		}
		if err := store.AckRelayDeliveries(ctx, c.BindingUID, epoch, db.RelayStreamEvent, probe.Through, probe.Digest); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// isolateRefusedRelayPushBatch narrows a refused event push batch to a single
// atomic unit via binary search (O(log m) requests), acknowledges accepted
// healthy prefixes immediately, and holds only the failing task group (plus
// any overlapping close/reopen span) so remaining healthy tasks keep syncing.
func isolateRefusedRelayPushBatch(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	remoteProjectID int64,
	client *Client,
	batch db.RelayBatch,
	syncErr error,
	activeHoldCount int,
	validateLease func(context.Context) error,
) error {
	if batch.Stream != db.RelayStreamEvent || len(batch.Envelopes) == 0 || !isRelayPoisonError(syncErr) {
		return syncErr
	}
	c := binding.RelayConfig
	advanced, recErr := reconcileRelayHubAcceptedCursor(ctx, store, binding, remoteProjectID, client, c.ResetEpoch, validateLease)
	if recErr != nil {
		return recErr
	}
	if advanced {
		return errRelayPushBatchAdvanced
	}
	if activeHoldCount >= maxActiveFederationPushQuarantines {
		return errFederationPushHoldLimit()
	}

	unitEvents, err := relayPushUnitEventsFromEnvelopes(batch.Envelopes)
	if err != nil {
		return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, batch, syncErr, validateLease)
	}
	units := partitionRelayPushUnits(unitEvents)
	if len(units) == 0 {
		return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, batch, syncErr, validateLease)
	}

	lo, hi := 0, len(units)
	after := batch.After
	failingErr := syncErr
	knownFailingAlone := len(units) == 1
	splitRequests := 0

	for hi-lo > 1 {
		if splitRequests >= maxFederationPushSplitRequests {
			return errFederationPushSplitLimit()
		}
		mid := lo + (hi-lo)/2
		leftEnvs := batch.Envelopes[units[lo].Start:units[mid-1].End]
		splitRequests++
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{
			Stream:    db.RelayStreamEvent,
			After:     after,
			Envelopes: leftEnvs,
		})
		if err == nil {
			if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
				return leaseErr
			}
			if ackErr := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); ackErr != nil {
				return ackErr
			}
			after = accepted.Through
			lo = mid
			knownFailingAlone = false
			continue
		}
		if !isRelayPoisonError(err) {
			return err
		}
		hi = mid
		failingErr = err
		knownFailingAlone = (hi - lo) == 1
	}

	failUnit := units[lo]
	failEnvs := batch.Envelopes[failUnit.Start:failUnit.End]
	if !knownFailingAlone {
		if splitRequests >= maxFederationPushSplitRequests {
			return errFederationPushSplitLimit()
		}
		accepted, err := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{
			Stream:    db.RelayStreamEvent,
			After:     after,
			Envelopes: failEnvs,
		})
		if err == nil {
			if leaseErr := validateFederationRunnerLease(ctx, validateLease); leaseErr != nil {
				return leaseErr
			}
			if ackErr := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); ackErr != nil {
				return ackErr
			}
			return errRelayPushBatchAdvanced
		}
		if !isRelayPoisonError(err) {
			return err
		}
		failingErr = err
	}

	// Verify envelope hop integrity before recording durable hold state.
	hop := db.RelayHopAuthority{
		BindingUID:          c.BindingUID,
		ProjectUID:          binding.HubProjectUID,
		AuthorityUID:        c.AuthorityUID,
		SenderInstanceUID:   store.InstanceUID(),
		ReceiverInstanceUID: c.UpstreamInstanceUID,
		Epoch:               c.ResetEpoch,
	}
	seqs := make([]int64, 0, len(failEnvs))
	subjectSet := map[string]bool{}
	for idx := failUnit.Start; idx < failUnit.End; idx++ {
		env := batch.Envelopes[idx]
		if db.ValidateRelayEnvelope(hop, env) != nil {
			return failingErr
		}
		seqs = append(seqs, env.Sequence)
		if unitEvents[idx].Subject != "" {
			subjectSet[unitEvents[idx].Subject] = true
		}
		for _, j := range unitEvents[idx].Joined {
			if j != "" {
				subjectSet[j] = true
			}
		}
	}
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	seedSubjects := slices.Collect(maps.Keys(subjectSet))
	slices.Sort(seedSubjects)
	_, _, err = store.HoldRelayPushQuarantine(ctx, db.HoldRelayPushQuarantineParams{
		ProjectID:         binding.ProjectID,
		BindingUID:        c.BindingUID,
		ResetEpoch:        c.ResetEpoch,
		SeedSubjects:      seedSubjects,
		ExplicitSequences: seqs,
		Error:             failingErr.Error(),
		Now:               time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return errors.Join(failingErr, err)
	}
	return nil
}

// formatRelayPushHoldError summarizes active per-task push holds in an error
// wrapping ErrFederationPushQuarantined so operators and callers know which
// tasks are waiting while healthy tasks continue syncing.
func formatRelayPushHoldError(ctx context.Context, store db.Storage, holds []db.RelayPushHold) error {
	if len(holds) == 0 {
		return nil
	}
	labels := make([]string, 0, len(holds))
	seen := map[string]bool{}
	for _, h := range holds {
		for _, subj := range h.Subjects {
			if seen[subj] {
				continue
			}
			seen[subj] = true
			if subj == db.FederationCronSubject || subj == db.FederationProjectSubject {
				labels = append(labels, subj)
				continue
			}
			if issue, err := store.IssueByUID(ctx, subj, db.IncludeDeletedYes); err == nil && issue.ShortID != "" {
				labels = append(labels, issue.ShortID)
			} else {
				labels = append(labels, subj)
			}
		}
	}
	slices.Sort(labels)
	if len(labels) == 0 {
		return fmt.Errorf("%w: %d refused task group(s) held; inspect with kata federation quarantine", ErrFederationPushQuarantined, len(holds))
	}
	return fmt.Errorf("%w: %d refused task group(s) held (%s); healthy tasks continue syncing — inspect with kata federation quarantine", ErrFederationPushQuarantined, len(holds), strings.Join(labels, ", "))
}
