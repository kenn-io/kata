package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/lazyre"
)

const (
	// maxFederationPushSplitRequests bounds the extra ingest requests one pass
	// spends on finding which tasks the hub refuses.
	maxFederationPushSplitRequests = 32
	// maxActiveFederationPushQuarantines bounds the refused groups a project
	// holds before its push waits for an operator.
	maxActiveFederationPushQuarantines = 20
)

// Subjects that are not issues. Everything about cron depends on the project's
// shared definitions and controls, so it travels as one group.
const (
	federationCronSubject    = "cron"
	federationProjectSubject = "project"
)

// federationLinkListKeys are the issue lists that a links_changed event carries.
var federationLinkListKeys = []string{
	"blocks_added_uids", "blocks_removed_uids",
	"blocked_by_added_uids", "blocked_by_removed_uids",
	"related_added_uids", "related_removed_uids",
}

// federationPushSubjects names what an event is about, and the other subjects it
// joins to that one. Events that share a
// subject are sent, held and released together, because the hub can read one
// without the other as a different change: a close without its reopen starts
// the next occurrence of a repeating task.
//
// Links inside a creation, a snapshot or a move do not join their peers. The
// hub accepts those while the peer is missing.
func federationPushSubjects(ev db.Event) (subject string, joined []string) {
	if strings.HasPrefix(ev.Type, "cron.") {
		return federationCronSubject, nil
	}
	payload := db.PayloadMap([]byte(ev.Payload))
	if ev.IssueUID == nil || *ev.IssueUID == "" {
		var diff map[string]jsontext.Value
		if json.Unmarshal(payload["diff"], &diff) == nil {
			for key := range diff {
				if db.CronControlKey(key) {
					return federationCronSubject, nil
				}
			}
		}
		return federationProjectSubject, nil
	}
	subject = *ev.IssueUID
	// Kata creates recurring tasks for a cron job, and their number grows with
	// every interval, so a hub that refuses them refuses them as one group.
	if recurring, err := db.PayloadHasNativeRecurringState(ev.Type, string(ev.Payload)); err == nil && recurring {
		joined = append(joined, federationCronSubject)
	}
	switch ev.Type {
	case "issue.created", "issue.snapshot", "issue.moved":
		return subject, joined
	}
	if ev.RelatedIssueUID != nil && *ev.RelatedIssueUID != "" {
		joined = append(joined, *ev.RelatedIssueUID)
	}
	for _, key := range []string{"from_uid", "from_issue_uid", "to_uid", "to_issue_uid", "parent_set_uid", "parent_removed_uid"} {
		if uid, ok := db.StringValue(payload[key]); ok && uid != "" {
			joined = append(joined, uid)
		}
	}
	for _, key := range federationLinkListKeys {
		var uids []string
		if json.Unmarshal(payload[key], &uids) == nil {
			joined = append(joined, uids...)
		}
	}
	return subject, joined
}

// pushGroup is a set of events that share subjects, directly or through each
// other, in event order.
type pushGroup struct {
	subjects []string
	events   []db.Event
}

// groupFederationPushEvents divides events into independent groups, ordered by
// their first event.
func groupFederationPushEvents(events []db.Event) []*pushGroup {
	bySubject := map[string]*pushGroup{}
	var groups []*pushGroup
	for _, ev := range events {
		subject, joined := federationPushSubjects(ev)
		into := bySubject[subject]
		if into == nil {
			into = &pushGroup{subjects: []string{subject}}
			groups = append(groups, into)
			bySubject[subject] = into
		}
		for _, subject := range joined {
			known := bySubject[subject]
			switch known {
			case into:
			case nil:
				into.subjects = append(into.subjects, subject)
				bySubject[subject] = into
			default:
				into.subjects = append(into.subjects, known.subjects...)
				into.events = append(into.events, known.events...)
				for _, moved := range known.subjects {
					bySubject[moved] = into
				}
				known.subjects, known.events = nil, nil
			}
		}
		into.events = append(into.events, ev)
	}
	groups = slices.DeleteFunc(groups, func(group *pushGroup) bool { return len(group.events) == 0 })
	for _, group := range groups {
		slices.SortFunc(group.events, func(a, b db.Event) int { return int(a.ID - b.ID) })
	}
	slices.SortFunc(groups, func(a, b *pushGroup) int { return int(a.events[0].ID - b.events[0].ID) })
	return groups
}

func pushEventUIDs(events []db.Event) map[string]bool {
	uids := make(map[string]bool, len(events))
	for _, ev := range events {
		uids[ev.UID] = true
	}
	return uids
}

func withoutPushEvents(events []db.Event, drop map[string]bool) []db.Event {
	return slices.DeleteFunc(slices.Clone(events), func(ev db.Event) bool { return drop[ev.UID] })
}

// pushPart is one request in the search for the refused change.
type pushPart struct {
	groups []*pushGroup
	// first marks the first half of a divided part. Its second half follows it
	// in the queue.
	first bool
	// refused reports that the change the hub refuses must be in this part,
	// because the hub accepted the other half.
	refused bool
}

func splitPushGroups(groups []*pushGroup) (first, second pushPart) {
	mid := len(groups) / 2
	return pushPart{groups: groups[:mid], first: true}, pushPart{groups: groups[mid:]}
}

// nextPushPart takes the next request from the queue. A part known to hold the
// refused change is divided without being sent.
func nextPushPart(next pushPart, rest []pushPart) (pushPart, []pushPart) {
	for next.refused && len(next.groups) > 1 {
		first, second := splitPushGroups(next.groups)
		next, rest = first, append([]pushPart{second}, rest...)
	}
	return next, rest
}

func (p pushPart) events(pending []db.Event) []db.Event {
	uids := map[string]bool{}
	for _, group := range p.groups {
		for _, ev := range group.events {
			uids[ev.UID] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(pending), func(ev db.Event) bool { return !uids[ev.UID] })
}

// pushHolds is the project's active push quarantines and the tasks that wait,
// for a quarantine or for a move the hub is not ready for.
type pushHolds struct {
	rows     int
	subjects map[string]bool
	// move is the hub's answer that it is not ready for a move. That task waits
	// for the rest of this pass, without a quarantine, because the answer
	// changes once the old project's changes arrive.
	move error
	// projectWide reports a quarantine for a refusal that was not about one
	// task. A second one would say nothing new.
	projectWide bool
	// baseline reports a quarantined adoption baseline. Nothing can pass it.
	baseline bool
}

// loadFederationPushHolds reads the active push quarantines and releases those
// whose cause is known to be gone. A quarantine from an older version can list
// a whole batch; its events and their tasks are held in the same way.
func loadFederationPushHolds(ctx context.Context, store db.Storage, binding db.FederationBinding) (*pushHolds, error) {
	holds := &pushHolds{subjects: map[string]bool{}}
	rows, err := store.ActiveFederationQuarantinesByProject(ctx, binding.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, q := range rows {
		if q.Direction != db.FederationQuarantineDirectionPush {
			continue
		}
		events, err := store.EventsByUIDs(ctx, binding.ProjectID, q.EventUIDs)
		if errors.Is(err, db.ErrNotFound) {
			// Without the events, nobody can tell which tasks must wait.
			return nil, ErrFederationPushQuarantined
		}
		if err != nil {
			return nil, err
		}
		if retry, reason := autoRetryFederationQuarantine(q, events, binding.Actor); retry {
			if _, err := store.RetryFederationQuarantine(ctx, db.RetryFederationQuarantineParams{
				ID: q.ID, ProjectID: binding.ProjectID, Actor: binding.Actor, Reason: reason, Now: time.Now().UTC(),
			}); err != nil {
				return nil, err
			}
			continue
		}
		holds.add(events, q.Error)
	}
	return holds, nil
}

func (h *pushHolds) active() bool { return h.rows > 0 || h.move != nil }

func (h *pushHolds) add(events []db.Event, refusal string) {
	h.rows++
	h.projectWide = h.projectWide || !isFederationContentRefusal(refusal)
	h.baseline = h.baseline || hasFederationSnapshot(events)
	h.hold(events)
}

func (h *pushHolds) hold(events []db.Event) {
	for _, ev := range events {
		subject, joined := federationPushSubjects(ev)
		h.subjects[subject] = true
		for _, other := range joined {
			h.subjects[other] = true
		}
	}
}

// sendable returns the events no quarantine holds. An event that joins a held
// task to another one holds that one too, here and on later pages.
func (h *pushHolds) sendable(events []db.Event) []db.Event {
	if !h.active() {
		return events
	}
	held := map[string]bool{}
	for _, group := range groupFederationPushEvents(events) {
		if !slices.ContainsFunc(group.subjects, func(subject string) bool { return h.subjects[subject] }) {
			continue
		}
		for _, subject := range group.subjects {
			h.subjects[subject] = true
		}
		for _, ev := range group.events {
			held[ev.UID] = true
		}
	}
	return withoutPushEvents(events, held)
}

// moveWaitsError reports that a moved task waits until the hub has its earlier
// changes. It wraps the hub's answer alone, so a caller that can push the old
// project recognizes it and tries again.
type moveWaitsError struct{ err error }

func (e *moveWaitsError) Error() string {
	return "a moved task waits until the hub has its earlier changes: " + e.err.Error()
}

func (e *moveWaitsError) Unwrap() error { return e.err }

func isMoveEvent(ev db.Event) bool { return ev.Type == "issue.moved" }

// isMoveNotReady reports whether the hub refused a batch because something a
// move in it builds on has not arrived.
func isMoveNotReady(hubErr *HubStatusError, batch []db.Event) bool {
	return isMovePushRefusal(hubErr) && federationHubErrorCode(hubErr.Body) == "federation_not_found" &&
		slices.ContainsFunc(batch, isMoveEvent) && !hasFederationSnapshot(batch)
}

// divideAtMoves answers a batch that the hub was not ready for. It returns the
// events that wait and the parts to send: first the tasks without a move, then
// the moves that may be ready. A move whose old project still has changes of the
// task to send is known to be early and costs no request.
func divideAtMoves(ctx context.Context, store db.Storage, batch []db.Event) (waiting []db.Event, parts []pushPart, err error) {
	var plain, moves []*pushGroup
	groups := groupFederationPushEvents(batch)
	for _, group := range groups {
		if !slices.ContainsFunc(group.events, isMoveEvent) {
			plain = append(plain, group)
			continue
		}
		early := len(groups) == 1
		for _, ev := range group.events {
			if early || !isMoveEvent(ev) {
				continue
			}
			if early, err = moveSourcePending(ctx, store, ev); err != nil {
				return nil, nil, err
			}
		}
		if early {
			waiting = append(waiting, group.events...)
		} else {
			moves = append(moves, group)
		}
	}
	if len(moves) > 1 && len(plain) == 0 && len(waiting) == 0 {
		first, second := splitPushGroups(moves)
		return nil, []pushPart{first, second}, nil
	}
	for _, groups := range [][]*pushGroup{plain, moves} {
		if len(groups) > 0 {
			parts = append(parts, pushPart{groups: groups})
		}
	}
	return waiting, parts, nil
}

// moveSourcePending reports whether the project a task moved from still has
// changes of that task to send.
func moveSourcePending(ctx context.Context, store db.Storage, move db.Event) (bool, error) {
	from, _ := db.StringValue(db.PayloadMap([]byte(move.Payload))["from_project_uid"])
	if from == "" || move.IssueUID == nil {
		return false, nil
	}
	project, err := store.ProjectByUID(ctx, from)
	if err == nil {
		var source db.FederationBinding
		if source, err = store.FederationBindingByProject(ctx, project.ID); err == nil {
			id, pendingErr := db.PendingFederationMoveSourceEventID(ctx, store, project.ID, source.PushCursorEventID, *move.IssueUID)
			return id > 0, pendingErr
		}
	}
	if errors.Is(err, db.ErrNotFound) {
		return false, nil
	}
	return false, err
}

func hasFederationSnapshot(events []db.Event) bool {
	return slices.ContainsFunc(events, func(ev db.Event) bool { return db.IsFederationSnapshotEvent(ev.Type) })
}

// projectWideRefusal matches validation errors that every event of the project
// would get, so dividing the batch cannot find a smaller cause.
var projectWideRefusal = lazyre.New(`project is not an enabled federation hub|adoption baseline|event \S* (?:targets project|origin mismatch)`)

// isFederationContentRefusal reports whether a hub refused a push because of
// what an event says. Missing grants, schema or feature differences, and
// unknown errors are about the whole project.
func isFederationContentRefusal(raw string) bool {
	_, hubError, ok := api.ParsePrefixedErrorEnvelope(raw)
	if !ok {
		return false
	}
	return hubError.Code == "remote_event_conflict" ||
		(hubError.Code == "validation" && !projectWideRefusal.MatchString(hubError.Message))
}

func errFederationPushHoldLimit() error {
	return fmt.Errorf("%w: %d refused changes already wait, so the rest stays pending until you retry or skip one with kata federation quarantine",
		ErrFederationPushQuarantined, maxActiveFederationPushQuarantines)
}

func errFederationPushSplitLimit() error {
	return fmt.Errorf("%w: the hub refused several changes; the next sync finds the remaining ones", ErrFederationPushQuarantined)
}
