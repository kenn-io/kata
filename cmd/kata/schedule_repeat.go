package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
)

// repeatAction is what `kata schedule --repeat` did; it is the JSON "action".
type repeatAction string

const (
	repeatStarted repeatAction = "started"
	repeatChanged repeatAction = "changed"
	repeatStopped repeatAction = "stopped"
)

// recurrenceView is a daemon recurrence row as the CLI reads it, and the
// block `kata show --json` adds under "recurrence".
type recurrenceView = recurrenceclient.View

func recurrenceLine(r *recurrenceView, uid, status string, reason *string) string {
	next := r.NextText(uid, status, reason)
	return fmt.Sprintf("repeat: %s, start %s, timezone %s, %s",
		textsafe.Line(r.RRule), textsafe.Line(r.DTStart), textsafe.Line(r.Timezone), next)
}

// setRestoreCommand sets rec's RestoreCommand when the series stopped because
// its latest task, not the shown one, was deleted. It is best effort: if that
// task cannot be read or named, rec stays as it is.
func setRestoreCommand(cmd *cobra.Command, a daemonAPI, api *kataclient.Client, rec *recurrenceView, shown metaIssueWire, requestedPID int64, requestedProject string) {
	if rec == nil || rec.NextOccurrenceKey == nil || rec.LastMaterializedUID == nil || *rec.LastMaterializedUID == shown.UID {
		return
	}
	latest, err := recurrenceclient.ReadIssueState(a.ctx, api.Client, shown.ProjectID, *rec.LastMaterializedUID)
	if err != nil || latest.DeletedAt == nil {
		return
	}
	ref, project, err := issueRefAndProjectForOutput(a, requestedPID, requestedProject,
		issueIdentityForOutput{ProjectID: latest.ProjectID, UID: latest.UID, ShortID: latest.ShortID})
	if err != nil || project == "" {
		return
	}
	commands, err := retryCommandArgs(cmd, "restore", nil, nil, []string{qualifiedIssueRef(ref, project)})
	if err != nil {
		return
	}
	rec.RestoreCommand = commands.POSIX
	if runtime.GOOS == "windows" {
		rec.RestoreCommand = commands.PowerShell
	}
}

type scheduleRepeatResult struct {
	Ref         string       `json:"ref"`
	Action      repeatAction `json:"action"`
	ScheduledOn string       `json:"scheduled_on"`
	// Timezone is the issue's own zone. A change leaves it alone, so on a
	// change it can differ from the recurrence's zone.
	Timezone string `json:"timezone,omitempty"`
	// Recurrence is the rule as it stands after a start or change; absent after a stop.
	Recurrence *recurrenceView `json:"recurrence,omitempty"`
}

// scheduleRepeatOptions carries the flags of `kata schedule` that only apply
// to a recurrence.
type scheduleRepeatOptions struct {
	Rule     string
	Timezone string
	IfMatch  string
}

func scheduleRepeatUsage(message string) error {
	return &cliError{Message: message, Kind: kindUsage, ExitCode: ExitUsage}
}

func errNoActiveRecurrence() error {
	return &cliError{Message: "issue has no active recurrence; nothing was written", Kind: kindNotFound, ExitCode: ExitNotFound}
}

func errRevisionConflict(message string) error {
	return &cliError{HTTPStatus: http.StatusPreconditionFailed, Message: message, Kind: kindConfirm, ExitCode: ExitConfirm}
}

func runScheduleRepeat(cmd *cobra.Command, args []string, opts scheduleRepeatOptions) error {
	stop := opts.Rule == "-"
	switch {
	case stop && len(args) != 1:
		return scheduleRepeatUsage("kata schedule <issue-ref> --repeat - takes no date")
	case stop && opts.Timezone != "":
		return scheduleRepeatUsage("--timezone does not apply when stopping a recurrence")
	case !stop && len(args) != 2:
		return scheduleRepeatUsage("--repeat <rrule> needs the start date: kata schedule <issue-ref> <date> --repeat <rrule>")
	case strings.TrimSpace(opts.Rule) == "":
		return scheduleRepeatUsage("--repeat must not be blank; use --repeat - to stop a recurrence")
	}

	ctx, baseURL, pid, ref, err := resolveIssueRefForWrite(cmd, args[0], false)
	if err != nil {
		return err
	}
	httpClient, err := httpClientFor(ctx, baseURL)
	if err != nil {
		return err
	}
	api, err := kataclient.NewWithHTTPClient(baseURL, httpClient)
	if err != nil {
		return err
	}
	issue, showBody, err := fetchMetaIssue(ctx, httpClient, baseURL, pid, ref.RefForAPI)
	if err != nil {
		return err
	}
	if recurrenceclient.ParentsCronJob(issue.Metadata) {
		return &cliError{
			Message: recurrenceclient.CronParentRefusal,
			Hint:    recurrenceclient.CronParentHint,
			Kind:    kindValidation, ExitCode: ExitValidation,
		}
	}
	// A historical ref resolves an issue that has since moved; every
	// recurrence call belongs to the project the issue is in now, under the
	// short id it has there.
	requestedPID := pid
	pid, ref.RefForAPI = issue.ProjectID, issue.ShortID
	if err := checkIssueIfMatch(opts.IfMatch, issue.Revision); err != nil {
		return err
	}
	guardStart := !stop && strings.TrimSpace(opts.IfMatch) != ""
	actor, _ := resolveActor(ctx, flags.As, nil)

	current, err := recurrenceclient.Active(ctx, api.Client, pid, issue.RecurrenceID)
	if err != nil {
		return recurrenceCLIError(err)
	}
	var terms recurrenceclient.Terms
	if !stop {
		var daemonZone string
		if strings.TrimSpace(opts.Timezone) == "" && current.Zone() == "" && metadataString(issue.Metadata, "timezone") == "" {
			daemonZone, err = recurrenceclient.DaemonZone(ctx, api.Client)
			if err != nil {
				return err
			}
		}
		zone, err := repeatZone(opts.Timezone, current.Zone(), issue.Metadata, daemonZone)
		if err != nil {
			return err
		}
		terms = recurrenceclient.Terms{Rule: opts.Rule, Start: args[1], Zone: zone, Actor: actor}
	}
	action := repeatStarted
	switch {
	case stop:
		if current == nil {
			return errNoActiveRecurrence()
		}
		if err := stopRecurrence(ctx, api, pid, *current, actor); err != nil {
			return err
		}
		action = repeatStopped
	case current != nil:
		if err := changeRecurrence(ctx, api, pid, *current, terms); err != nil {
			return err
		}
		action = repeatChanged
	default:
		// Starting is the one write that changes the issue (its date moves),
		// so the daemon re-checks the revision inside that transaction; an
		// older daemon would ignore the header and could overwrite a
		// competing write. A change uses the recurrence's own guarded PATCH.
		var ifMatch *string
		if guardStart {
			if err := requireDaemonAPIVersion(ctx, httpClient, baseURL, recurrenceclient.APIVersionIfMatch, "--if-match when starting a recurrence"); err != nil {
				return err
			}
			tag := recurrenceclient.ETag(issue.Revision)
			ifMatch = &tag
		}
		tpl, err := recurrenceclient.TemplateFromShow(showBody)
		if err != nil {
			return err
		}
		if err := startRecurrence(ctx, api, pid, ref.RefForAPI, tpl, terms, ifMatch); err != nil {
			return err
		}
	}

	after, _, err := fetchMetaIssue(ctx, httpClient, baseURL, pid, ref.RefForAPI)
	if err != nil {
		return err
	}
	a := daemonAPI{ctx: ctx, baseURL: baseURL, client: httpClient}
	displayRef, err := issueRefForOutput(a, requestedPID, ref.ProjectName,
		issueIdentityForOutput{ProjectID: issue.ProjectID, UID: after.UID, ShortID: after.ShortID})
	if err != nil {
		return err
	}
	result := scheduleRepeatResult{
		Ref:         displayRef,
		Action:      action,
		ScheduledOn: metadataString(after.Metadata, "scheduled_on"),
	}
	result.Timezone = metadataString(after.Metadata, "timezone")
	if !stop {
		result.Recurrence, _ = recurrenceclient.Active(ctx, api.Client, pid, after.RecurrenceID)
		setRestoreCommand(cmd, a, api, result.Recurrence, after, requestedPID, ref.ProjectName)
	}
	return printScheduleRepeat(cmd, result, after)
}

func metadataString(md map[string]jsontext.Value, key string) string {
	var s string
	if raw, ok := md[key]; ok && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// checkIssueIfMatch applies --if-match to the issue revision before anything
// is written, the way the metadata patch behind plain `kata schedule` does.
func checkIssueIfMatch(raw string, revision int64) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	etag, err := normalizeMetaIfMatch(raw)
	if err != nil {
		return err
	}
	if etag != recurrenceclient.ETag(revision) {
		return errRevisionConflict(fmt.Sprintf("revision conflict: issue revision is %d, not %s; nothing was written", revision, strings.Trim(etag, `"`)))
	}
	return nil
}

// repeatZone picks the zone for the recurrence: --timezone, then the zone the
// recurrence already has, then the issue's timezone metadata, then the
// daemon default, the caller's own zone, then UTC.
func repeatZone(flagZone, recurrenceZone string, metadata map[string]jsontext.Value, daemonZone string) (string, error) {
	zone, err := recurrenceclient.ResolveZone(flagZone, recurrenceZone, metadataString(metadata, "timezone"), daemonZone, localTimeZoneName)
	switch {
	case errors.Is(err, recurrenceclient.ErrLocalZone):
		return "", &cliError{Message: `"Local" is not an IANA zone; pass --timezone with a name like Europe/Paris`, Kind: kindValidation, ExitCode: ExitValidation}
	case err != nil:
		return "", &cliError{Message: err.Error() + " with --timezone", Kind: kindValidation, ExitCode: ExitValidation}
	}
	return zone, nil
}

// recurrenceCLIError maps what the shared recurrence calls return to the
// errors the CLI prints for a daemon answer.
func recurrenceCLIError(err error) error {
	if status, ok := errors.AsType[*recurrenceclient.StatusError](err); ok {
		return externalCLIResponseError(status.Status, status.Body, nil)
	}
	return err
}

// recurrenceStatus is the daemon status of err when it is a refusal, else 0.
func recurrenceStatus(err error) int {
	if status, ok := errors.AsType[*recurrenceclient.StatusError](err); ok {
		return status.Status
	}
	return 0
}

func startRecurrence(ctx context.Context, api *kataclient.Client, pid int64, ref string, tpl recurrenceclient.Template, terms recurrenceclient.Terms, ifMatch *string) error {
	err := recurrenceclient.Start(ctx, api.Client, pid, ref, tpl, terms, ifMatch)
	if recurrenceStatus(err) == http.StatusPreconditionFailed {
		return errRevisionConflict("revision conflict: the issue changed since it was read; nothing was written")
	}
	return recurrenceCLIError(err)
}

func changeRecurrence(ctx context.Context, api *kataclient.Client, pid int64, current recurrenceView, terms recurrenceclient.Terms) error {
	_, err := recurrenceclient.Change(ctx, api.Client, pid, current, terms)
	if recurrenceStatus(err) == http.StatusPreconditionFailed {
		return recurrenceConflict(ctx, api, pid, current.UID)
	}
	return recurrenceCLIError(err)
}

func stopRecurrence(ctx context.Context, api *kataclient.Client, pid int64, current recurrenceView, actor string) error {
	err := recurrenceclient.Stop(ctx, api.Client, pid, current, actor)
	switch recurrenceStatus(err) {
	case http.StatusPreconditionFailed:
		return recurrenceConflict(ctx, api, pid, current.UID)
	case http.StatusNotFound:
		return errNoActiveRecurrence()
	}
	return recurrenceCLIError(err)
}

// recurrenceConflict reports a write that lost to a concurrent one, with the
// recurrence as it stands now so the caller can decide again.
func recurrenceConflict(ctx context.Context, api *kataclient.Client, pid int64, uid string) error {
	message := "revision conflict: the recurrence changed since it was read; nothing was written"
	recs, err := recurrenceclient.List(ctx, api.Client, pid)
	if err != nil {
		return errRevisionConflict(message)
	}
	for _, rec := range recs {
		if rec.UID == uid {
			return errRevisionConflict(message + fmt.Sprintf(" (it now repeats %s from %s in %s, rev-%d)",
				textsafe.Line(rec.RRule), textsafe.Line(rec.DTStart), textsafe.Line(rec.Timezone), rec.Revision))
		}
	}
	return errRevisionConflict(message + " (the recurrence was stopped meanwhile)")
}

func printScheduleRepeat(cmd *cobra.Command, r scheduleRepeatResult, issue metaIssueWire) error {
	out := cmd.OutOrStdout()
	switch currentOutputMode() {
	case outputJSON:
		r.Recurrence = recurrenceForJSON(r.Recurrence, issue)
		var buf bytes.Buffer
		if err := emitJSON(&buf, r); err != nil {
			return err
		}
		_, err := fmt.Fprint(out, buf.String())
		return err
	case outputAgent:
		if flags.Quiet {
			return nil
		}
		fields := []agentField{
			agentRowField("ref", r.Ref),
			agentRowField("repeat", string(r.Action)),
			agentRowField("scheduled_on", r.ScheduledOn),
		}
		if r.Timezone != "" {
			fields = append(fields, agentRowField("timezone", r.Timezone))
		}
		if r.Recurrence != nil {
			fields = append(fields,
				agentRowField("rrule", r.Recurrence.RRule),
				agentRowField("start", r.Recurrence.DTStart),
				agentRowField("recurrence_timezone", r.Recurrence.Timezone))
		}
		return writeAgentOKLine(out, "schedule", fields...)
	}
	if flags.Quiet {
		return nil
	}
	if _, err := fmt.Fprintf(out, "%s repeat %s\n", textsafe.Line(r.Ref), r.Action); err != nil {
		return err
	}
	if r.Action == repeatChanged {
		// The change moves the recurrence only; the issue keeps the date and
		// zone it had, so say so rather than print them as if they were new.
		if r.Recurrence != nil {
			if _, err := fmt.Fprintln(out, recurrenceLine(r.Recurrence, issue.UID, issue.Status, issue.ClosedReason)); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(out, "scheduled_on: %s (this issue's date did not move)\n", textsafe.Line(r.ScheduledOn)); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "timezone: %s (this issue's zone did not change)\n", textsafe.Line(r.Timezone))
		return err
	}
	if _, err := fmt.Fprintf(out, "scheduled_on: %s\ntimezone: %s\n", textsafe.Line(r.ScheduledOn), textsafe.Line(r.Timezone)); err != nil {
		return err
	}
	if r.Recurrence == nil {
		return nil
	}
	_, err := fmt.Fprintln(out, recurrenceLine(r.Recurrence, issue.UID, issue.Status, issue.ClosedReason))
	return err
}

// recurrenceForJSON drops the next date when the series stopped, because of the
// issue's close or because the latest task was deleted.
func recurrenceForJSON(rec *recurrenceView, issue metaIssueWire) *recurrenceView {
	if rec == nil || rec.RestoreCommand == "" && !rec.Stopped(issue.UID, issue.Status, issue.ClosedReason) {
		return rec
	}
	stopped := *rec
	stopped.NextOccurrenceKey = nil
	return &stopped
}
