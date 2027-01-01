package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

type relayPushHolds struct {
	rows              int
	subjects          map[string]bool
	subjectQuarantine map[string]int64
	quarantinedUIDs   map[string]bool
	labels            []string
	legacy            bool
}

func newRelayPushHolds() *relayPushHolds {
	return &relayPushHolds{
		subjects:          map[string]bool{},
		subjectQuarantine: map[string]int64{},
		quarantinedUIDs:   map[string]bool{},
	}
}

func (h *relayPushHolds) active() bool {
	return h != nil && h.rows > 0
}

func (h *relayPushHolds) err() error {
	if !h.active() {
		return nil
	}
	if len(h.labels) == 0 {
		return db.ErrFederationPushQuarantined
	}
	return fmt.Errorf("%w: holding %s", db.ErrFederationPushQuarantined, strings.Join(h.labels, ", "))
}

func (h *relayPushHolds) addLabel(label string) {
	if label != "" && !slices.Contains(h.labels, label) {
		h.labels = append(h.labels, label)
	}
}

func (h *relayPushHolds) recordHeldGroup(q db.FederationQuarantine, subjects []string, label string) {
	for _, s := range subjects {
		if s == "" {
			continue
		}
		h.subjects[s] = true
		if q.ID > 0 {
			h.subjectQuarantine[s] = q.ID
		}
	}
	for _, u := range q.EventUIDs {
		h.quarantinedUIDs[u] = true
	}
	h.addLabel(label)
}

func (h *relayPushHolds) mergeTargetID(subjects []string) int64 {
	for _, s := range subjects {
		if id := h.subjectQuarantine[s]; id > 0 {
			return id
		}
	}
	return 0
}

func loadRelayPushHolds(ctx context.Context, store db.Storage, project db.Project, binding db.FederationBinding, quarantines []db.FederationQuarantine) (*relayPushHolds, error) {
	holds := newRelayPushHolds()
	for _, q := range quarantines {
		if q.Direction != db.FederationQuarantineDirectionPush {
			continue
		}
		holds.rows++
		for _, u := range q.EventUIDs {
			holds.quarantinedUIDs[u] = true
		}
		events, err := store.EventsByUIDs(ctx, binding.ProjectID, q.EventUIDs)
		if errors.Is(err, db.ErrNotFound) {
			// After an unrelated root reset replaces local history, held push
			// events remain intact in durable hold metadata rather than the
			// events table; decode their subjects from hold metadata so healthy
			// tasks stay unblocked.
			if qStore, ok := store.(db.RelayQuarantineStore); ok {
				heldEvents, allHeld, hErr := qStore.HeldRelayPushEvents(ctx, project.UID, q.EventUIDs)
				if hErr != nil {
					return nil, hErr
				}
				if allHeld && len(heldEvents) > 0 {
					events = make([]db.Event, 0, len(heldEvents))
					for _, re := range heldEvents {
						events = append(events, db.Event{
							UID:             re.EventUID,
							IssueUID:        re.IssueUID,
							RelatedIssueUID: re.RelatedIssueUID,
							Type:            re.Type,
							Payload:         string(re.Payload),
						})
					}
					err = nil
				}
			}
		}
		if errors.Is(err, db.ErrNotFound) {
			holds.legacy = true
			continue
		}
		if err != nil {
			return nil, err
		}
		var subjects []string
		for _, ev := range events {
			subject, joined := federationPushSubjects(ev)
			holds.subjects[subject] = true
			if q.ID > 0 {
				holds.subjectQuarantine[subject] = q.ID
			}
			subjects = append(subjects, subject)
			for _, other := range joined {
				holds.subjects[other] = true
				if q.ID > 0 {
					holds.subjectQuarantine[other] = q.ID
				}
				subjects = append(subjects, other)
			}
		}
		holds.addLabel(formatRelayHeldSubjects(ctx, store, project.Name, subjects))
	}
	return holds, nil
}

func formatRelayHeldSubjects(ctx context.Context, store db.Storage, projectName string, subjects []string) string {
	var parts []string
	seen := map[string]bool{}
	for _, subject := range subjects {
		if subject == "" || seen[subject] {
			continue
		}
		seen[subject] = true
		switch subject {
		case federationCronSubject:
			parts = append(parts, "project cron changes")
		case federationProjectSubject:
			parts = append(parts, "project "+projectName)
		default:
			issue, err := store.IssueByUID(ctx, subject, db.IncludeDeletedYes)
			if err == nil {
				parts = append(parts, fmt.Sprintf("%s#%s (%q)", projectName, issue.ShortID, issue.Title))
			} else {
				parts = append(parts, fmt.Sprintf("task %s", subject))
			}
		}
	}
	return strings.Join(parts, ", ")
}

func isPoisonedRelayPushError(syncErr error) bool {
	if errors.Is(syncErr, db.ErrFederationIngestValidation) || errors.Is(syncErr, db.ErrRemoteEventConflict) || errors.Is(syncErr, db.ErrRemoteEventHashMismatch) {
		return true
	}
	status, ok := errors.AsType[*HubStatusError](syncErr)
	if !ok {
		return false
	}
	_, body, parsed := api.ParsePrefixedErrorEnvelope(status.Body)
	return parsed && ((status.StatusCode == http.StatusBadRequest && (body.Code == "relay_invalid" || body.Code == "cron_permission_denied")) || (status.StatusCode == http.StatusConflict && body.Code == "relay_conflict"))
}

// Only canonical event batches rejected as poisoned data become quarantine.
// Authentication, transient transport, schema skew, receipts and artifacts keep
// their existing retry/revocation behavior. No rejected prefix is acknowledged.
func recordRelayEventQuarantine(ctx context.Context, store db.Storage, binding db.FederationBinding, direction db.FederationQuarantineDirection, batch db.RelayBatch, syncErr error, validateLease func(context.Context) error) error {
	_, persistErr := persistRelayEventQuarantine(ctx, store, binding, direction, batch, syncErr, "", false, 0, validateLease)
	return errors.Join(syncErr, persistErr)
}

// persistRelayEventQuarantine validates the rejected canonical event batch and
// durably persists it in quarantine. Any lease or storage failure is returned
// directly (never joined with syncErr) so callers never mistake a failed write
// for a persisted hold.
func persistRelayEventQuarantine(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	direction db.FederationQuarantineDirection,
	batch db.RelayBatch,
	syncErr error,
	subjectLabel string,
	holdAside bool,
	mergeQuarantineID int64,
	validateLease func(context.Context) error,
) (db.FederationQuarantine, error) {
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return db.FederationQuarantine{}, err
	}
	if batch.Stream != db.RelayStreamEvent || len(batch.Envelopes) == 0 || len(batch.Envelopes) > 1024 {
		return db.FederationQuarantine{}, syncErr
	}
	if !isPoisonedRelayPushError(syncErr) {
		return db.FederationQuarantine{}, syncErr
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
			return db.FederationQuarantine{}, syncErr
		}
		event, err := db.DecodeRelaySourceEvent(envelope.Body)
		if err != nil || event.ProjectUID != hop.ProjectUID || event.EventUID != envelope.SourceUID || event.ContentHash != envelope.SourceHash {
			return db.FederationQuarantine{}, syncErr
		}
		previous = envelope.Sequence
		uids = append(uids, envelope.SourceUID)
	}
	errMsg := syncErr.Error()
	if subjectLabel != "" {
		errMsg = fmt.Sprintf("%s: %s", subjectLabel, errMsg)
	}
	params := db.RecordFederationQuarantineParams{
		ProjectID: binding.ProjectID, Direction: direction,
		FirstEventID: batch.Envelopes[0].Sequence, LastEventID: previous,
		EventUIDs: uids, Error: errMsg, CreatedAt: time.Now().UTC(),
		RelayBindingUID: c.BindingUID, RelayResetEpoch: c.ResetEpoch,
	}
	if holdAside && direction == db.FederationQuarantineDirectionPush {
		holder, ok := store.(db.RelayQuarantineStore)
		if !ok {
			return db.FederationQuarantine{}, errors.New("relay store does not support per-task push quarantine holds")
		}
		return holder.HoldRelayPushQuarantine(ctx, params, mergeQuarantineID)
	}
	return store.RecordFederationQuarantine(ctx, params)
}

type relayPushGroup struct {
	subjects  []string
	envelopes []db.RelayEnvelope
}

func groupRelayPushEnvelopes(envelopes []db.RelayEnvelope) ([]*relayPushGroup, error) {
	envByUID := make(map[string]db.RelayEnvelope, len(envelopes))
	events := make([]db.Event, 0, len(envelopes))
	for _, env := range envelopes {
		re, err := db.DecodeRelaySourceEvent(env.Body)
		if err != nil {
			return nil, err
		}
		envByUID[env.SourceUID] = env
		events = append(events, db.Event{
			ID:              env.Sequence,
			UID:             re.EventUID,
			IssueUID:        re.IssueUID,
			RelatedIssueUID: re.RelatedIssueUID,
			Type:            re.Type,
			Payload:         string(re.Payload),
		})
	}
	evGroups := groupFederationPushEvents(events)
	groups := make([]*relayPushGroup, 0, len(evGroups))
	for _, eg := range evGroups {
		g := &relayPushGroup{subjects: eg.subjects, envelopes: make([]db.RelayEnvelope, 0, len(eg.events))}
		for _, ev := range eg.events {
			if env, ok := envByUID[ev.UID]; ok {
				g.envelopes = append(g.envelopes, env)
			}
		}
		if len(g.envelopes) == 0 {
			continue
		}
		slices.SortFunc(g.envelopes, func(a, b db.RelayEnvelope) int {
			if a.Sequence < b.Sequence {
				return -1
			}
			if a.Sequence > b.Sequence {
				return 1
			}
			return 0
		})
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b *relayPushGroup) int {
		if a.envelopes[0].Sequence < b.envelopes[0].Sequence {
			return -1
		}
		if a.envelopes[0].Sequence > b.envelopes[0].Sequence {
			return 1
		}
		return 0
	})
	return groups, nil
}

func relayGroupTouchesHeld(g *relayPushGroup, holds *relayPushHolds) bool {
	if !holds.active() {
		return false
	}
	return slices.ContainsFunc(g.subjects, func(s string) bool { return holds.subjects[s] })
}

func relayGroupsEnvelopes(groups []*relayPushGroup) []db.RelayEnvelope {
	var out []db.RelayEnvelope
	for _, g := range groups {
		out = append(out, g.envelopes...)
	}
	slices.SortFunc(out, func(a, b db.RelayEnvelope) int {
		if a.Sequence < b.Sequence {
			return -1
		}
		if a.Sequence > b.Sequence {
			return 1
		}
		return 0
	})
	return out
}

func relayGroupSplitLimit(groups []*relayPushGroup) int {
	if len(groups) <= 1 {
		return len(groups)
	}
	// Find a clean sequence boundary near the midpoint so the first half's max
	// sequence stays strictly below the second half's min sequence.
	mid := len(groups) / 2
	maxLeft := make([]int64, len(groups))
	minRight := make([]int64, len(groups))
	for i, g := range groups {
		last := g.envelopes[len(g.envelopes)-1].Sequence
		if i == 0 || last > maxLeft[i-1] {
			maxLeft[i] = last
		} else {
			maxLeft[i] = maxLeft[i-1]
		}
	}
	for i := len(groups) - 1; i >= 0; i-- {
		first := groups[i].envelopes[0].Sequence
		if i == len(groups)-1 || first < minRight[i+1] {
			minRight[i] = first
		} else {
			minRight[i] = minRight[i+1]
		}
	}
	best := -1
	bestDist := len(groups) + 1
	for split := 1; split < len(groups); split++ {
		if maxLeft[split-1] < minRight[split] {
			dist := split - mid
			if dist < 0 {
				dist = -dist
			}
			if dist < bestDist {
				bestDist = dist
				best = split
			}
		}
	}
	return best
}

// holdRelayGroup durably persists one refused subject group into quarantine
// (merging into an existing quarantine for any of its subjects) and removes it
// from the active outbox. Any storage or lease error aborts immediately.
func holdRelayGroup(
	ctx context.Context,
	store db.Storage,
	project db.Project,
	binding db.FederationBinding,
	g *relayPushGroup,
	refusal error,
	holds *relayPushHolds,
	validateLease func(context.Context) error,
) error {
	mergeID := holds.mergeTargetID(g.subjects)
	if mergeID == 0 && holds.rows >= maxActiveFederationPushQuarantines {
		return errFederationPushHoldLimit()
	}
	label := formatRelayHeldSubjects(ctx, store, project.Name, g.subjects)
	q, err := persistRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: g.envelopes}, refusal, label, true, mergeID, validateLease)
	if err != nil {
		return err
	}
	if mergeID == 0 {
		holds.rows++
	}
	holds.recordHeldGroup(q, g.subjects, label)
	return nil
}

// isolateRelayRefusedPushGroups isolates refused subject groups from a relay
// push batch so healthy tasks continue syncing while each refused task is held
// atomically in quarantine with its local name.
func isolateRelayRefusedPushGroups(
	ctx context.Context,
	store db.Storage,
	project db.Project,
	binding db.FederationBinding,
	remoteProjectID int64,
	client *Client,
	pending []db.RelayEnvelope,
	holds *relayPushHolds,
	initialErr error,
	validateLease func(context.Context) error,
	turn *relaySyncTurn,
) error {
	c := binding.RelayConfig
	qStore, ok := store.(db.RelayQuarantineStore)
	if !ok {
		return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pending}, initialErr, validateLease)
	}
	groups, err := groupRelayPushEnvelopes(pending)
	if err != nil || len(groups) == 0 {
		q, persistErr := persistRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pending}, initialErr, "", false, 0, validateLease)
		if persistErr != nil {
			return errors.Join(initialErr, persistErr)
		}
		_ = q
		return initialErr
	}
	if len(groups) == 1 {
		// Hold even a single refused subject group aside in durable metadata so
		// it never blocks subsequent unrelated root checkpoints or new healthy work.
		label := formatRelayHeldSubjects(ctx, store, project.Name, groups[0].subjects)
		if err := holdRelayGroup(ctx, store, project, binding, groups[0], initialErr, holds, validateLease); err != nil {
			return errors.Join(initialErr, err)
		}
		return fmt.Errorf("%w: holding %s (%v)", db.ErrFederationPushQuarantined, label, initialErr)
	}

	type part struct {
		groups  []*relayPushGroup
		refused bool
		err     error
	}
	queue := []part{{groups: groups, refused: true, err: initialErr}}
	requests := 0

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(cur.groups) == 0 {
			continue
		}
		// Hold any group that now touches a held subject without spending a request.
		if len(cur.groups) == 1 && relayGroupTouchesHeld(cur.groups[0], holds) {
			refusal := cur.err
			if refusal == nil {
				refusal = initialErr
			}
			if err := holdRelayGroup(ctx, store, project, binding, cur.groups[0], refusal, holds, validateLease); err != nil {
				return err
			}
			continue
		}
		if cur.refused && len(cur.groups) == 1 {
			if err := holdRelayGroup(ctx, store, project, binding, cur.groups[0], cur.err, holds, validateLease); err != nil {
				return err
			}
			continue
		}
		if cur.refused && len(cur.groups) > 1 {
			split := relayGroupSplitLimit(cur.groups)
			if split > 0 {
				queue = append([]part{{groups: cur.groups[:split]}, {groups: cur.groups[split:]}}, queue...)
				continue
			}
			// Groups overlap in sequence numbers: defer every other group
			// whose envelopes interleave inside group[0]'s span to fresh tail
			// sequence IDs so group[0] can be tested 100% atomically without
			// splitting a single task across separate deliveries.
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			g0 := cur.groups[0]
			g0End := g0.envelopes[len(g0.envelopes)-1].Sequence
			var deferUIDs []string
			var remainingAfter []*relayPushGroup
			for _, other := range cur.groups[1:] {
				if other.envelopes[0].Sequence < g0End {
					for _, env := range other.envelopes {
						deferUIDs = append(deferUIDs, env.SourceUID)
					}
				} else {
					remainingAfter = append(remainingAfter, other)
				}
			}
			if len(deferUIDs) > 0 {
				if err := qStore.DeferRelayOutboxEvents(ctx, c.BindingUID, c.ResetEpoch, deferUIDs); err != nil {
					return err
				}
				// Re-test g0 atomically and keep remainingAfter immediately
				// after g0 (ahead of later queued parts) so delivery and ACK
				// order stays strictly monotonic in outbox sequence numbers.
				nextParts := []part{{groups: []*relayPushGroup{g0}}}
				if len(remainingAfter) > 0 {
					nextParts = append(nextParts, part{groups: remainingAfter})
				}
				queue = append(nextParts, queue...)
				if turn != nil {
					turn.remaining = true
				}
				continue
			}
		}

		// Filter any groups inside cur that already touch a held subject before sending.
		var kept []*relayPushGroup
		for _, g := range cur.groups {
			if relayGroupTouchesHeld(g, holds) {
				if err := holdRelayGroup(ctx, store, project, binding, g, initialErr, holds, validateLease); err != nil {
					return err
				}
				continue
			}
			kept = append(kept, g)
		}
		if len(kept) == 0 {
			continue
		}
		cur.groups = kept

		if requests >= maxFederationPushSplitRequests {
			// Budget exhausted: defer remaining untested groups to the next sync
			// pass instead of permanently quarantining unrelated healthy tasks.
			if turn != nil {
				turn.remaining = true
			}
			return nil
		}
		after, err := store.RelayAcknowledgedThrough(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent)
		if err != nil {
			return err
		}
		envelopes := relayGroupsEnvelopes(cur.groups)
		requests++
		accepted, sendErr := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{Stream: db.RelayStreamEvent, After: after, Envelopes: envelopes})
		if sendErr == nil {
			if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
				return err
			}
			if err := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); err != nil {
				return err
			}
			continue
		}
		if !isPoisonedRelayPushError(sendErr) {
			return sendErr
		}
		if len(cur.groups) == 1 {
			if err := holdRelayGroup(ctx, store, project, binding, cur.groups[0], sendErr, holds, validateLease); err != nil {
				return err
			}
			continue
		}
		queue = append([]part{{groups: cur.groups, refused: true, err: sendErr}}, queue...)
	}
	return nil
}
