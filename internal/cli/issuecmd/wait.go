package issuecmd

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/internal/wait"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ExitWaitTimeout is the dedicated exit code `kata wait` returns when the
// --timeout deadline elapses before every ref's condition is met. It sits
// just past the shared exit-code block in helpers.go (ExitOK=0 …
// ExitDaemonUnavail=7); 8 is the first unused value. It lives here rather
// than in helpers.go because wait is the only command that produces it and
// the task scope is limited to this file.
const ExitWaitTimeout = 8

// ExitWaitCanceled signals caller cancellation, including SIGINT and SIGTERM.
const ExitWaitCanceled = 130

const (

	// defaultWaitPollInterval keeps the human default gentle; tests pass tiny
	// values via --poll-interval.
	defaultWaitPollInterval = wait.DefaultPollInterval
)

// waitMode is the --until target condition.
type waitMode string

const (
	waitReply      waitMode = "reply"
	waitClosed     waitMode = "closed"
	waitAttention  waitMode = "attention"
	waitNeedsHuman waitMode = "needs-human"
	waitStuck      waitMode = "stuck"
)

// issueState is the minimal issue snapshot the wait condition evaluator reads:
// the lifecycle status and the value of the work.attention metadata key ("" when
// unset). Keeping the evaluator input this small makes evalWait a pure function
// so an event-driven fast path can replace the poll loop later without touching
// the semantics.
type issueState struct {
	status        string
	attention     string
	reply, answer jsontext.Value
}

// parseWaitMode validates the --until value.
func parseWaitMode(s string) (waitMode, error) {
	switch waitMode(s) {
	case waitClosed, waitAttention, waitNeedsHuman, waitStuck, waitReply:
		return waitMode(s), nil
	default:
		return "", &cli.Error{
			Message:  fmt.Sprintf("--until must be one of closed|attention|needs-human|stuck|reply, got %q", s),
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
}

// waitResult is one ref's outcome in the --json payload.
type waitResult struct {
	wait.Change
	Ref          string `json:"ref"`
	Reason       string `json:"reason"`
	Attention    string `json:"attention,omitempty"`
	AttentionMsg string `json:"attention_msg,omitempty"`
	WaitedMs     int64  `json:"waited_ms"`
}

// waitAbandoned is one ref that was dropped from the join because it returned a
// permanent daemon error (e.g. a deleted issue's 404) while --any kept waiting
// on the others. reason is always "error"; error carries the daemon message.
type waitAbandoned struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
	Error  string `json:"error"`
}

// waitJSONOutput is the single object emitted under --json at the end of a wait.
type waitJSONOutput struct {
	Results   []waitResult    `json:"results"`
	TimedOut  bool            `json:"timed_out"`
	Pending   []string        `json:"pending"`
	Abandoned []waitAbandoned `json:"abandoned,omitempty"`
}

// waitTargetState is a ref's position in the per-run lifecycle: pending →
// satisfied or abandoned. With --recheck, satisfied refs return to pending
// at the start of each pass.
type waitTargetState int

const (
	targetPending waitTargetState = iota
	targetSatisfied
	targetAbandoned
)

// waitJoin is the multi-ref join rule. The zero value is joinAll because --all
// is the documented default when neither --any nor --all is passed.
type waitJoin int

const (
	joinAll waitJoin = iota
	joinAny
)

// waitTarget is a ref's mutable per-run state.
type waitTarget struct {
	arg        string // user-supplied ref, used verbatim for display
	pid        int64
	refForAPI  string
	fails      int
	state      waitTargetState
	abandonErr error // the permanent error that moved this ref to targetAbandoned
	result     waitResult
	replyKey   string
	evaluator  wait.Evaluator
}

type waitOptions struct {
	until        string
	timeout      time.Duration
	pollInterval time.Duration
	recheck      bool
	anyMode      bool
	allMode      bool
}

// waitRun is the immutable per-invocation plan: what each ref is waiting for,
// how the refs join, and the single deadline every elapsed check reads.
type waitRun struct {
	recheck  bool
	mode     waitMode
	join     waitJoin
	start    time.Time
	deadline time.Time // zero = wait forever (--timeout 0)
	poll     time.Duration
}

// expired reports whether the wait's own --timeout deadline has passed.
//
// This is deliberately a wall-clock comparison and must never be conflated
// with ctx.Err(): the wait's context is derived from the caller's, so a parent
// context deadline also surfaces as context.DeadlineExceeded here. Attributing
// that to --timeout would report a caller's budget exhaustion as a wait
// timeout (exit 8, timed_out=true) instead of the real error. Callers that
// need both conditions test ctx.Err() and expired() together.
func (r waitRun) expired() bool {
	return !r.deadline.IsZero() && !time.Now().Before(r.deadline)
}

// NewWaitCmd builds the `kata wait` command.
func NewWaitCmd() *cobra.Command {
	var opts waitOptions
	cmd := &cobra.Command{
		Use:   "wait <ref> [<ref>...]",
		Short: "block until issues close or need attention",
		Long: `Block until one or more issues reach a target condition.

wait is a read-only fan-out/join primitive: it polls each ref's state and
returns when the --until condition is met. --until closed (default) waits for
the issue to be closed; --until needs-human / --until stuck wait for the
work.attention metadata key to reach that value; --until attention fires on any
attention level other than "ok". A closed issue also completes the wait in the
attention modes (you cannot wait forever on a finished issue); the reason then
reads "closed" rather than "attention". --until reply waits for your inbox slot
to change after the first successful poll. Existing requests are the baseline.
KATA_INBOX_USER selects an inbox; otherwise your actor and teammate select it.
It also returns when someone answers a request you sent on the issue with
notify --re while another request fills your slot; that request stays.

With multiple refs, --all (default) waits for every ref and --any returns as
soon as the first fires. By default, wait remembers each ref's first match and
does not read that ref again, so an issue that closes and then reopens still
counts as closed. With --recheck, every poll rereads the matched refs, and --all
succeeds only when every ref matches in the same pass. Refs are read one at a
time, so a change after a ref's read is missed, even in the pass that succeeds.

On --timeout expiry the still-pending refs are reported
and the command exits with a dedicated exit code (` + fmt.Sprint(ExitWaitTimeout) + `).
SIGINT (Ctrl-C) and SIGTERM cancel the wait with error kind "canceled"
and exit code ` + fmt.Sprint(ExitWaitCanceled) + `.

The --json output is a single object:

  {
    "results": [
      {"ref": "abc4", "reason": "closed", "waited_ms": 152},
      {"ref": "de5f", "reason": "attention", "attention": "needs-human",
       "attention_msg": "blocked on migration", "waited_ms": 3004}
    ],
    "timed_out": false,
    "pending": [],
    "abandoned": [
      {"ref": "99zz", "reason": "error", "error": "issue not found"}
    ]
  }

reason is "closed", "attention", or "reply"; attention/attention_msg are present only for
attention completions. For reply, from and teammate name the sender, kind marks
a comment reply, and re is the linked comment's UID. automatic identifies notices
(scheduled_on, deadline_on, or unblocked), and cleared is true if your slot
was emptied. --agent prints the
same fields. pending lists refs still unmet on timeout. abandoned
(present only when non-empty) lists refs dropped from an --any join after a
permanent daemon error such as a deleted issue; in --all a permanent error
aborts the whole wait with the daemon's exit code instead.`,
		Example: `  kata wait abc4 d4ex j7m2 --until attention --any --timeout 30m --agent
  kata wait abc4 --until closed --timeout 2h --json
  kata wait abc4 --until reply --timeout 30m --agent`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWait(cmd, args, opts)
		},
	}
	cmd.Flags().StringVar(&opts.until, "until", "closed",
		"condition to wait for: closed|attention|needs-human|stuck|reply")
	opts.pollInterval = defaultWaitPollInterval
	cmd.Flags().Var(cli.DurationFlag{D: &opts.timeout}, "timeout",
		"maximum time to wait (0 = wait forever)")
	cmd.Flags().Var(cli.DurationFlag{D: &opts.pollInterval}, "poll-interval",
		"state poll cadence (must be > 0)")
	cmd.Flags().BoolVar(&opts.recheck, "recheck", false,
		"reread matched refs; with --all, succeed only if all match in the same pass")
	cmd.Flags().BoolVar(&opts.anyMode, "any", false,
		"return as soon as the first ref's condition is met")
	cmd.Flags().BoolVar(&opts.allMode, "all", false,
		"wait for every ref's condition to be met (default)")
	return cmd
}

func runWait(cmd *cobra.Command, args []string, opts waitOptions) error {
	mode, err := parseWaitMode(opts.until)
	if err != nil {
		return err
	}
	if opts.anyMode && opts.allMode {
		return &cli.Error{
			Message:  "--any and --all are mutually exclusive",
			Kind:     cli.KindUsage,
			ExitCode: cli.ExitUsage,
		}
	}
	if opts.pollInterval <= 0 {
		return &cli.Error{
			Message:  "--poll-interval must be greater than 0",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	if opts.timeout < 0 {
		// A negative timeout would otherwise pass the poll loop's
		// `timeout > 0` deadline gate and be silently treated like 0 (wait
		// forever); reject it so a typo like --timeout=-1s fails fast.
		return &cli.Error{
			Message:  "--timeout must not be negative (0 = wait forever)",
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	// --all is the default when neither flag is set, and joinAll is the zero
	// value, so only --any needs an explicit assignment.
	join := joinAll
	if opts.anyMode {
		join = joinAny
	}

	originalCtx := cmd.Context()
	run := waitRun{
		recheck: opts.recheck,
		mode:    mode,
		join:    join,
		start:   time.Now(),
		poll:    opts.pollInterval,
	}
	ctx := originalCtx
	var cancel context.CancelFunc
	if opts.timeout > 0 {
		run.deadline = run.start.Add(opts.timeout)
		ctx, cancel = context.WithDeadline(originalCtx, run.deadline)
		defer cancel()
		// Ref/project resolution reads cmd.Context(), so temporarily install the
		// wait deadline before resolving refs. Restore the original context before
		// returning so tests and future callers do not observe a mutated context.
		cmd.SetContext(ctx)
		defer cmd.SetContext(originalCtx)
	}

	reporter := &waitReporter{hold: run.recheck, mode: cli.CurrentOutputMode(), w: cmd.OutOrStdout()}
	targets := make([]*waitTarget, 0, len(args))
	var baseURL string
	for _, arg := range args {
		c, resolvedURL, pid, ref, rerr := cli.ResolveIssueRefForCommand(cmd, arg)
		if rerr != nil {
			return waitSetupError(ctx, cmd, run, opts.timeout, args, rerr)
		}
		ctx = c //nolint:fatcontext // c derives from cmd.Context(), not from the previous iteration's ctx.
		baseURL = resolvedURL
		targets = append(targets, &waitTarget{arg: arg, pid: pid, refForAPI: ref.RefForAPI})
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}

	if mode == waitReply {
		recipient := os.Getenv("KATA_INBOX_USER")
		if recipient == "" {
			actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
			var instance cli.InstanceStatusForCLI
			if err := cli.GetInstanceStatus(ctx, client, baseURL, &instance); err != nil {
				return waitSetupError(ctx, cmd, run, opts.timeout, pendingRefs(targets), err)
			}
			if cli.Flags.As == "" && instance.Auth.Actor != "" {
				actor = instance.Auth.Actor
			}
			tm, err := cli.ResolveTeammate(cmd)
			if err != nil {
				return err
			}
			// Delivery keys slots by the normalized identity; watch that slot.
			recipient = notification.RecipientOf(notification.Identity{Actor: actor, Teammate: tm})
		}
		recipient, err = cli.NormalizeNotificationRecipient(recipient)
		if err != nil {
			return err
		}
		for _, target := range targets {
			target.replyKey = notification.MetadataKey(recipient)
		}
	}

	// ctx carries both the wait deadline (installed above when --timeout > 0)
	// and the parent's cancellation (Ctrl-C), so every state GET below is
	// bounded by --timeout as a wall-clock cap for the whole command. The old
	// fetchCtx alias was always this same value and is merged away.

	// Initial pass: fail fast only on a permanent (4xx) unresolvable ref
	// (listing which), and complete refs whose condition already holds at
	// start. A transient error (transport failure, daemon 5xx) is NOT a bad
	// ref: leave the ref pending with its fails counter primed so the poll
	// loop's tolerance absorbs a startup blip (e.g. a daemon restarting)
	// instead of misreporting it as an unresolvable not-found.
	var firstFetchErr *cli.Error
	var badMessages []string
	for _, t := range targets {
		st, msg, ferr := waitFetchState(ctx, client, baseURL, t)
		if ferr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return waitCanceledError()
			}
			if classifyFetchErr(ferr) {
				cliErr, _ := errors.AsType[*cli.Error](ferr)
				if firstFetchErr == nil {
					firstFetchErr = cliErr
				}
				if len(targets) > 1 {
					ref := t.arg
					if reporter.mode != cli.OutputJSON {
						ref = cli.AgentValue(ref)
					}
					if project, found := strings.CutPrefix(cliErr.Message, "issue "+t.refForAPI+" not found in project "); found {
						cliErr.Message = "issue " + ref + " not found in project " + project
					} else {
						cliErr.Message = ref + ": " + cliErr.Message
					}
				}
				badMessages = append(badMessages, cliErr.Message)
			} else {
				t.fails = 1
			}
			continue
		}
		if evalTarget(run, t, st, msg) {
			if rerr := reporter.report(t); rerr != nil {
				return rerr
			}
			if join == joinAny {
				// --any is satisfied; stop probing the remaining refs. A later
				// ref whose fetch stalls (no --timeout to bound it) would
				// otherwise hang the whole command despite the join being met.
				break
			}
		}
	}
	// In --any mode, a ref that already satisfied the join during this same
	// pass means the wait has fired: report success and ignore any bad refs
	// rather than failing on them. --all is unaffected (any bad ref still
	// fails fast); in --any, bad refs still fail fast when the join is not
	// yet satisfied.
	if firstFetchErr != nil && (run.join == joinAll || !waitComplete(targets, run.join)) {
		if len(badMessages) == 1 {
			return firstFetchErr
		}
		return &cli.Error{
			Message:  "cannot resolve refs: " + strings.Join(badMessages, ", "),
			Hint:     firstFetchErr.Hint,
			Kind:     cli.KindNotFound,
			ExitCode: cli.ExitNotFound,
		}
	}

	if err := waitPollLoop(ctx, client, baseURL, run, targets, reporter); err != nil {
		return err
	}

	if run.recheck {
		reporter.hold = false
		for _, t := range targets {
			if t.state == targetSatisfied {
				if err := reporter.report(t); err != nil {
					return err
				}
			}
		}
	}
	timedOut := !waitComplete(targets, run.join)

	if reporter.mode == cli.OutputJSON {
		// pending is documented as timeout-only: on a successful join (notably
		// --any, where later refs are intentionally never satisfied) it must be
		// empty so the result does not read as incomplete.
		pending := []string{}
		if timedOut {
			pending = pendingRefs(targets)
		}
		if err := emitWaitJSON(cmd, waitJSONOutput{
			Results:   collectResults(targets),
			TimedOut:  timedOut,
			Pending:   pending,
			Abandoned: collectAbandoned(targets),
		}); err != nil {
			return err
		}
	}

	if timedOut {
		return waitTimeoutError(opts.timeout, pendingRefs(targets))
	}
	return nil
}

func emitWaitJSON(cmd *cobra.Command, out waitJSONOutput) error {
	if cli.CurrentOutputMode() != cli.OutputJSON {
		return nil
	}
	var buf bytes.Buffer
	if err := cli.EmitJSON(&buf, out); err != nil {
		return err
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
	return err
}

func waitTimeoutError(timeout time.Duration, pending []string) *cli.Error {
	msg := fmt.Sprintf("wait timed out after %s", timeout)
	if len(pending) > 0 {
		msg += "; pending: " + strings.Join(pending, ", ")
	}
	return &cli.Error{
		Message:  msg,
		Kind:     cli.KindTimeout,
		ExitCode: ExitWaitTimeout,
	}
}

func waitCanceledError() *cli.Error {
	return &cli.Error{
		Message:  "interrupted by caller",
		Kind:     cli.KindCanceled,
		Code:     string(cli.KindCanceled),
		ExitCode: ExitWaitCanceled,
		Cause:    context.Canceled,
	}
}

// waitSetupError handles caller cancellation and the wait's own
// deadline during setup. A parent deadline leaves the request error intact.
func waitSetupError(
	ctx context.Context,
	cmd *cobra.Command,
	run waitRun,
	timeout time.Duration,
	pending []string,
	requestErr error,
) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return waitCanceledError()
	}
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !run.expired() {
		return requestErr
	}
	if err := emitWaitJSON(cmd, waitJSONOutput{
		Results:  []waitResult{},
		TimedOut: true,
		Pending:  append([]string(nil), pending...),
	}); err != nil {
		return err
	}
	return waitTimeoutError(timeout, pending)
}

// pollStopped reports a wait timeout as (true, nil) so the caller can
// report pending refs. If cancellation won the race, ctx.Err() stays
// Canceled even when the poller resumes after the deadline.
func (r waitRun) pollStopped(ctx context.Context) (bool, error) {
	expired := r.expired()
	err := ctx.Err()
	if errors.Is(err, context.Canceled) {
		return true, waitCanceledError()
	}
	if expired {
		return true, nil
	}
	return err != nil, err
}

// waitPollLoop polls the still-pending targets on run.poll cadence until the
// join condition is met, run's deadline passes, or the context is cancelled.
// It returns an error only for a hard failure (context cancellation or a ref
// that has failed too many consecutive fetches); timeout is signalled to the
// caller via the targets' completion state, not an error here.
//
// ctx carries both cancellation (Ctrl-C) for the inter-poll sleep and the wait
// deadline that bounds each state GET, so a hung request cannot outlast
// --timeout.
func waitPollLoop(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	run waitRun,
	targets []*waitTarget,
	reporter *waitReporter,
) error {
	for !waitComplete(targets, run.join) {
		sleep := run.poll
		if !run.deadline.IsZero() {
			if rem := time.Until(run.deadline); rem < sleep {
				sleep = rem
			}
		}
		if sleep > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(sleep):
			}
		}
		if stopped, err := run.pollStopped(ctx); stopped {
			return err
		}
		if run.recheck {
			// Reset the whole pass before a failed or interrupted read can leave stale matches.
			for _, t := range targets {
				if t.state == targetSatisfied {
					t.state = targetPending
				}
			}
		}
		for _, t := range targets {
			if t.state != targetPending {
				continue
			}
			st, msg, err := waitFetchState(ctx, client, baseURL, t)
			if err != nil {
				// An interrupted fetch does not count toward the retry budget.
				if stopped, stopErr := run.pollStopped(ctx); stopped {
					return stopErr
				}
				if classifyFetchErr(err) {
					// Permanent daemon error (e.g. a deleted issue's 404).
					if run.join == joinAll {
						// --all: one dead ref can never satisfy the join, so
						// abort now preserving the daemon's kind/exit code
						// (a deleted ref surfaces as not-found exit 4).
						return err
					}
					// --any: drop this ref and keep waiting on the rest.
					t.state = targetAbandoned
					t.abandonErr = err
					if rerr := reporter.reportAbandoned(t); rerr != nil {
						return rerr
					}
					if allAbandoned(targets) {
						return firstAbandonErr(targets)
					}
					continue
				}
				t.fails++
				if t.fails >= wait.MaxConsecutiveFailures {
					return &cli.Error{
						Message: fmt.Sprintf("wait: %s: %d consecutive failures fetching issue state: %v",
							t.arg, t.fails, err),
						Kind:     cli.KindInternal,
						ExitCode: cli.ExitInternal,
					}
				}
				continue
			}
			t.fails = 0
			if evalTarget(run, t, st, msg) {
				if rerr := reporter.report(t); rerr != nil {
					return rerr
				}
				if run.join == joinAny {
					return nil
				}
			}
		}
	}
	return nil
}

// evalTarget evaluates st against run.mode for a still-pending target. When the
// condition is newly satisfied it records the result (sanitizing user-visible
// attention text) and returns true.
func evalTarget(run waitRun, t *waitTarget, st issueState, msg string) bool {
	if t.state != targetPending {
		return false
	}

	satisfied, reason, change := t.evaluator.Eval(string(run.mode), st.status, st.attention, t.replyKey, st.reply, st.answer)

	if !satisfied {
		return false
	}
	t.state = targetSatisfied
	t.result = waitResult{
		Ref:      t.arg,
		Reason:   reason,
		WaitedMs: time.Since(run.start).Milliseconds(),
	}
	if change != nil {
		t.result.Change = *change
	}
	if reason == "attention" {
		t.result.Attention = textsafe.Line(st.attention)
		t.result.AttentionMsg = textsafe.Line(msg)
	}
	return true
}

// waitFetchState GETs one issue and reduces it to the evaluator's inputs plus
// the attention message. A 4xx/5xx status becomes a *Error (so a bad ref
// keeps the daemon's exit code); transport errors propagate for retry.
func waitFetchState(ctx context.Context, client *http.Client, baseURL string, t *waitTarget) (issueState, string, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return issueState{}, "", err
	}
	response, callErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: t.pid, Ref: t.refForAPI}})
	if response == nil {
		return issueState{}, "", cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return issueState{}, "", err
	}
	bs := response.Body
	var out cli.MetaShowResponse
	if err := json.Unmarshal(bs, &out); err != nil {
		return issueState{}, "", err
	}
	st := issueState{
		status:    out.Issue.Status,
		attention: decodeJSONString(out.Issue.Metadata[attentionKey]),
		answer:    out.Issue.Metadata[notification.AnswerKey(t.replyKey)],
		reply:     out.Issue.Metadata[t.replyKey],
	}
	return st, cli.DecodeJSONString(out.Issue.Metadata[cli.AttentionMsgKey]), nil
}

// classifyFetchErr reports whether a waitFetchState error is permanent — a
// daemon status error the ref will keep returning — versus transient. A
// permanent error is a *Error from APIErrFromBody carrying a 4xx-derived
// exit code (not-found, validation, conflict, confirm): the ref is gone or
// malformed and retrying cannot help. Everything else is transient and worth
// retrying under the poll loop's consecutive-failure tolerance:
//   - transport failures (no *Error at all — connection refused, timeout,
//     a daemon restart mid-wait),
//   - daemon 5xx, which APIErrFromBody maps to ExitInternal.
//
// The 5xx→transient choice means a momentary daemon internal error is retried
// rather than aborting the whole wait, matching the poll loop's blip
// tolerance; a persistent 5xx still surfaces once the retry budget is spent.
func classifyFetchErr(err error) (permanent bool) {
	if ce, ok := errors.AsType[*cli.Error](err); ok {
		return ce.ExitCode != cli.ExitInternal
	}
	return false
}

// waitComplete reports whether the join condition is met: every target for
// --all, at least one for --any.
func waitComplete(targets []*waitTarget, join waitJoin) bool {
	satisfied := 0
	for _, t := range targets {
		if t.state == targetSatisfied {
			satisfied++
		}
	}
	if join == joinAny {
		return satisfied > 0
	}
	return satisfied == len(targets)
}

func collectResults(targets []*waitTarget) []waitResult {
	out := make([]waitResult, 0, len(targets))
	for _, t := range targets {
		if t.state == targetSatisfied {
			out = append(out, t.result)
		}
	}
	return out
}

func pendingRefs(targets []*waitTarget) []string {
	out := make([]string, 0)
	for _, t := range targets {
		if t.state == targetPending {
			out = append(out, t.arg)
		}
	}
	return out
}

// collectAbandoned returns the abandoned refs for the --json payload.
func collectAbandoned(targets []*waitTarget) []waitAbandoned {
	var out []waitAbandoned
	for _, t := range targets {
		if t.state != targetAbandoned {
			continue
		}
		msg := ""
		if t.abandonErr != nil {
			msg = t.abandonErr.Error()
		}
		out = append(out, waitAbandoned{
			Ref:    t.arg,
			Reason: "error",
			Error:  textsafe.Line(msg),
		})
	}
	return out
}

// allAbandoned reports whether every target was abandoned (none satisfied the
// join, none still pending). In --any this means the wait can never fire, so
// the caller surfaces the first permanent error rather than spinning.
func allAbandoned(targets []*waitTarget) bool {
	for _, t := range targets {
		if t.state != targetAbandoned {
			return false
		}
	}
	return true
}

// firstAbandonErr returns the first abandoned target's permanent error,
// preserving its daemon-derived kind/exit code.
func firstAbandonErr(targets []*waitTarget) error {
	for _, t := range targets {
		if t.state == targetAbandoned && t.abandonErr != nil {
			return t.abandonErr
		}
	}
	return nil
}

// waitReporter streams per-ref completion lines for the human and agent output
// modes. The JSON mode collects a single object at the end instead, so report
// is a no-op there.
type waitReporter struct {
	hold bool
	mode cli.OutputMode
	w    io.Writer
}

func (r *waitReporter) report(t *waitTarget) error {
	if r.hold {
		return nil
	}
	switch r.mode {
	case cli.OutputJSON:
		return nil
	case cli.OutputAgent:
		return r.reportAgent(t)
	default:
		return r.reportHuman(t)
	}
}

// reportAbandoned streams the one-line notice that a ref was dropped from an
// --any join after a permanent daemon error. JSON mode collects abandoned refs
// into the final object instead, so it is a no-op there.
func (r *waitReporter) reportAbandoned(t *waitTarget) error {
	msg := ""
	if t.abandonErr != nil {
		msg = t.abandonErr.Error()
	}
	switch r.mode {
	case cli.OutputJSON:
		return nil
	case cli.OutputAgent:
		// An abandoned ref is not a command failure: in --any the wait can
		// still succeed on another ref. The agent contract reserves ERR (on
		// stderr, nonzero exit) for final command failure, so stream this as a
		// non-error OK row keyed by reason=abandoned. A genuine all-abandoned
		// failure is surfaced separately by the top-level error handler.
		var b strings.Builder
		fmt.Fprintf(&b, "OK wait %s reason=abandoned", cli.AgentValue(t.arg))
		if msg != "" {
			fmt.Fprintf(&b, " message=%s", cli.AgentValue(msg))
		}
		_, err := fmt.Fprintln(r.w, b.String())
		return err
	default:
		_, err := fmt.Fprintf(r.w, "%s error: %s\n", textsafe.Line(t.arg), textsafe.Line(msg))
		return err
	}
}

func (r *waitReporter) reportHuman(t *waitTarget) error {
	ref := textsafe.Line(t.arg)
	if t.result.Reason == "closed" {
		_, err := fmt.Fprintf(r.w, "%s closed\n", ref)
		return err
	}
	if t.result.Reason == "reply" {
		line := ref + " reply"
		if t.result.Re != "" {
			line += " " + textsafe.Line(t.result.Re)
		}
		_, err := fmt.Fprintln(r.w, line)
		return err
	}
	line := fmt.Sprintf("%s attention: %s", ref, t.result.Attention)
	if t.result.AttentionMsg != "" {
		line += " — " + t.result.AttentionMsg
	}
	_, err := fmt.Fprintln(r.w, line)
	return err
}

func (r *waitReporter) reportAgent(t *waitTarget) error {
	var b strings.Builder
	fmt.Fprintf(&b, "OK wait %s reason=%s", agentValue(t.arg), t.result.Reason)
	if t.result.Cleared {
		b.WriteString(" cleared=true")
	}
	for _, field := range []struct{ name, value string }{{"from", t.result.From}, {"automatic", t.result.Automatic}, {"teammate", t.result.Teammate}, {"kind", t.result.Kind}, {"re", t.result.Re}} {
		if field.value != "" {
			fmt.Fprintf(&b, " %s=%s", field.name, agentValue(textsafe.Line(field.value)))
		}
	}
	if t.result.Attention != "" {
		fmt.Fprintf(&b, " attention=%s", cli.AgentValue(t.result.Attention))
	}
	if t.result.AttentionMsg != "" {
		fmt.Fprintf(&b, " message=%s", cli.AgentValue(t.result.AttentionMsg))
	}
	_, err := fmt.Fprintln(r.w, b.String())
	return err
}
