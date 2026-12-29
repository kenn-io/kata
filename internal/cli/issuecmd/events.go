package issuecmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/authorname"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// NewEventsCmd builds the `kata events` command.
func NewEventsCmd() *cobra.Command {
	var (
		tail             bool
		exitOnStdinClose bool
		projectIDArg     int64
		allProjects      bool
		afterID          int64
		lastEventID      int64
		limit            int
		filter           db.EventTypeFilter
	)
	cmd := &cobra.Command{
		Use:   "events",
		Short: "list or stream events",
		Args:  cobra.NoArgs,
		Long: `kata events lists recent events. With --tail, it streams them live over SSE.
Repeat --type or --exclude-type for each prefix.

Without --tail, prints up to --limit events ordered by id ASC and exits.
When --after predates a purge or scope reset, or sits past the daemon's
current head, one-shot mode sets reset_required and returns no events;
reload current state, then resume with --after <reset_after_id>.
With --tail, opens an SSE connection and emits one NDJSON envelope per
line. The stream reconnects with exponential backoff on disconnect and
runs until SIGINT/SIGTERM. With --exit-on-stdin-close, it also exits
successfully when the parent closes its pipe to stdin.`,
		Example: `  kata events --after 0 --limit 100 --agent
  kata events --tail --exclude-type cron.run. --agent`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !filter.Valid() {
				return &cli.Error{Message: "--type and --exclude-type require nonempty text prefixes", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if allProjects && strings.TrimSpace(cli.Flags.Workspace) != "" {
				return &cli.Error{Message: "--all and --workspace are mutually exclusive", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if allProjects && projectIDArg != 0 {
				return &cli.Error{Message: "--all and --project-id are mutually exclusive", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if strings.TrimSpace(cli.Flags.Project) != "" && (allProjects || projectIDArg != 0) {
				return &cli.Error{Message: "--project cannot be combined with --all or --project-id", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if tail {
				// One-shot-only flags must reject under --tail so users
				// don't think `--tail --limit 1` will stream just one
				// event (it streams indefinitely; --limit is poll-only).
				// hammer-test finding #6.
				if cmd.Flags().Changed("limit") {
					return &cli.Error{Message: "--limit applies only to one-shot mode (drop --tail to use it)", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
				}
				if cmd.Flags().Changed("after") {
					return &cli.Error{Message: "--after applies only to one-shot mode (use --last-event-id with --tail)", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
				}
				if lastEventID < 0 {
					return &cli.Error{Message: "--last-event-id must be a non-negative integer", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
				}
				return runEventsTail(cmd, eventsTailOptions{
					ExitOnStdinClose: exitOnStdinClose,
					ProjectIDArg:     projectIDArg,
					AllProjects:      allProjects,
					LastEventID:      lastEventID,
					TypeFilter:       filter,
				})
			}
			if exitOnStdinClose {
				return &cli.Error{Message: "--exit-on-stdin-close requires --tail", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if cmd.Flags().Changed("last-event-id") {
				return &cli.Error{Message: "--last-event-id applies only to --tail mode (use --after for one-shot)", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if afterID < 0 {
				return &cli.Error{Message: "--after must be a non-negative integer", Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
			}
			if limit <= 0 {
				return &cli.Error{Message: "--limit must be a positive integer", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			return runEventsPoll(cmd, eventsPollOptions{
				ProjectIDArg: projectIDArg,
				AllProjects:  allProjects,
				AfterID:      afterID,
				Limit:        limit,
				TypeFilter:   filter,
			})
		},
	}
	cmd.Flags().StringArrayVar(&filter.Prefixes, "type", nil, "include event types with this case-sensitive prefix (repeatable)")
	cmd.Flags().StringArrayVar(&filter.ExcludePrefixes, "exclude-type", nil, "exclude event types with this case-sensitive prefix (repeatable, overrides --type)")
	cmd.Flags().BoolVar(&tail, "tail", false, "stream events live over SSE")
	cmd.Flags().BoolVar(&exitOnStdinClose, "exit-on-stdin-close", false, "stop when stdin closes (--tail only)")
	cmd.Flags().Int64Var(&projectIDArg, "project-id", 0, "scope to a specific project id")
	cmd.Flags().BoolVar(&allProjects, "all", false, "use the cross-project endpoint")
	cmd.Flags().Int64Var(&afterID, "after", 0, "polling cursor (one-shot mode)")
	cmd.Flags().Int64Var(&lastEventID, "last-event-id", 0, "resume cursor (--tail mode)")
	cmd.Flags().IntVar(&limit, "limit", 100, "max rows in one-shot mode")
	return cmd
}

type eventsPollOptions struct {
	TypeFilter   db.EventTypeFilter
	ProjectIDArg int64
	AllProjects  bool
	AfterID      int64
	Limit        int
}

func runEventsPoll(cmd *cobra.Command, opts eventsPollOptions) error {
	ctx := cmd.Context()
	ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
	if err != nil {
		return err
	}
	client, err := cli.HTTPClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	if opts.TypeFilter.Active() {
		if err := cli.RequireDaemonAPIVersion(ctx, client, baseURL, cli.APIVersionEventTypeFilter, "event type filtering"); err != nil {
			return err
		}
	}
	bs, err := pollEvents(ctx, client, baseURL, opts)
	if err != nil {
		return err
	}
	mode := cli.CurrentOutputMode()
	if mode == cli.OutputJSON {
		var meta struct {
			ResetRequired bool  `json:"reset_required"`
			ResetAfterID  int64 `json:"reset_after_id"`
		}
		if err := json.Unmarshal(bs, &meta); err != nil {
			return err
		}
		if meta.ResetRequired {
			next, err := eventsResumeCommand(cmd, meta.ResetAfterID)
			if err != nil {
				return err
			}
			bs, err = cli.ReportHint(cmd, bs, eventsResetHint(next))
			if err != nil {
				return err
			}
		}
		var buf bytes.Buffer
		if err := cli.EmitJSON(&buf, jsontext.Value(bs)); err != nil {
			return err
		}
		_, err := fmt.Fprint(cmd.OutOrStdout(), buf.String())
		return err
	}
	if mode == cli.OutputAgent {
		return printEventsAgent(cmd, bs)
	}
	return printEventsHuman(cmd, bs, opts)
}

func pollEvents(ctx context.Context, client *http.Client, baseURL string, opts eventsPollOptions) ([]byte, error) {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return nil, err
	}
	if opts.AllProjects {
		response, callErr := apiClient.PollEventsWithResponse(ctx, &generated.PollEventsRequestOptions{
			Query: &generated.PollEventsQuery{
				AfterID: &opts.AfterID, Limit: new(int64(opts.Limit)),
				Type: opts.TypeFilter.Prefixes, ExcludeType: opts.TypeFilter.ExcludePrefixes,
			},
		})
		if response == nil {
			return nil, cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return nil, err
		}
		return response.Body, nil
	}
	pid := opts.ProjectIDArg
	if pid == 0 {
		start, err := cli.ResolveStartPath(cli.Flags.Workspace)
		if err != nil {
			return nil, err
		}
		pid, err = cli.ResolveProjectID(ctx, baseURL, start)
		if err != nil {
			return nil, err
		}
	}
	response, callErr := apiClient.PollProjectEventsWithResponse(ctx, &generated.PollProjectEventsRequestOptions{
		PathParams: &generated.PollProjectEventsPath{ProjectID: pid},
		Query: &generated.PollProjectEventsQuery{
			AfterID: &opts.AfterID, Limit: new(int64(opts.Limit)),
			Type: opts.TypeFilter.Prefixes, ExcludeType: opts.TypeFilter.ExcludePrefixes,
		},
	})
	if response == nil {
		return nil, cli.ExternalCLITransportError(response, callErr)
	}
	if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return nil, err
	}
	return response.Body, nil
}

func eventsResumeCommand(cmd *cobra.Command, afterID int64) (string, error) {
	commands, err := cli.RetryCommand(cmd, "events", []string{"--after", strconv.FormatInt(afterID, 10)}, []string{"all", "project-id", "limit", "type", "exclude-type"})
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		return commands.PowerShell, nil
	}
	return commands.POSIX, nil
}

func eventsResetMessage(next string) string {
	return "reload current state, then resume with " + next
}

func eventsResetHint(next string) cli.Hint {
	return cli.Hint{
		Code:    "reset_required",
		Message: eventsResetMessage(next),
		Next:    next,
	}
}

func printEventsHuman(cmd *cobra.Command, bs []byte, opts eventsPollOptions) error {
	var b struct {
		ResetRequired bool  `json:"reset_required"`
		ResetAfterID  int64 `json:"reset_after_id"`
		Events        []struct {
			EventID            int64   `json:"event_id"`
			Type               string  `json:"type"`
			ProjectID          int64   `json:"project_id"`
			IssueShortID       *string `json:"issue_short_id"`
			Actor              string  `json:"actor"`
			AttributedTeammate string  `json:"attributed_teammate,omitempty"`
			CreatedAt          string  `json:"created_at"`
		} `json:"events"`
		NextAfterID int64 `json:"next_after_id"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	if b.ResetRequired {
		next, err := eventsResumeCommand(cmd, b.ResetAfterID)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "reset_required: %s\n", eventsResetMessage(next))
		return err
	}
	lastDisplayed := opts.AfterID
	for _, e := range b.Events {
		issueStr := "-"
		if e.IssueShortID != nil && *e.IssueShortID != "" {
			issueStr = *e.IssueShortID
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(),
			"%-6d  %-22s  proj=%-3d  %-8s  by %s  %s\n",
			e.EventID, textsafe.Line(e.Type), e.ProjectID, textsafe.Line(issueStr),
			textsafe.Line(commentAttribution(e.Actor, db.LegacyDisplayContribution(e.AttributedTeammate))), e.CreatedAt); err != nil {
			return err
		}
		lastDisplayed = e.EventID
	}
	if opts.TypeFilter.Active() && b.NextAfterID > lastDisplayed {
		next, err := eventsResumeCommand(cmd, b.NextAfterID)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "resume with", next)
		return err
	}
	return nil
}

func printEventsAgent(cmd *cobra.Command, bs []byte) error {
	var b struct {
		ResetRequired bool  `json:"reset_required"`
		ResetAfterID  int64 `json:"reset_after_id"`
		Events        []struct {
			EventID            int64   `json:"event_id"`
			Type               string  `json:"type"`
			ProjectName        string  `json:"project_name"`
			IssueShortID       *string `json:"issue_short_id"`
			Actor              string  `json:"actor"`
			AttributedTeammate string  `json:"attributed_teammate,omitempty"`
		} `json:"events"`
		NextAfterID int64 `json:"next_after_id"`
	}
	if err := json.Unmarshal(bs, &b); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if b.ResetRequired {
		next, err := eventsResumeCommand(cmd, b.ResetAfterID)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "OK events reset_required=true reset_after_id=%d next=%s\n", b.ResetAfterID, cli.AgentValue(next))
		return err
	}
	if _, err := fmt.Fprintf(out, "OK events count=%d next_after_id=%d\n", len(b.Events), b.NextAfterID); err != nil {
		return err
	}
	for _, e := range b.Events {
		id := fmt.Sprint(e.EventID)
		project := e.ProjectName
		if err := cli.WriteAgentKVRow(out,
			cli.AgentRowField("id", id),
			cli.AgentRowField("type", e.Type),
			cli.AgentOptionalRowField("project", &project),
			cli.AgentOptionalRowField("issue", e.IssueShortID),
			cli.AgentRowField("actor", authorname.Display(e.Actor)),
			cli.AgentOptionalRowField("attributed_teammate", new(db.LegacyDisplayContribution(e.AttributedTeammate))),
		); err != nil {
			return err
		}
	}
	return nil
}

type eventsTailOptions struct {
	ExitOnStdinClose bool
	TypeFilter       db.EventTypeFilter
	ProjectIDArg     int64
	AllProjects      bool
	LastEventID      int64
}

const (
	tailBackoffStart = 1 * time.Second
	tailBackoffMax   = 30 * time.Second
)

// streamResult is the typed return shape from streamOnce. Exactly one of
// {Reset, Progress} is set on a successful return.
type streamResult struct {
	Reset    *streamResetSignal
	Progress streamProgress
}

type streamResetSignal struct{ newCursor int64 }
type streamProgress struct{ lastID int64 }

// resetEnvelope is the NDJSON shape emitted on sync.reset_required so
// downstream tooling can match on `reset_required:true`.
type resetEnvelope struct {
	ResetRequired bool  `json:"reset_required"`
	ResetAfterID  int64 `json:"reset_after_id"`
}

// errTerminalHTTP wraps a server-validated rejection (HTTP 4xx) so the tail
// reconnect loop bails out instead of spinning. See spec §7.2 retryable-vs-
// terminal classification.
var errTerminalHTTP = errors.New("terminal HTTP status")

func runEventsTail(cmd *cobra.Command, opts eventsTailOptions) error {
	ctx := cmd.Context()
	if !opts.ExitOnStdinClose {
		return tailEventsUntilCanceled(ctx, cmd.OutOrStdout(), opts)
	}

	// Watch the parent's pipe during daemon setup as well as streaming.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	in := cmd.InOrStdin()
	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, in)
		close(stdinClosed)
		cancel()
	}()
	err := tailEventsUntilCanceled(ctx, cmd.OutOrStdout(), opts)
	if err == nil {
		return nil
	}
	// Startup can fail before the first read, or a signal can cancel ctx
	// first. Give the reader a short chance to report an already closed pipe.
	select {
	case <-stdinClosed:
		return nil
	case <-time.After(10 * time.Millisecond):
		return err
	}
}

func tailEventsUntilCanceled(ctx context.Context, out io.Writer, opts eventsTailOptions) error {
	ctx, baseURL, err := cli.EnsureDaemonContext(ctx)
	if err != nil {
		return err
	}
	// SSE bodies are long-lived; HTTPClientFor's 5s overall timeout would
	// terminate a healthy stream on every quiet period. Use a streaming
	// client and rely on ctx cancellation.
	client, err := cli.StreamingClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	if opts.TypeFilter.Active() {
		versionClient, err := cli.HTTPClientFor(ctx, baseURL)
		if err != nil {
			return err
		}
		if err := cli.RequireDaemonAPIVersion(ctx, versionClient, baseURL, cli.APIVersionEventTypeFilter, "event type filtering"); err != nil {
			return err
		}
	}
	query, err := tailQuery(ctx, baseURL, opts)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	mode := cli.CurrentOutputMode()
	cursor := opts.LastEventID
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = tailBackoffStart
	bo.MaxInterval = tailBackoffMax
	bo.Multiplier = 2
	var streamErr error
	_, err = backoff.Retry(ctx, func() (struct{}, error) {
		if ctx.Err() != nil {
			return struct{}{}, nil
		}
		res, sErr := streamOnce(ctx, apiClient, query, cursor, out, mode)
		streamErr = sErr
		if busy, ok := errors.AsType[*cli.BusyStreamError](sErr); ok {
			return struct{}{}, backoff.RetryAfter(busy.RetryAfter, sErr)
		}
		if errors.Is(sErr, errTerminalHTTP) {
			return struct{}{}, backoff.Permanent(sErr)
		}
		if res.Reset != nil {
			cursor = res.Reset.newCursor
			bo.Reset()
			return struct{}{}, backoff.RetryAfter(0, io.EOF)
		}
		if res.Progress.lastID > cursor {
			cursor = res.Progress.lastID
			bo.Reset()
		}
		// A clean stream EOF still needs a reconnect.
		if sErr == nil {
			sErr = io.EOF
		}
		return struct{}{}, sErr
	}, backoff.WithBackOff(bo), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(_ error, delay time.Duration) {
			if streamErr != nil && !cli.Flags.Quiet {
				fmt.Fprintln(os.Stderr, "kata: stream error:", textsafe.Line(streamErr.Error()), "(reconnecting in", delay.Round(time.Second), ")")
			}
		}))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return retryErr.LastErr
		}
	}
	return nil
}

// frameState accumulates the lines of a single SSE frame and drains them
// into NDJSON output when the frame terminator (blank line) arrives.
type frameState struct {
	id    string
	event string
	data  string
}

func (f *frameState) reset() { f.id, f.event, f.data = "", "", "" }
func (f *frameState) empty() bool {
	return f.id == "" && f.event == "" && f.data == ""
}

// flush writes the frame to out and returns the typed result. Callers
// must call reset() afterward (deferred by the caller, not here, so the
// return path is single-purpose). JSON/human tail output stays NDJSON;
// agent tail output uses compact one-line records.
func (f *frameState) flush(out io.Writer, mode cli.OutputMode) (streamResult, error) {
	if f.event == "sync.reset_required" {
		var r struct {
			ResetAfterID int64 `json:"reset_after_id"`
		}
		if err := json.Unmarshal([]byte(f.data), &r); err != nil {
			return streamResult{}, fmt.Errorf("parse reset frame: %w", err)
		}
		if mode == cli.OutputAgent {
			if _, err := fmt.Fprintf(out, "OK events reset_required=true reset_after_id=%d\n", r.ResetAfterID); err != nil {
				return streamResult{}, err
			}
		} else {
			env := resetEnvelope{ResetRequired: true, ResetAfterID: r.ResetAfterID}
			body, err := json.Marshal(env)
			if err != nil {
				return streamResult{}, fmt.Errorf("encode reset envelope: %w", err)
			}
			if _, err := fmt.Fprintln(out, string(body)); err != nil {
				return streamResult{}, err
			}
		}
		return streamResult{Reset: &streamResetSignal{newCursor: r.ResetAfterID}}, nil
	}
	if mode == cli.OutputAgent {
		return f.flushAgentEvent(out)
	}
	if _, err := fmt.Fprintln(out, cli.JSONForDisplay(out, mode, f.data)); err != nil {
		return streamResult{}, err
	}
	n, _ := strconv.ParseInt(f.id, 10, 64)
	return streamResult{Progress: streamProgress{lastID: n}}, nil
}

func (f *frameState) flushAgentEvent(out io.Writer) (streamResult, error) {
	var e struct {
		EventID            int64   `json:"event_id"`
		Type               string  `json:"type"`
		ProjectName        string  `json:"project_name"`
		IssueShortID       *string `json:"issue_short_id"`
		Actor              string  `json:"actor"`
		AttributedTeammate string  `json:"attributed_teammate,omitempty"`
	}
	if err := json.Unmarshal([]byte(f.data), &e); err != nil {
		return streamResult{}, fmt.Errorf("parse event frame: %w", err)
	}
	id := e.EventID
	if id == 0 {
		id, _ = strconv.ParseInt(f.id, 10, 64)
	}
	progressID, _ := strconv.ParseInt(f.id, 10, 64)
	if _, err := fmt.Fprintf(out, "OK event id=%d type=%s", id, cli.AgentValue(e.Type)); err != nil {
		return streamResult{}, err
	}
	if e.IssueShortID != nil && *e.IssueShortID != "" {
		if _, err := fmt.Fprintf(out, " issue=%s", cli.AgentValue(*e.IssueShortID)); err != nil {
			return streamResult{}, err
		}
	}
	if e.ProjectName != "" {
		if _, err := fmt.Fprintf(out, " project=%s", cli.AgentValue(e.ProjectName)); err != nil {
			return streamResult{}, err
		}
	}
	if e.Actor != "" {
		if _, err := fmt.Fprintf(out, " actor=%s", cli.AgentValue(authorname.Display(e.Actor))); err != nil {
			return streamResult{}, err
		}
	}
	if contribution := db.LegacyDisplayContribution(e.AttributedTeammate); contribution != "" {
		if _, err := fmt.Fprintf(out, " attributed_teammate=%s", cli.AgentValue(contribution)); err != nil {
			return streamResult{}, err
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return streamResult{}, err
	}
	return streamResult{Progress: streamProgress{lastID: progressID}}, nil
}

// sseIdleTimeout ends a tail stream that has sent nothing, not even a
// heartbeat comment, for this long. The daemon sends a heartbeat every 25 s,
// so two must go missing before the reconnect loop opens a new stream. Without
// it, a stream through a peer that went offline waits for TCP to give up.
const sseIdleTimeout = 60 * time.Second

var errStreamIdle = errors.New("event stream sent no data or heartbeat")

// idleReader pushes the idle deadline back whenever the stream delivers data.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
}

func (r idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(sseIdleTimeout)
	}
	return n, err
}

func streamOnce(ctx context.Context, client *kataclient.Client, query *generated.StreamEventsQuery, cursor int64, out io.Writer, mode cli.OutputMode) (streamResult, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(sseIdleTimeout, func() { cancel(errStreamIdle) })
	defer idle.Stop()
	options := &generated.StreamEventsRequestOptions{Query: query}
	resp, err := client.StreamEventsRaw(ctx, options, func(_ context.Context, req *http.Request) error {
		if cursor > 0 {
			req.Header.Set("Last-Event-ID", strconv.FormatInt(cursor, 10))
		}
		return nil
	})
	if err != nil {
		var status interface{ StatusCode() int }
		if errors.As(err, &status) && status.StatusCode() >= 400 && status.StatusCode() < 500 {
			return streamResult{Progress: streamProgress{lastID: cursor}}, fmt.Errorf("%w: %w", errTerminalHTTP, err)
		}
		return streamResult{Progress: streamProgress{lastID: cursor}}, err
	}
	defer func() { _ = resp.Body.Close() }()
	res, err := parseSSEStream(bufio.NewReader(idleReader{r: resp.Body, timer: idle}), cursor, out, mode)
	if err != nil && errors.Is(context.Cause(ctx), errStreamIdle) {
		err = errStreamIdle
	}
	return res, err
}

// parseSSEStream pulls SSE frames off rd until EOF or a reset frame and
// emits each event in the caller-selected output mode.
func parseSSEStream(rd *bufio.Reader, cursor int64, out io.Writer, mode cli.OutputMode) (streamResult, error) {
	var f frameState
	progress := streamProgress{lastID: cursor}
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return streamResult{Progress: progress}, nil
			}
			return streamResult{Progress: progress}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if f.empty() {
				continue
			}
			res, ferr := f.flush(out, mode)
			f.reset()
			if ferr != nil {
				return streamResult{Progress: progress}, ferr
			}
			if res.Reset != nil {
				return res, nil
			}
			if res.Progress.lastID > 0 {
				progress = res.Progress
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, ":"):
			// comment / heartbeat — ignore
		case strings.HasPrefix(line, "id: "):
			f.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			f.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			f.data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func tailQuery(ctx context.Context, baseURL string, opts eventsTailOptions) (*generated.StreamEventsQuery, error) {
	query := &generated.StreamEventsQuery{Type: opts.TypeFilter.Prefixes, ExcludeType: opts.TypeFilter.ExcludePrefixes}
	if opts.AllProjects {
		return query, nil
	}
	pid := opts.ProjectIDArg
	if pid == 0 {
		start, err := cli.ResolveStartPath(cli.Flags.Workspace)
		if err != nil {
			return nil, err
		}
		pid, err = cli.ResolveProjectID(ctx, baseURL, start)
		if err != nil {
			return nil, err
		}
	}
	query.ProjectID = &pid
	return query, nil
}
