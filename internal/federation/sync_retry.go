package federation

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
)

// A refused credential needs a change somewhere before a retry can pass: a new
// token, a rebind, or a hub-side grant. Local changes reset the schedule on the
// next pass, so the cap only bounds how long a hub-side grant waits to be
// noticed, while one binding's steady-state traffic drops from a request every
// interval to about four an hour.
const (
	refusedRetryInitialDelay = time.Minute
	refusedRetryMaxDelay     = 15 * time.Minute
	// A throttled or unavailable hub is expected to recover by itself, so its
	// schedule starts at the runner interval and stays short.
	unavailableRetryMaxDelay = 5 * time.Minute
	// maxHonoredRetryAfter bounds a hub's Retry-After hint so a bad value
	// cannot park a binding until the daemon restarts.
	maxHonoredRetryAfter = time.Hour
)

// Reasons the automatic runner waits before it contacts a binding's hub again,
// as api.FederationSyncRetry reports them.
const (
	// syncRetryRefused means the hub refused the binding's credential (401
	// or 403).
	syncRetryRefused = "refused"
	// syncRetryUnavailable means the hub throttled the request or was
	// temporarily unavailable or gave no answer.
	syncRetryUnavailable = "unavailable"
	// syncRetryRelayCrossProjectLinks means a relay hub refused the project
	// because it has cross-project issue links.
	syncRetryRelayCrossProjectLinks = "relay_cross_project_links"
)

// SyncRetries holds the automatic runner's per-binding retry schedules. The
// runner and held-poll watchers write it; status readers may read it concurrently.
// Retry decisions use only this memory: a runner that starts, or a daemon that becomes the runner
// leader, makes a fresh attempt for every binding. A PostgreSQL leader also saves a copy for the
// other daemons to show. Synchronous passes never consult it.
type SyncRetries struct {
	mu     sync.Mutex
	states map[int64]syncRetry
	hubs   map[string]hubRetry
	next   uint64
	// jitter returns how much to adjust a delay, in [0, limit).
	jitter func(limit time.Duration) time.Duration
}

// defaultHubProbeTTL bounds how long a single recovery probe reservation can
// hold back other callers if its request stalls unexpectedly.
const defaultHubProbeTTL = 3 * time.Minute

// hubProbe identifies an acquired hub pull/watch probe so clearHubUnavailable
// only clears a cooldown matching both its version and active probe owner.
type hubProbe struct {
	version uint64
	id      uint64
}

// hubRetry holds a hub-wide pull/watch cooldown after a 429 or 503 capacity
// refusal so one busy hub stops receiving a burst across every project bound to
// it. probeID and probeUntil reserve a single recovery probe once nextAttemptAt
// passes, independently of the cooldown version.
type hubRetry struct {
	version uint64
	// status is the HTTP status of the refusal that set the deadline.
	status        int
	delay         time.Duration
	nextAttemptAt time.Time
	probeID       uint64
	probeUntil    time.Time
}

type syncRetry struct {
	api.FederationSyncRetry
	version uint64
	// delay is the unjittered delay the next failure doubles.
	delay time.Duration
	// identity fingerprints the binding and credential the failure used. A
	// different fingerprint means the operator or a successful sync changed
	// something, and the schedule starts over.
	identity [32]byte
	target   [32]byte
	// held marks a schedule a held poll recorded. Its identity leaves out the
	// sync-progress timestamps, so a push that lands while the refusal is being
	// recorded cannot erase it. blockedFor compares it that way.
	held        bool
	retryOnTick bool
	updatedAt   time.Time
}

// NewSyncRetries returns an empty schedule set with random jitter.
func NewSyncRetries() *SyncRetries {
	return newSyncRetries(func(limit time.Duration) time.Duration {
		if limit <= 0 {
			return 0
		}
		return rand.N(limit) //nolint:gosec // G404: retry jitter spreads load; it is not a secret.
	})
}

func newSyncRetries(jitter func(time.Duration) time.Duration) *SyncRetries {
	return &SyncRetries{
		states: map[int64]syncRetry{},
		hubs:   map[string]hubRetry{},
		jitter: jitter,
	}
}

// FederationSyncRetry returns the binding's retry schedule while the runner is
// waiting on it. A hub cooldown on hubURL is reported when no project retry is
// pending; hubURL is "" for a binding no hub cooldown holds.
func (s *SyncRetries) FederationSyncRetry(projectID int64, hubURL string) (api.FederationSyncRetry, bool) {
	if s == nil {
		return api.FederationSyncRetry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.retryLocked(projectID, hubURL, time.Now())
}

// retryLocked is FederationSyncRetry for a caller holding s.mu.
func (s *SyncRetries) retryLocked(projectID int64, hubURL string, now time.Time) (api.FederationSyncRetry, bool) {
	state, ok := s.states[projectID]
	pause, paused := s.hubs[retryHubKey(hubURL)]
	if paused && pause.nextAttemptAt.After(now) {
		if !ok || !state.NextAttemptAt.After(now) {
			return api.FederationSyncRetry{Reason: syncRetryUnavailable, HTTPStatus: pause.status, NextAttemptAt: pause.nextAttemptAt}, true
		}
	}
	return state.FederationSyncRetry, ok
}

// snapshot copies what FederationSyncRetry reports for every project that has
// a schedule or sits under a hub pause, keyed by project ID.
func (s *SyncRetries) snapshot(bindings []db.FederationBinding) map[int64]api.FederationSyncRetry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int64]api.FederationSyncRetry{}
	now := time.Now()
	for _, binding := range bindings {
		if binding.Role != db.FederationRoleSpoke {
			continue
		}
		hubURL := binding.HubURL
		if binding.RelayConfig != nil {
			hubURL = ""
		}
		if retry, ok := s.retryLocked(binding.ProjectID, hubURL, now); ok {
			out[binding.ProjectID] = retry
		}
	}
	return out
}

// silentHubs holds the hubs that gave a turn no answer during one pass.
type silentHubs map[string]bool

func (h silentHubs) observe(hubURL string, err error) {
	if reason, status, _ := classifySyncRetry(err); reason == syncRetryUnavailable && hubUnreachable(status) {
		h[retryHubKey(hubURL)] = true
	}
}

// deferSilent reports whether the binding waits for a later pass: its hub gave
// this pass no answer, and so did the binding's own last turn. A binding
// without that schedule still runs, so one slow project cannot hold back its
// siblings.
func (s *SyncRetries) deferSilent(silent silentHubs, binding db.FederationBinding, next time.Time) bool {
	if s == nil || !silent[retryHubKey(binding.HubURL)] {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unansweredLocked(binding.ProjectID) == 0 {
		return false
	}
	state := s.states[binding.ProjectID]
	// The version stays, so passOrder still sees when the binding last ran.
	if state.NextAttemptAt.Before(next) {
		state.NextAttemptAt = next.UTC()
		s.states[binding.ProjectID] = state
	}
	return true
}

// passOrder moves bindings whose last turn got no answer behind the others,
// longest without a turn first. A hub's unanswered bindings therefore take turns
// trying it, and one that never gets an answer cannot keep deferring the rest.
func (s *SyncRetries) passOrder(spokes []activeSpokeBinding) []activeSpokeBinding {
	if s == nil {
		return spokes
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	slices.SortStableFunc(spokes, func(a, b activeSpokeBinding) int {
		return cmp.Compare(s.unansweredLocked(a.binding.ProjectID), s.unansweredLocked(b.binding.ProjectID))
	})
	return spokes
}

// unansweredLocked returns the version of the binding's schedule when its last
// turn got no answer, or 0.
func (s *SyncRetries) unansweredLocked(projectID int64) uint64 {
	state := s.states[projectID]
	if state.Reason != syncRetryUnavailable || !hubUnreachable(state.HTTPStatus) {
		return 0
	}
	return state.version
}

// waiting returns the reason of the binding's schedule, or "" when it has
// none, so the caller knows whether blocked needs the credential's identity.
func (s *SyncRetries) waiting(projectID int64, regular bool) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[projectID]
	// A tick can arrive just before the deadline measured from completion.
	// Project wakes still observe that deadline.
	if regular && state.retryOnTick {
		return ""
	}
	return state.Reason
}

// blocked reports whether the runner must skip the binding now. A schedule
// recorded for a different binding or credential identity is dropped first.
// The relay cross-project-links schedule ignores identity, as it always has:
// it waits for the local project to change, not the credential.
func (s *SyncRetries) blocked(projectID int64, identity [32]byte, now time.Time) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.states[projectID]
	if !ok {
		return false
	}
	if state.Reason != syncRetryRelayCrossProjectLinks && state.identity != identity {
		delete(s.states, projectID)
		return false
	}
	return now.Before(state.NextAttemptAt)
}

// blockedFor is blocked for a binding and credential. The mutex guards both
// the choice of identity and its comparison: a held poll's schedule compares
// heldRetryIdentity, any other compares syncRetryIdentity.
func (s *SyncRetries) blockedFor(ctx context.Context, projectID int64, binding db.FederationBinding, credential config.FederationCredential, now time.Time, version uint64) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.states[projectID]
	if ctx.Err() != nil || (ok && state.version != version) {
		return true
	}
	if !ok {
		return false
	}
	identity, err := syncRetryIdentity(binding, credential)
	if state.held {
		identity, err = heldRetryIdentity(binding, credential)
		if !binding.UpdatedAt.Equal(state.updatedAt) && (binding.LastSyncAt == nil || !binding.UpdatedAt.Equal(*binding.LastSyncAt)) {
			delete(s.states, projectID)
			return false
		}
	}
	if err != nil {
		return false
	}
	if state.identity != identity {
		delete(s.states, projectID)
		return false
	}
	return now.Before(state.NextAttemptAt)
}

// version returns the schedule visible when an attempt starts.
func (s *SyncRetries) version(projectID int64) uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.states[projectID].version
}

// record schedules the binding's next attempt after a turn that completed at
// completed. A turn that ended without a retryable refusal clears the schedule.
func (s *SyncRetries) record(projectID int64, identity [32]byte, err error, interval time.Duration, completed time.Time) {
	s.recordSchedule(projectID, identity, identity, false, err, interval, completed, nil, time.Time{})
}

// recordSchedule preserves a schedule written after the turn started. held
// marks a held poll's schedule, whose identity heldRetryIdentity builds.
func (s *SyncRetries) recordSchedule(projectID int64, identity, target [32]byte, held bool, err error, interval time.Duration, completed time.Time, started *uint64, updatedAt time.Time) {
	if s == nil {
		return
	}
	reason, status, retryAfter := classifySyncRetry(err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == "" {
		if started == nil || s.states[projectID].version == *started {
			delete(s.states, projectID)
		}
		return
	}
	previous, ok := s.states[projectID]
	hadPrevious := ok
	if ok && started != nil && previous.version != *started && previous.target != target {
		return
	}
	if ok && (previous.Reason != reason || previous.target != target) {
		ok = false
	}
	s.next++
	next := syncRetry{identity: identity, target: target, held: held, version: s.next, updatedAt: updatedAt}
	if hadPrevious && started != nil && previous.version != *started && previous.target == target {
		next.identity, next.held = target, true
		if previous.held {
			next.updatedAt = previous.updatedAt
		}
	}
	next.Reason, next.HTTPStatus = reason, status
	next.Failures = 1
	if ok {
		next.Failures = previous.Failures + 1
	}
	wait := time.Duration(0)
	switch reason {
	case syncRetryRelayCrossProjectLinks:
		// Unchanged relay refusal schedule: no jitter, doubling to the
		// reconciler's five-minute cap, never shorter than the interval.
		next.delay = max(time.Minute, interval)
		if ok {
			next.delay = max(interval, doubledDelay(previous.delay))
		}
		wait = next.delay
	case syncRetryRefused:
		next.delay = nextRetryDelay(previous.delay, ok, max(refusedRetryInitialDelay, interval), max(refusedRetryMaxDelay, interval))
		wait = max(next.delay-s.jitter(next.delay/4), interval, min(retryAfter, maxHonoredRetryAfter))
	case syncRetryUnavailable:
		limit := unavailableRetryMaxDelay
		if hubUnreachable(status) {
			limit = interval
			next.retryOnTick = retryAfter < interval
		}
		next.delay = nextRetryDelay(previous.delay, ok, interval, max(limit, interval))
		wait = max(next.delay-s.jitter(next.delay/4), interval, min(retryAfter, maxHonoredRetryAfter))
	}
	next.NextAttemptAt = completed.Add(wait).UTC()
	if hadPrevious && previous.target == target && previous.NextAttemptAt.After(next.NextAttemptAt) {
		next.NextAttemptAt = previous.NextAttemptAt
		next.retryOnTick = next.retryOnTick && previous.retryOnTick
	}
	s.states[projectID] = next
}

func hubUnreachable(status int) bool {
	return status == 0 || status == http.StatusBadGateway || status == http.StatusGatewayTimeout
}

func nextRetryDelay(previous time.Duration, continuing bool, initial, limit time.Duration) time.Duration {
	if !continuing {
		return min(initial, limit)
	}
	return doubledDelayTo(previous, limit)
}

// retain drops schedules for bindings that are no longer active spokes, so a
// binding that is disabled and enabled again starts over.
func (s *SyncRetries) retain(active map[int64]bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for projectID := range s.states {
		if !active[projectID] {
			delete(s.states, projectID)
		}
	}
}

func (s *SyncRetries) reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.states)
	clear(s.hubs)
}

func retryHubKey(hubURL string) string {
	canonical, err := httpurl.CanonicalHTTPBaseURL(hubURL)
	if err == nil && canonical != "" {
		return canonical
	}
	return strings.TrimSpace(hubURL)
}

// recordHubUnavailable backs off pull and watch traffic targeting hubURL after
// a 429 or 503 capacity refusal. Additive jitter keeps the wait at or above
// both interval and Retry-After while spreading retries across spokes.
//
// started is the hub cooldown version observed when the failing request began.
// Only the first failure or a failing post-cooldown recovery probe (started ==
// previous.version) escalates delay; concurrent pre-cooldown failures that
// arrive afterward preserve the active delay and probe reservation while still
// honoring any longer Retry-After.
func (s *SyncRetries) recordHubUnavailable(hubURL string, started uint64, status int, retryAfter, interval time.Duration, completed time.Time) time.Duration {
	if s == nil {
		return 0
	}
	key := retryHubKey(hubURL)
	if key == "" {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hubs == nil {
		s.hubs = map[string]hubRetry{}
	}
	previous, ok := s.hubs[key]
	probeID, probeUntil := previous.probeID, previous.probeUntil
	var version uint64
	var delay time.Duration
	escalate := !ok || started == previous.version
	if escalate {
		delay = nextRetryDelay(previous.delay, ok, interval, max(unavailableRetryMaxDelay, interval))
	} else {
		delay = previous.delay
	}
	base := max(delay, min(retryAfter, maxHonoredRetryAfter))
	wait := base + s.jitter(base/4)
	nextAt := completed.Add(wait).UTC()
	extended := ok && nextAt.After(previous.nextAttemptAt)
	if ok && previous.nextAttemptAt.After(nextAt) {
		nextAt = previous.nextAttemptAt
	}
	if escalate || extended {
		// Bump version on any first/probe failure or whenever a late Retry-After
		// extends nextAttemptAt, so an earlier in-flight probe cannot clear the
		// extended wait.
		s.next++
		version = s.next
	} else {
		version = previous.version
		status = previous.status
	}
	s.hubs[key] = hubRetry{
		version: version, status: status, delay: delay, nextAttemptAt: nextAt,
		probeID: probeID, probeUntil: probeUntil,
	}
	return max(nextAt.Sub(completed), 0)
}

// clearHubUnavailable ends a hub's capacity cooldown after an eligible
// recovery request succeeds. An older in-flight request whose started version
// predates a newer or extended cooldown, or an expired probe superseded by a
// newer probe owner, cannot erase it.
func (s *SyncRetries) clearHubUnavailable(hubURL string, probe hubProbe) {
	if s == nil {
		return
	}
	key := retryHubKey(hubURL)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.hubs[key]
	if ok && state.version == probe.version && (state.probeID == 0 || state.probeID == probe.id) {
		delete(s.hubs, key)
	}
}

// acquireHubProbe checks whether hubURL may be contacted for a pull or watch at
// now. While a hub is healthy it admits every caller concurrently with a zero
// probe. While its cooldown is active it denies callers until nextAttemptAt.
// Once the cooldown expires it admits one recovery probe at a time (bounded by
// probeTTL) until that probe finishes or expires.
func (s *SyncRetries) acquireHubProbe(hubURL string, now time.Time, probeTTL time.Duration) (release func(), allowed bool, retryAt time.Time, probe hubProbe) {
	if s == nil {
		return func() {}, true, time.Time{}, hubProbe{}
	}
	key := retryHubKey(hubURL)
	if key == "" {
		return func() {}, true, time.Time{}, hubProbe{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.hubs[key]
	if !ok {
		return func() {}, true, time.Time{}, hubProbe{}
	}
	if now.Before(state.nextAttemptAt) {
		return nil, false, state.nextAttemptAt, hubProbe{version: state.version}
	}
	if state.probeID != 0 && now.Before(state.probeUntil) {
		return nil, false, time.Time{}, hubProbe{version: state.version}
	}
	if probeTTL <= 0 {
		probeTTL = defaultHubProbeTTL
	}
	s.next++
	probeID := s.next
	state.probeID = probeID
	state.probeUntil = now.Add(probeTTL).UTC()
	s.hubs[key] = state
	acquired := hubProbe{version: state.version, id: probeID}
	return sync.OnceFunc(func() { s.releaseHubProbe(key, probeID) }), true, time.Time{}, acquired
}

func (s *SyncRetries) releaseHubProbe(key string, probeID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.hubs[key]
	if ok && state.probeID == probeID {
		state.probeID = 0
		state.probeUntil = time.Time{}
		s.hubs[key] = state
	}
}

// hubBlockedUntil reports whether hubURL is in a capacity cooldown at now.
func (s *SyncRetries) hubBlockedUntil(hubURL string, now time.Time) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	key := retryHubKey(hubURL)
	if key == "" {
		return time.Time{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.hubs[key]
	if !ok {
		return time.Time{}, false
	}
	if now.Before(state.nextAttemptAt) {
		return state.nextAttemptAt, true
	}
	if state.probeID != 0 && now.Before(state.probeUntil) {
		return time.Time{}, true
	}
	return time.Time{}, false
}

func (s *SyncRetries) hubBlocked(hubURL string, now time.Time) bool {
	_, blocked := s.hubBlockedUntil(hubURL, now)
	return blocked
}

// classifySyncRetry finds the hub response that decides a failed turn's retry
// schedule. A refused credential outranks a throttled request because only an
// operator or hub change can clear it. The longest Retry-After hint from any
// throttled response in the turn still applies, even under a refusal. A
// refusal of one pushed issue's move (federation_project_not_enrolled) is not
// a credential refusal: the pull still ran with the same credential.
func classifySyncRetry(err error) (reason string, status int, retryAfter time.Duration) {
	if errors.Is(err, errRelayCrossProjectLinks) {
		return syncRetryRelayCrossProjectLinks, http.StatusConflict, 0
	}
	for _, hubErr := range hubStatusErrors(err) {
		switch hubErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			if federationHubErrorCode(hubErr.Body) == db.FederationProjectNotEnrolledCode {
				continue
			}
			if reason != syncRetryRefused {
				reason, status = syncRetryRefused, hubErr.StatusCode
			}
		default:
			if !hubUnavailable(hubErr.StatusCode) {
				continue
			}
			if reason == "" {
				reason, status = syncRetryUnavailable, hubErr.StatusCode
			}
			retryAfter = max(retryAfter, hubErr.RetryAfter)
		}
	}
	if reason == "" && noAnswer(err) {
		return syncRetryUnavailable, 0, 0
	}
	return reason, status, retryAfter
}

func hubUnavailable(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusInternalServerError || code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func noAnswer(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, errIncompleteHubResponse) {
		return true
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = errors.Unwrap(urlErr)
	}
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// hubAskedToWait reports whether the hub throttled a request or said it was
// temporarily unavailable (429 or 503).
func hubAskedToWait(err error) bool {
	for _, hubErr := range hubStatusErrors(err) {
		if hubErr.StatusCode == http.StatusTooManyRequests || hubErr.StatusCode == http.StatusServiceUnavailable {
			return true
		}
	}
	return false
}

// hubCapacityUnavailable reports whether err indicates hub-wide throttling or
// unavailability suitable for a shared hub pull/watch cooldown. The hub uses
// 503 signature_invalid for both a single enrollment's signing-key fault
// (signingpolicy.ErrKey) and a hub verifier state fault
// (federationsigning.ErrState); because the wire code cannot distinguish them,
// we keep 503 signature_invalid on per-binding exponential backoff so one
// misconfigured enrollment cannot pause healthy siblings on the same hub.
func hubCapacityUnavailable(err error) bool {
	for _, hubErr := range hubStatusErrors(err) {
		if hubErr.StatusCode == http.StatusTooManyRequests {
			return true
		}
		if hubErr.StatusCode == http.StatusServiceUnavailable &&
			federationHubErrorCode(hubErr.Body) != "signature_invalid" {
			return true
		}
	}
	return false
}

// hubStatusErrors walks a joined or wrapped error tree in order.
func hubStatusErrors(err error) []*HubStatusError {
	var out []*HubStatusError
	var walk func(error)
	walk = func(err error) {
		if err == nil {
			return
		}
		if hubErr, ok := err.(*HubStatusError); ok { //nolint:errorlint // The walk visits every wrapped error itself.
			out = append(out, hubErr)
		}
		switch wrapped := err.(type) { //nolint:errorlint // The walk visits every wrapped error itself.
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		}
	}
	walk(err)
	return out
}

// syncRetryIdentity fingerprints the binding fields and stored credential a
// sync turn depends on. A rebind, re-enable, new token, provider refresh, or a
// successful sync from another path (which moves LastSyncAt) changes it.
// Disabling or enabling a binding rewrites it and moves UpdatedAt, so a binding
// disabled and enabled again between two passes changes it too. The token is
// hashed with the rest and never kept.
func syncRetryIdentity(binding db.FederationBinding, credential config.FederationCredential) ([32]byte, error) {
	material, err := json.Marshal(struct {
		HubURL        string
		HubProjectID  int64
		HubProjectUID string
		Actor         string
		AllowInsecure bool
		PushEnabled   bool
		CreatedAt     time.Time
		UpdatedAt     time.Time
		LastSyncAt    *time.Time
		RelayConfig   *db.RelayBindingConfig
		Credential    config.FederationCredential
	}{
		binding.HubURL, binding.HubProjectID, binding.HubProjectUID, binding.Actor,
		binding.AllowInsecure, binding.PushEnabled, binding.CreatedAt, binding.UpdatedAt, binding.LastSyncAt,
		binding.RelayConfig, credential,
	})
	if err != nil {
		return [32]byte{}, fmt.Errorf("fingerprint federation binding for retry: %w", err)
	}
	return sha256.Sum256(material), nil
}

// heldRetryIdentity omits timestamps a sync can update. blockedFor checks the
// binding's update time separately to detect operator changes.
func heldRetryIdentity(binding db.FederationBinding, credential config.FederationCredential) ([32]byte, error) {
	binding.UpdatedAt, binding.LastSyncAt = time.Time{}, nil
	return syncRetryIdentity(binding, credential)
}

// parseRetryAfter reads a Retry-After header as delay seconds or an HTTP date.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(min(seconds, int64(maxHonoredRetryAfter/time.Second))) * time.Second
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return max(at.Sub(now), 0)
}

func (r *Runner) effectiveInterval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return 30 * time.Second
}

// syncRetryStore saves the runner leader's holds where the other daemons on
// its database read them.
type syncRetryStore interface {
	SaveFederationSyncRetries(ctx context.Context, data []byte) error
	ListFederationBindings(ctx context.Context) ([]db.FederationBinding, error)
}

// newSyncRetryCopier returns a function that saves retries' holds to store when
// they differ from the last set written. A failed save leaves that set alone,
// so the next call tries again. A new copier starts with nothing written: a former leader's row is
// hidden from readers once its session no longer holds the runner lock.
func newSyncRetryCopier(store syncRetryStore, retries *SyncRetries, onError func(error)) func(context.Context) {
	written := map[int64]api.FederationSyncRetry{}
	return func(ctx context.Context) {
		retries.mu.Lock()
		idle := len(retries.states) == 0 && len(retries.hubs) == 0
		retries.mu.Unlock()
		if idle && len(written) == 0 {
			return
		}
		bindings, err := store.ListFederationBindings(ctx)
		var holds map[int64]api.FederationSyncRetry
		if err == nil {
			holds = retries.snapshot(bindings)
		}
		if err == nil && maps.Equal(holds, written) {
			return
		}
		var data []byte
		if err == nil && len(holds) > 0 {
			data, err = json.Marshal(holds)
		}
		if err == nil {
			err = store.SaveFederationSyncRetries(ctx, data)
		}
		if err != nil {
			if ctx.Err() == nil && onError != nil {
				onError(fmt.Errorf("save federation sync retries: %w", err))
			}
			return
		}
		written = holds
	}
}
