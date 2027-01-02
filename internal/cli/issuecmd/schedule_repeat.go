package issuecmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/metadata/metadataclient"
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
func setRestoreCommand(cmd *cobra.Command, a cli.DaemonAPI, api *kataclient.Client, rec *recurrenceView, shown metadataclient.MetaIssueWire, requestedPID int64, requestedProject string) {
	if rec == nil || rec.NextOccurrenceKey == nil || rec.LastMaterializedUID == nil || *rec.LastMaterializedUID == shown.UID {
		return
	}
	latest, err := recurrenceclient.ReadIssueState(a.Ctx, api.Client, shown.ProjectID, *rec.LastMaterializedUID)
	if err != nil || latest.DeletedAt == nil {
		return
	}
	ref, project, err := cli.IssueRefAndProjectForOutput(a, requestedPID, requestedProject,
		cli.IssueIdentityForOutput{ProjectID: latest.ProjectID, UID: latest.UID, ShortID: latest.ShortID})
	if err != nil || project == "" {
		return
	}
	commands, err := cli.RetryCommandArgs(cmd, "restore", nil, nil, []string{cli.QualifiedIssueRef(ref, project)})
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
	return &cli.Error{Message: message, Kind: cli.KindUsage, ExitCode: cli.ExitUsage}
}

func errNoActiveRecurrence() error {
	return &cli.Error{Message: "issue has no active recurrence; nothing was written", Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound}
}

func errRevisionConflict(message string) error {
	return &cli.Error{Code: "revision_conflict", HTTPStatus: http.StatusPreconditionFailed, Message: message, Kind: cli.KindConfirm, ExitCode: cli.ExitConfirm}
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

	ctx, baseURL, pid, ref, err := cli.ResolveIssueRefForWrite(cmd, args[0], false)
	if err != nil {
		return err
	}
	httpClient, err := cli.HTTPClientFor(ctx, baseURL)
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
		return &cli.Error{
			Message: recurrenceclient.CronParentRefusal,
			Hint:    recurrenceclient.CronParentHint,
			Kind:    cli.KindValidation, ExitCode: cli.ExitValidation,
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
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)

	current, err := recurrenceclient.Active(ctx, api.Client, pid, issue.RecurrenceID)
	if err != nil {
		return cli.RecurrenceCLIError(err)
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
			if err := cli.RequireDaemonAPIVersion(ctx, httpClient, baseURL, recurrenceclient.APIVersionIfMatch, "--if-match when starting a recurrence"); err != nil {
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
	a := cli.DaemonAPI{Ctx: ctx, BaseURL: baseURL, Client: httpClient}
	displayRef, err := cli.IssueRefForOutput(a, requestedPID, ref.ProjectName,
		cli.IssueIdentityForOutput{ProjectID: issue.ProjectID, UID: after.UID, ShortID: after.ShortID})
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
	etag, err := cli.NormalizeMetaIfMatch(raw)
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
	zone, err := recurrenceclient.ResolveZone(flagZone, recurrenceZone, metadataString(metadata, "timezone"), daemonZone, cli.LocalTimeZoneName)
	switch {
	case errors.Is(err, recurrenceclient.ErrLocalZone):
		return "", &cli.Error{Message: `"Local" is not an IANA zone; pass --timezone with a name like Europe/Paris`, Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	case err != nil:
		return "", &cli.Error{Message: err.Error() + " with --timezone", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	return zone, nil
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
	return cli.RecurrenceCLIError(err)
}

func changeRecurrence(ctx context.Context, api *kataclient.Client, pid int64, current recurrenceView, terms recurrenceclient.Terms) error {
	_, err := recurrenceclient.Change(ctx, api.Client, pid, current, terms)
	if recurrenceStatus(err) == http.StatusPreconditionFailed {
		return recurrenceConflict(ctx, api, pid, current.UID)
	}
	return cli.RecurrenceCLIError(err)
}

func stopRecurrence(ctx context.Context, api *kataclient.Client, pid int64, current recurrenceView, actor string) error {
	err := recurrenceclient.Stop(ctx, api.Client, pid, current, actor)
	switch recurrenceStatus(err) {
	case http.StatusPreconditionFailed:
		return recurrenceConflict(ctx, api, pid, current.UID)
	case http.StatusNotFound:
		return errNoActiveRecurrence()
	}
	return cli.RecurrenceCLIError(err)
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

func printScheduleRepeat(cmd *cobra.Command, r scheduleRepeatResult, issue metadataclient.MetaIssueWire) error {
	mode := cli.CurrentOutputMode()
	var body []byte
	var err error
	if mode == cli.OutputJSON {
		jsonResult := r
		jsonResult.Recurrence = recurrenceForJSON(r.Recurrence, issue)
		body, err = json.Marshal(jsonResult)
		if err != nil {
			return err
		}
	}
	if r.Action == repeatStarted {
		body, err = scheduleSomedayHint(cmd, body, issue)
		if err != nil {
			return err
		}
	}
	out := cmd.OutOrStdout()
	switch mode {
	case cli.OutputJSON:
		return cli.EmitJSON(out, jsontext.Value(body))
	case cli.OutputAgent:
		if cli.Flags.Quiet {
			return nil
		}
		fields := []cli.AgentField{
			cli.AgentRowField("ref", r.Ref),
			cli.AgentRowField("repeat", string(r.Action)),
			cli.AgentRowField("scheduled_on", r.ScheduledOn),
		}
		if r.Timezone != "" {
			fields = append(fields, cli.AgentRowField("timezone", r.Timezone))
		}
		if r.Recurrence != nil {
			fields = append(fields,
				cli.AgentRowField("rrule", r.Recurrence.RRule),
				cli.AgentRowField("start", r.Recurrence.DTStart),
				cli.AgentRowField("recurrence_timezone", r.Recurrence.Timezone))
		}
		return cli.WriteAgentOKLine(out, "schedule", fields...)
	}
	if cli.Flags.Quiet {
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
	_, err = fmt.Fprintln(out, recurrenceLine(r.Recurrence, issue.UID, issue.Status, issue.ClosedReason))
	return err
}

// recurrenceForJSON drops the next date when the series stopped, because of the
// issue's close or because the latest task was deleted.
func recurrenceForJSON(rec *recurrenceView, issue metadataclient.MetaIssueWire) *recurrenceView {
	if rec == nil || rec.RestoreCommand == "" && !rec.Stopped(issue.UID, issue.Status, issue.ClosedReason) {
		return rec
	}
	stopped := *rec
	stopped.NextOccurrenceKey = nil
	return &stopped
}
