// Package recurrenceclient is what every client of the daemon's recurrence routes
// shares: the calls (List, Active, Start, Change, Stop), the template built
// from a shown issue, the zone rules and the refusal for the parent of a cron
// job, so `kata schedule --repeat` and the TUI behave alike. The store layer
// uses internal/recurrence instead and does not import this package.
package recurrenceclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/textsafe"
	"go.kenn.io/kata/pkg/client/generated"
)

// CronProgressPrefix starts the metadata keys a native cron job writes on the
// issue it parents.
const CronProgressPrefix = "cron.progress."

// APIVersionIfMatch is the oldest daemon that guards recurrence creation.
const APIVersionIfMatch = "0.37.0"

// CronParentRefusal and CronParentHint are the refusal for an issue that
// parents a native recurring job: closing it as done would pause the job.
const (
	CronParentRefusal = "this issue parents a recurring cron job; closing it as done would pause the job"
	CronParentHint    = "make the work a child instead: kata cron job create --parent <issue-ref>"
)

// ParentsCronJob reports whether the issue metadata marks a parent of a
// native recurring cron job.
func ParentsCronJob[V any](metadata map[string]V) bool {
	for key := range metadata {
		if strings.HasPrefix(key, CronProgressPrefix) {
			return true
		}
	}
	return false
}

// View is a daemon recurrence row as clients read it, and the block
// `kata show --json` adds under "recurrence". NextOccurrenceKey is the date
// after the latest occurrence; it is null once the rule is exhausted, and in
// `kata show --json` when the shown task or a deleted latest task stopped the
// series.
type View struct {
	ID                  int64   `json:"id"`
	UID                 string  `json:"uid"`
	RRule               string  `json:"rrule"`
	DTStart             string  `json:"dtstart"`
	Timezone            string  `json:"timezone"`
	LastMaterializedUID *string `json:"-"`
	NextOccurrenceKey   *string `json:"next_occurrence_key"`
	Revision            int64   `json:"revision"`
	// RestoreCommand restores the latest task. A caller sets it when that task
	// is deleted: a deleted task still counts as the latest, so the series
	// creates nothing until it is back.
	RestoreCommand string `json:"-"`
}

// Stopped reports whether this close left the series without a successor.
func (r *View) Stopped(uid, status string, reason *string) bool {
	return r != nil && r.NextOccurrenceKey != nil && r.LastMaterializedUID != nil && *r.LastMaterializedUID == uid &&
		status == "closed" && reason != nil && *reason != "" && *reason != "done"
}

// NextText describes when the series continues.
func (r *View) NextText(uid, status string, reason *string) string {
	if r.NextOccurrenceKey == nil {
		return "next none"
	}
	if r.Stopped(uid, status, reason) {
		return "stopped: closed as " + textsafe.Line(*reason) + "; reopen this task and close it as done to resume"
	}
	if r.RestoreCommand != "" {
		return "stopped: the latest task was deleted; run `" + textsafe.Line(r.RestoreCommand) + "`, reopen that task if it is closed, then close it as done to resume"
	}
	return "next " + textsafe.Line(*r.NextOccurrenceKey) + " once the latest task is done"
}

// Zone is the recurrence's zone, or "" when there is no recurrence yet.
func (r *View) Zone() string {
	if r == nil {
		return ""
	}
	return r.Timezone
}

// Terms is what a start or a change writes.
type Terms struct {
	Rule, Start, Zone, Actor string
}

// Template is the issue a recurrence is built from: its title, body,
// priority, labels, and checklist. It omits the owner and all other metadata.
type Template struct {
	Title     string
	Body      string
	Priority  *int64
	Labels    []string
	Checklist []map[string]any
}

// TemplateFromShow builds the template from a `show` response body: the
// issue's title, body, priority, reset checklist, and top-level labels. Every
// daemon version returns that array; issue.labels only exists from API 0.24.0.
func TemplateFromShow(showBody []byte) (Template, error) {
	var shown struct {
		Issue struct {
			Title    string `json:"title"`
			Body     string `json:"body"`
			Priority *int64 `json:"priority"`
			Metadata struct {
				Checklist []map[string]any `json:"checklist"`
			} `json:"metadata"`
		} `json:"issue"`
		Labels []struct {
			Label string `json:"label"`
		} `json:"labels"`
	}
	if err := json.Unmarshal(showBody, &shown); err != nil {
		return Template{}, err
	}
	labels := make([]string, 0, len(shown.Labels))
	for _, l := range shown.Labels {
		if !db.IsPriorityLabel(l.Label) {
			labels = append(labels, l.Label)
		}
	}
	checklist := shown.Issue.Metadata.Checklist
	for _, item := range checklist {
		item["done"] = false
	}
	return Template{Checklist: checklist, Title: shown.Issue.Title, Body: shown.Issue.Body, Priority: shown.Issue.Priority, Labels: labels}, nil
}

// ETag is the If-Match value for a revision.
func ETag(revision int64) string { return fmt.Sprintf(`"rev-%d"`, revision) }

// ErrLocalZone reports a zone that depends on the caller host.
var ErrLocalZone = errors.New(`"Local" is not an IANA zone`)

// ResolveZone picks the zone for a recurrence: the caller's explicit zone,
// then the zone the recurrence already has, then the issue's timezone
// metadata, then the daemon default, the caller's zone, and UTC. A change
// must not fall back to the issue's metadata before the recurrence's zone: the PATCH leaves the issue's
// metadata alone, so it goes stale after the first change. "Local" is never a
// zone the daemon can resolve the same way on every host, so it is never
// returned.
func ResolveZone(explicit, recurrenceZone, issueZone, daemonZone string, localZone func() string) (string, error) {
	for _, zone := range []string{strings.TrimSpace(explicit), recurrenceZone} {
		if zone == "" {
			continue
		}
		if zone == "Local" {
			return "", ErrLocalZone
		}
		return zone, nil
	}
	zone, source := issueZone, "issue"
	if zone == "" {
		if zone = strings.TrimSpace(daemonZone); zone != "" && zone != "Local" {
			return portableZone(zone, "daemon")
		}
		zone, source = localZone(), "local"
	}
	return portableZone(zone, source)
}

func portableZone(zone, source string) (string, error) {
	if zone != "" && !metadata.PortableTimezone(zone) {
		return "", fmt.Errorf("%s timezone %q is not portable; specify a portable IANA timezone such as America/New_York or UTC", source, zone)
	}
	if zone == "" {
		return "UTC", nil
	}
	return zone, nil
}

// DefaultLocaltimePath is the system zone link.
const DefaultLocaltimePath = "/etc/localtime"

// LocalZone names the caller's local IANA zone: TZ first, then the
// link at localtimePath. It returns "" when nothing names a zone, so the
// daemon falls back to its own timezone.
func LocalZone(localtimePath string) string {
	tz, set := os.LookupEnv("TZ")
	return ResolveLocalZone(tz, set, localtimePath)
}

// ResolveLocalZone is LocalZone with its inputs given. A TZ that is set but
// empty means UTC, as in POSIX and Go.
func ResolveLocalZone(tz string, tzSet bool, localtimePath string) string {
	if tzSet && strings.TrimSpace(tz) == "" {
		return "UTC"
	}
	if name := strings.TrimPrefix(strings.TrimSpace(tz), ":"); isIANAZone(name) {
		return name
	}
	target, err := os.Readlink(localtimePath)
	if err != nil {
		return ""
	}
	// Windows stores link targets with backslashes.
	_, name, found := strings.CutLast(filepath.ToSlash(target), "zoneinfo/")
	if found && isIANAZone(name) {
		return name
	}
	return ""
}

// isIANAZone reports whether name loads as a zone. "Local" is excluded: it
// means the daemon's zone, not the caller's.
func isIANAZone(name string) bool {
	if name == "" || name == "Local" {
		return false
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// StatusError is a daemon answer with a status of 400 or more.
type StatusError struct {
	Status      int
	Body        []byte
	Method, URI string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.URI, e.Status)
}

// statusErr turns a response into an error: a *StatusError for a refusal, the
// call's own error (a decode failure) otherwise, nil for a success.
func statusErr(status int, body []byte, httpResp *http.Response, callErr error) error {
	if status < http.StatusBadRequest {
		return callErr
	}
	e := &StatusError{Status: status, Body: body}
	if httpResp != nil && httpResp.Request != nil {
		e.Method, e.URI = httpResp.Request.Method, httpResp.Request.URL.RequestURI()
	}
	return e
}

// IssueState is an issue's identity, status and metadata, read whether or not
// the issue is deleted.
type IssueState struct {
	ProjectID int64                     `json:"project_id"`
	UID       string                    `json:"uid"`
	ShortID   string                    `json:"short_id"`
	Status    string                    `json:"status"`
	DeletedAt *time.Time                `json:"deleted_at"`
	Metadata  map[string]jsontext.Value `json:"metadata"`
}

// ReadIssueState reads an issue, including a soft-deleted one.
func ReadIssueState(ctx context.Context, api *generated.Client, projectID int64, uid string) (IssueState, error) {
	response, callErr := api.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: projectID, Ref: uid}, Query: &generated.ShowIssueQuery{IncludeDeleted: new(true)}})
	if response == nil {
		return IssueState{}, callErr
	}
	if err := statusErr(response.StatusCode, response.Body, response.HTTPResponse, callErr); err != nil {
		return IssueState{}, err
	}
	var envelope struct {
		Issue IssueState `json:"issue"`
	}
	if err := json.Unmarshal(response.Body, &envelope); err != nil {
		return IssueState{}, fmt.Errorf("decode issue state: %w", err)
	}
	return envelope.Issue, nil
}

// List reads the project's live recurrences.
func List(ctx context.Context, api *generated.Client, projectID int64) ([]View, error) {
	response, callErr := api.ListRecurrencesWithResponse(ctx, &generated.ListRecurrencesRequestOptions{
		PathParams: &generated.ListRecurrencesPath{ProjectID: projectID},
	})
	if response == nil {
		return nil, callErr
	}
	if err := statusErr(response.StatusCode, response.Body, response.HTTPResponse, callErr); err != nil {
		return nil, err
	}
	rows := make([]View, 0, len(response.JSON200.Recurrences))
	for _, rec := range response.JSON200.Recurrences {
		rows = append(rows, View{
			ID: rec.ID, UID: rec.UID, RRule: rec.Rrule, DTStart: rec.Dtstart,
			LastMaterializedUID: rec.LastMaterializedUID, Timezone: rec.Timezone, NextOccurrenceKey: rec.NextOccurrenceKey, Revision: rec.Revision,
		})
	}
	return rows, nil
}

// Active finds the live recurrence the issue is an occurrence of. The show
// response carries only its numeric id, so the project's live recurrences are
// matched by it; a stopped one is absent from the list.
func Active(ctx context.Context, api *generated.Client, projectID int64, id *int64) (*View, error) {
	if id == nil {
		return nil, nil
	}
	recs, err := List(ctx, api, projectID)
	if err != nil {
		return nil, err
	}
	for i := range recs {
		if recs[i].ID == *id {
			return &recs[i], nil
		}
	}
	return nil, nil
}

// Start creates a recurrence from the issue with ref as its first
// occurrence. A non-nil ifMatch makes the daemon re-check the issue's
// revision inside the transaction that moves its date.
func Start(ctx context.Context, api *generated.Client, projectID int64, ref string, tpl Template, terms Terms, ifMatch *string) error {
	body := tpl.Body
	var metadata map[string]any
	if len(tpl.Checklist) > 0 {
		metadata = map[string]any{"checklist": tpl.Checklist}
	}
	response, callErr := api.CreateRecurrenceWithResponse(ctx, &generated.CreateRecurrenceRequestOptions{
		PathParams: &generated.CreateRecurrencePath{ProjectID: projectID},
		Header:     &generated.CreateRecurrenceHeaders{IfMatch: ifMatch},
		Body: &generated.CreateRecurrenceBody{
			Actor: &terms.Actor, Rrule: terms.Rule, Dtstart: terms.Start, Timezone: terms.Zone, InitialIssueRef: &ref,
			Template: generated.RecurrenceTemplateInput{
				Title: tpl.Title, Body: &body, Priority: tpl.Priority, Labels: tpl.Labels, Metadata: metadata,
			},
		},
	})
	if response == nil {
		return callErr
	}
	return statusErr(response.StatusCode, response.Body, response.HTTPResponse, callErr)
}

// Change rewrites the rule, start and zone of current, guarded on the
// revision current carries.
func Change(ctx context.Context, api *generated.Client, projectID int64, current View, terms Terms) (bool, error) {
	tag := ETag(current.Revision)
	response, callErr := api.PatchRecurrenceWithResponse(ctx, &generated.PatchRecurrenceRequestOptions{
		PathParams: &generated.PatchRecurrencePath{ProjectID: projectID, RecurrenceUID: current.UID},
		Header:     &generated.PatchRecurrenceHeaders{IfMatch: &tag},
		Body:       &generated.PatchRecurrenceBody{Actor: &terms.Actor, Rrule: &terms.Rule, Dtstart: &terms.Start, Timezone: &terms.Zone},
	})
	if response == nil {
		return false, callErr
	}
	if err := statusErr(response.StatusCode, response.Body, response.HTTPResponse, callErr); err != nil {
		return false, err
	}
	return response.JSON200.Changed, nil
}

// Stop ends current, guarded on the revision current carries. Occurrences
// already created stay.
func Stop(ctx context.Context, api *generated.Client, projectID int64, current View, actor string) error {
	response, callErr := api.DeleteRecurrenceWithResponse(ctx, &generated.DeleteRecurrenceRequestOptions{
		PathParams: &generated.DeleteRecurrencePath{ProjectID: projectID, RecurrenceUID: current.UID},
		Query:      &generated.DeleteRecurrenceQuery{Actor: &actor},
		Header:     &generated.DeleteRecurrenceHeaders{IfMatch: ETag(current.Revision)},
	})
	if response == nil {
		return callErr
	}
	return statusErr(response.StatusCode, response.Body, response.HTTPResponse, callErr)
}

// DaemonZone returns the saved zone when the daemon advertises one.
func DaemonZone(ctx context.Context, api *generated.Client) (string, error) {
	health, err := api.Health(ctx)
	if err != nil {
		return "", err
	}
	if health.DefaultTimezone != nil {
		return *health.DefaultTimezone, nil
	}
	return "", nil
}
