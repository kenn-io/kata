package daemon

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/commentref"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/shellquote"
)

// openChildrenSampleLimit caps the number of children listed inline in the
// parent-close refusal message. The full count is surfaced as a "(N more)"
// suffix so the user knows to consult `kata show` for the rest.
const openChildrenSampleLimit = 10

// defaultSiblingThrottleWindow is the default look-back period over which
// sibling closes by the same actor under the same parent are counted when the
// opt-in burst throttle is enabled. siblingThrottleLimit is the threshold: at
// the Nth close (N == limit) the actor has already closed (limit) prior
// siblings, and the next close is refused.
const (
	defaultSiblingThrottleWindow = 60 * time.Second
	siblingThrottleLimit         = 3
)

// repeatedMessageWindow is the look-back period for the repeated-message
// guard (spec §3.10). Closes of sibling issues with an identical normalized
// message by the same actor within this window are refused.
const repeatedMessageWindow = 30 * time.Minute

// CheckParentCloseCompleteness refuses a close on an issue with open
// children. The handler maps a refusal to a 409 with code
// `parent_has_open_children`. The single-line hint lists the same refs
// as the detailed refusal without including child titles.
//
// The detailed list uses bare refs within the parent's project. The hint
// qualifies every ref so it also works from another workspace.
func CheckParentCloseCompleteness(
	ctx context.Context, d db.Storage, issueID int64, issueShortID string, parentProjectID int64,
) (hint string, refusal error) {
	children, total, err := d.OpenChildrenOf(ctx, issueID, openChildrenSampleLimit)
	if err != nil {
		return "", err
	}
	if total == 0 {
		return "", nil
	}
	renderer := newGuardRefRenderer(d, parentProjectID)
	refs := make([]string, 0, len(children))
	lines := make([]string, 0, len(children))
	for _, c := range children {
		ref := renderer.qualifiedRef(ctx, c.ProjectID, c.ShortID)
		refs = append(refs, shellquote.Quote(ref))
		if c.ProjectID == parentProjectID {
			ref = c.ShortID
		}
		lines = append(lines, fmt.Sprintf("  %s  %s", ref, c.Title))
	}
	suffix := ""
	if more := total - len(refs); more > 0 {
		parentRef := renderer.qualifiedRef(ctx, parentProjectID, issueShortID)
		suffix = fmt.Sprintf("(%d more, see all child links with `kata show --json -- %s`)", more, shellquote.Quote(parentRef))
		lines = append(lines, "  ... "+suffix)
	}
	if len(refs) > 0 {
		hint = "Close open children first: " + strings.Join(refs, ", ")
		if suffix != "" {
			hint += " " + suffix
		}
	}
	return hint, fmt.Errorf(
		"refusing — issue has %d open children:\n%s\nClose children first, "+
			"or scope this issue differently",
		total, strings.Join(lines, "\n"))
}

// guardRefRenderer renders sibling/parent/prior refs for throttle refusal
// messages and close.throttled audit payloads. Sibling cohorts are defined
// by the shared parent edge and may span projects, while a bare short_id is
// only unique within one project — so peers outside the closing issue's
// project render qualified ("project#short_id"). Lookup errors soft-fail to
// the bare short_id already hydrated on the event: the guards never block
// or distort a close over a render-path read error.
type guardRefRenderer struct {
	d          db.Storage
	subjectPID int64
	names      map[int64]string
}

func newGuardRefRenderer(d db.Storage, subjectProjectID int64) *guardRefRenderer {
	return &guardRefRenderer{d: d, subjectPID: subjectProjectID, names: map[int64]string{}}
}

// issueRef renders iss bare when it shares the subject's project and
// qualified otherwise.
func (r *guardRefRenderer) issueRef(ctx context.Context, iss db.Issue) string {
	if iss.ProjectID == r.subjectPID {
		return iss.ShortID
	}
	return r.qualifiedRef(ctx, iss.ProjectID, iss.ShortID)
}

func (r *guardRefRenderer) qualifiedRef(ctx context.Context, projectID int64, shortID string) string {
	name, ok := r.names[projectID]
	if !ok {
		project, err := r.d.ProjectByID(ctx, projectID)
		if err != nil {
			return shortID
		}
		name = project.Name
		r.names[projectID] = name
	}
	return qualifiedID(name, shortID)
}

// eventIssueRef renders the issue a close event points at. The event's
// hydrated short_id is the bare fallback when the issue row can no longer
// be loaded (purged peer); ok=false means the event carries no issue label
// at all and the caller should skip the entry.
func (r *guardRefRenderer) eventIssueRef(ctx context.Context, ev db.Event) (string, bool) {
	if ev.IssueID != nil {
		if iss, err := r.d.IssueByID(ctx, *ev.IssueID); err == nil {
			return r.issueRef(ctx, iss), true
		}
	}
	if ev.IssueShortID != nil {
		return *ev.IssueShortID, true
	}
	return "", false
}

// CheckSiblingCloseThrottle implements spec §3.9. When the close is allowed,
// it returns refusal=nil and the other fields are zero. When refused, it
// returns the parent's display ref, the recent sibling-close cohort (display
// refs ordered newest-first), and a descriptive error; the handler maps
// the refusal to a 429 sibling_throttle and feeds parentRef+cohort into
// the close.throttled audit event. Cohorts span projects (the parent edge,
// not the project, defines siblinghood), so refs are qualified
// ("project#short_id") for peers outside the closing issue's project.
//
// Issues with no parent link are not throttled — the rule depends on a shared
// parent. Database lookup errors soft-fail (refusal=nil) so a broken read path
// cannot block legitimate closes; the structural guards above this one
// (parent completeness, evidence) already surface real correctness problems.
//
// Concurrency note (v1 trade-off): this guard runs as a read before the
// close transaction. Two concurrent close requests under the same parent
// can both pass the read at the limit boundary (each sees N-1 siblings)
// and then commit, momentarily exceeding the configured limit by the number
// of in-flight requests. Any subsequent close in the same window observes
// the now-elevated count and is refused. Refused
// attempts that do hit the guard emit close.throttled audit events, so
// the signal is preserved for operators reviewing the throttle's
// effectiveness. v2 may fold the throttle check into the close
// transaction itself to close the race; for now the audit trail is the
// record of refused attempts and the limit's eventual self-correction is
// the practical bound.
func CheckSiblingCloseThrottle(
	ctx context.Context, d db.Storage,
	issue db.Issue, actor string, now time.Time, window time.Duration,
) (parentRef string, cohort []string, refusal error) {
	if window <= 0 {
		window = defaultSiblingThrottleWindow
	}
	parentLink, err := d.ParentOf(ctx, issue.ID)
	if err != nil {
		// ErrNotFound = no parent set; any other error is treated as a soft
		// failure rather than blocking the close.
		return "", nil, nil
	}
	since := now.Add(-window)
	siblings, err := d.RecentSiblingCloses(ctx, parentLink.ToIssueID, issue.ID, actor, since)
	if err != nil {
		return "", nil, nil
	}
	if len(siblings) < siblingThrottleLimit {
		return "", nil, nil
	}
	parentIssue, err := d.IssueByID(ctx, parentLink.ToIssueID)
	if err != nil {
		return "", nil, nil
	}
	render := newGuardRefRenderer(d, issue.ProjectID)
	parentRef = render.issueRef(ctx, parentIssue)
	lines := make([]string, 0, len(siblings))
	refs := make([]string, 0, len(siblings))
	for _, ev := range siblings {
		ref, ok := render.eventIssueRef(ctx, ev)
		if !ok {
			continue
		}
		refs = append(refs, ref)
		lines = append(lines, fmt.Sprintf("  %s closed %s ago",
			ref, humanizeDuration(now.Sub(ev.CreatedAt))))
	}
	refusal = fmt.Errorf(
		"sibling-close throttle: you closed %d children of %s in the last %s:\n%s\n"+
			"Slow down and review the scope of each remaining child before closing. "+
			"Wait for the throttle window to clear, or ask a human reviewer to inspect and close",
		len(siblings), parentRef, humanizeDuration(window),
		strings.Join(lines, "\n"))
	return parentRef, refs, refusal
}

// CheckRepeatedMessageGuard implements spec §3.10. When the close is allowed,
// all returns are zero. When refused, it returns the prior matching close's
// display ref, the parent's display ref, and a descriptive error; the
// handler maps the refusal to a 429 duplicate_message and feeds priorRef
// and parentRef into the close.throttled audit event without re-resolving
// the parent. Like the sibling throttle, the cohort spans projects, so refs
// are qualified for peers outside the closing issue's project.
//
// The guard only applies to reason=done and reason=audit-no-change closes
// on parented issues: wontfix / duplicate / superseded plausibly reuse
// boilerplate, and unparented issues lack the shared-parent context that
// turns a reused message into a strong abuse signal. Database lookup
// errors soft-fail (refusal=nil) so a broken read path cannot block
// legitimate closes; the structural guards above this one already surface
// real correctness problems.
//
// Concurrency note (v1 trade-off): same race window as
// CheckSiblingCloseThrottle — this is a read before the close
// transaction, so two concurrent closes with identical messages can both
// pass the read and commit. The second distinct close-with-this-message in
// the window is recorded; any later
// close that re-runs the read sees the prior message and is refused.
// close.throttled audit events fire for guarded attempts, so the signal
// is preserved. v2 may move the check into the close transaction; for v1
// the audit trail and the window's later self-correction bound the
// exposure.
func CheckRepeatedMessageGuard(
	ctx context.Context, d db.Storage,
	issue db.Issue,
	actor, reason, message string, now time.Time,
) (priorRef, parentRef string, refusal error) {
	if reason != "done" && reason != "audit-no-change" {
		return "", "", nil
	}
	parentLink, err := d.ParentOf(ctx, issue.ID)
	if err != nil {
		// ErrNotFound = no parent set; any other error is treated as a soft
		// failure rather than blocking the close.
		return "", "", nil
	}
	norm := NormalizeMessage(message)
	// An empty normalized message carries no signature to match against.
	// Skip the guard so the TUI bypass path (which stores message="") and
	// any legitimate caller that forgot to supply a message do not get
	// false 429s for "identical" empty prose across siblings.
	if norm == "" {
		return "", "", nil
	}
	since := now.Add(-repeatedMessageWindow)
	prior, err := d.RecentSameMessageClose(ctx, parentLink.ToIssueID, issue.ID, actor, norm, since)
	if err != nil || prior == nil {
		return "", "", nil
	}
	render := newGuardRefRenderer(d, issue.ProjectID)
	if ref, ok := render.eventIssueRef(ctx, *prior); ok {
		priorRef = ref
	}
	if parentIssue, perr := d.IssueByID(ctx, parentLink.ToIssueID); perr == nil {
		parentRef = render.issueRef(ctx, parentIssue)
	}
	refusal = fmt.Errorf(
		"refusing — identical close message to your close of %s at %s. "+
			"Both issues share a parent, and the message has not changed. "+
			"Each closure should describe its specific issue. If the same "+
			"prose truly applies, close as `--duplicate-of` or "+
			"`--superseded-by` instead",
		priorRef, prior.CreatedAt.Format("15:04:05"))
	return priorRef, parentRef, refusal
}

// humanizeDuration renders d as "N sec" through one minute and "N min"
// otherwise.
// Used by the throttle error to describe how long ago each sibling closed.
func humanizeDuration(d time.Duration) string {
	if d <= time.Minute {
		return fmt.Sprintf("%d sec", int(d.Seconds()))
	}
	return fmt.Sprintf("%d min", int(d.Minutes()))
}

// emitThrottledEvent records a close.throttled audit event when a throttle
// guard refuses a close. It persists the event, broadcasts it on the SSE
// stream, and queues it for webhook hooks so audit/replay tools surface the
// refusal alongside other lifecycle events. The payload's Reason field is
// "sibling-burst" (§3.9) or "duplicate-message" (§3.10); Cohort is set on
// the burst path and Prior on the duplicate-message path.
func emitThrottledEvent(
	ctx context.Context, cfg ServerConfig, issue db.Issue,
	actor string, payload db.CloseThrottledPayload,
) error {
	evt, err := cfg.DB.InsertCloseThrottledEvent(ctx, issue.ID, actor, payload)
	if err != nil {
		return fmt.Errorf("emit close.throttled: %w", err)
	}
	cfg.Publish().Event(issue.ProjectID, evt)
	return nil
}

// Open-blocker close policies, set by [close.verification] open_blockers.
const (
	OpenBlockersWarn  = "warn"
	OpenBlockersBlock = "block"
	OpenBlockersOff   = "off"
)

// CloseVerificationPolicy is the runtime form of [close.verification] in
// <KATA_HOME>/config.toml.
type CloseVerificationPolicy struct {
	// OpenBlockers is warn, block, or off. Empty means warn.
	OpenBlockers string
}

// findingResolutionRecords reads issue's comment graph without the caller's
// token scope, so finding status is the same for every caller. Only status and
// handles on issue derived from it leave the daemon.
func findingResolutionRecords(ctx context.Context, cfg ServerConfig, issue db.Issue) ([]commentref.Record, error) {
	data, err := cfg.DB.ReadCommentGraph(ctx, db.CommentGraphQuery{ProjectID: issue.ProjectID, SelectedIssueID: issue.ID, VerdictClosure: true})
	if err != nil {
		return nil, internalAPIError(err)
	}
	return projectCommentGraph(ctx, data)
}

// checkOpenBlockerFindings reads the unresolved blocker findings on issue for
// done and audit-no-change closes. Block mode refuses the close; warn mode
// returns their handles for the response. Resolutions count wherever they were
// posted, so a caller limited to part of the project gets the same answer as
// one who can read it all; only handles on issue itself are returned.
func checkOpenBlockerFindings(ctx context.Context, cfg ServerConfig, issue db.Issue, reason string) ([]string, error) {
	mode := cfg.CloseVerification.OpenBlockers
	if mode == OpenBlockersOff || (reason != "done" && reason != "audit-no-change") {
		return nil, nil
	}
	comments, err := cfg.DB.CommentsByIssue(ctx, issue.ID)
	if err != nil {
		return nil, internalAPIError(err)
	}
	if !slices.ContainsFunc(comments, func(c db.Comment) bool { return c.FindingSeverity == db.FindingSeverityBlocker }) {
		return nil, nil
	}
	records, err := findingResolutionRecords(ctx, cfg, issue)
	if err != nil {
		return nil, err
	}
	open := commentref.OpenFindings(records, issue.UID, db.FindingSeverityBlocker)
	if len(open) == 0 {
		return nil, nil
	}
	handles := make(map[string]string, len(records))
	for _, r := range records {
		handles[r.UID] = r.Handle
	}
	refs := make([]string, len(open))
	for i, uid := range open {
		refs[i] = cmp.Or(handles[uid], uid)
	}
	if mode == OpenBlockersBlock {
		return nil, api.NewError(409, "open_blocker_findings",
			fmt.Sprintf("issue has %d open blocker finding(s): %s", len(refs), strings.Join(refs, ", ")),
			"resolve each with a confirm, refute, or supersede reply, or accept its risk, then close again", nil)
	}
	return refs, nil
}
