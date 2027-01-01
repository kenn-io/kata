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
	rows     int
	subjects map[string]bool
	labels   []string
	legacy   bool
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

func loadRelayPushHolds(ctx context.Context, store db.Storage, project db.Project, binding db.FederationBinding, quarantines []db.FederationQuarantine) (*relayPushHolds, error) {
	holds := &relayPushHolds{subjects: map[string]bool{}}
	for _, q := range quarantines {
		if q.Direction != db.FederationQuarantineDirectionPush {
			continue
		}
		holds.rows++
		events, err := store.EventsByUIDs(ctx, binding.ProjectID, q.EventUIDs)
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
			subjects = append(subjects, subject)
			for _, other := range joined {
				holds.subjects[other] = true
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
	return recordRelayEventQuarantineWithMode(ctx, store, binding, direction, batch, syncErr, "", false, validateLease)
}

func recordRelayEventQuarantineWithMode(
	ctx context.Context,
	store db.Storage,
	binding db.FederationBinding,
	direction db.FederationQuarantineDirection,
	batch db.RelayBatch,
	syncErr error,
	subjectLabel string,
	holdAside bool,
	validateLease func(context.Context) error,
) error {
	if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
		return err
	}
	if batch.Stream != db.RelayStreamEvent || len(batch.Envelopes) == 0 || len(batch.Envelopes) > 1024 {
		return syncErr
	}
	if !isPoisonedRelayPushError(syncErr) {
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
	var err error
	if holdAside && direction == db.FederationQuarantineDirectionPush {
		if holder, ok := store.(db.RelayQuarantineStore); ok {
			_, err = holder.HoldRelayPushQuarantine(ctx, params)
			return errors.Join(syncErr, err)
		}
	}
	_, err = store.RecordFederationQuarantine(ctx, params)
	return errors.Join(syncErr, err)
}

type relayPushGroup struct {
	subjects  []string
	envelopes []db.RelayEnvelope
}

func groupRelayPushEnvelopes(ctx context.Context, store db.Storage, projectID int64, envelopes []db.RelayEnvelope) ([]*relayPushGroup, error) {
	uids := make([]string, len(envelopes))
	envByUID := make(map[string]db.RelayEnvelope, len(envelopes))
	for i, env := range envelopes {
		uids[i] = env.SourceUID
		envByUID[env.SourceUID] = env
	}
	events, err := store.EventsByUIDs(ctx, projectID, uids)
	if err != nil {
		return nil, err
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

// isolateRelayRefusedPushGroups isolates refused subject groups from a relay
// push batch so healthy tasks continue syncing while each refused task is held
// in quarantine with its local name.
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
) error {
	c := binding.RelayConfig
	groups, err := groupRelayPushEnvelopes(ctx, store, binding.ProjectID, pending)
	if err != nil || len(groups) <= 1 {
		var label string
		if err == nil && len(groups) == 1 {
			label = formatRelayHeldSubjects(ctx, store, project.Name, groups[0].subjects)
			holds.rows++
			for _, s := range groups[0].subjects {
				holds.subjects[s] = true
			}
			holds.addLabel(label)
		}
		return recordRelayEventQuarantineWithMode(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pending}, initialErr, label, false, validateLease)
	}
	if _, ok := store.(db.RelayQuarantineStore); !ok {
		return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: pending}, initialErr, validateLease)
	}

	type part struct {
		groups  []*relayPushGroup
		refused bool
		err     error
	}
	queue := []part{{groups: groups, refused: true, err: initialErr}}
	requests := 0

	holdGroup := func(g *relayPushGroup, refusal error) error {
		label := formatRelayHeldSubjects(ctx, store, project.Name, g.subjects)
		holdErr := recordRelayEventQuarantineWithMode(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: g.envelopes}, refusal, label, true, validateLease)
		if !errors.Is(holdErr, refusal) {
			return holdErr
		}
		holds.rows++
		for _, s := range g.subjects {
			holds.subjects[s] = true
		}
		holds.addLabel(label)
		return nil
	}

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
			if err := holdGroup(cur.groups[0], refusal); err != nil {
				return err
			}
			continue
		}
		if cur.refused && len(cur.groups) == 1 {
			if holds.rows >= maxActiveFederationPushQuarantines {
				return errFederationPushHoldLimit()
			}
			if err := holdGroup(cur.groups[0], cur.err); err != nil {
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
			// Groups overlap in sequence numbers: test the prefix of group[0]
			// strictly before group[1]'s first sequence so sequence order stays
			// monotonic without skipping group[1].
			g0 := cur.groups[0]
			cut := cur.groups[1].envelopes[0].Sequence
			var prefix, suffix []db.RelayEnvelope
			for _, env := range g0.envelopes {
				if env.Sequence < cut {
					prefix = append(prefix, env)
				} else {
					suffix = append(suffix, env)
				}
			}
			if len(prefix) > 0 && len(suffix) > 0 {
				if requests >= maxFederationPushSplitRequests {
					return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: relayGroupsEnvelopes(cur.groups)}, initialErr, validateLease)
				}
				after, err := store.RelayAcknowledgedThrough(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent)
				if err != nil {
					return err
				}
				requests++
				accepted, sendErr := client.AcceptRelayDeliveries(ctx, remoteProjectID, db.RelayBatch{Stream: db.RelayStreamEvent, After: after, Envelopes: prefix})
				if sendErr == nil {
					if err := validateFederationRunnerLease(ctx, validateLease); err != nil {
						return err
					}
					if err := store.AckRelayDeliveries(ctx, c.BindingUID, c.ResetEpoch, db.RelayStreamEvent, accepted.Through, accepted.Digest); err != nil {
						return err
					}
					// Prefix succeeded; re-insert g0's suffix in sequence order among remaining groups.
					rest := make([]*relayPushGroup, 0, len(cur.groups))
					rest = append(rest, cur.groups[1:]...)
					rest = append(rest, &relayPushGroup{subjects: g0.subjects, envelopes: suffix})
					slices.SortFunc(rest, func(a, b *relayPushGroup) int {
						if a.envelopes[0].Sequence < b.envelopes[0].Sequence {
							return -1
						}
						if a.envelopes[0].Sequence > b.envelopes[0].Sequence {
							return 1
						}
						return 0
					})
					queue = append([]part{{groups: rest, refused: true, err: cur.err}}, queue...)
					continue
				}
				if !isPoisonedRelayPushError(sendErr) {
					return sendErr
				}
				if holds.rows >= maxActiveFederationPushQuarantines {
					return errFederationPushHoldLimit()
				}
				if err := holdGroup(g0, sendErr); err != nil {
					return err
				}
				queue = append([]part{{groups: cur.groups[1:]}}, queue...)
				continue
			}
		}

		// Filter any groups inside cur that already touch a held subject before sending.
		var kept []*relayPushGroup
		for _, g := range cur.groups {
			if relayGroupTouchesHeld(g, holds) {
				if err := holdGroup(g, initialErr); err != nil {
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
			return recordRelayEventQuarantine(ctx, store, binding, db.FederationQuarantineDirectionPush, db.RelayBatch{Stream: db.RelayStreamEvent, Envelopes: relayGroupsEnvelopes(cur.groups)}, initialErr, validateLease)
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
			if holds.rows >= maxActiveFederationPushQuarantines {
				return errFederationPushHoldLimit()
			}
			if err := holdGroup(cur.groups[0], sendErr); err != nil {
				return err
			}
			continue
		}
		queue = append([]part{{groups: cur.groups, refused: true, err: sendErr}}, queue...)
	}
	return nil
}
