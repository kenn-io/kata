package tui

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	kataapi "go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/pkg/client/generated"
	"golang.org/x/mod/semver"
)

type cronAPI interface {
	CronRunUsage(context.Context, int64, string) (generated.RunUsage, error)
	ListCronJobs(ctx context.Context, projectID int64, includeDeleted bool) (CronJobsRead, error)
	ShowCronJob(ctx context.Context, projectID int64, uid string) (CronJobRead, error)
	PutCronJob(ctx context.Context, projectID int64, uid string, write kataapi.PutCronJobBody) error
	CronJobEnabled(ctx context.Context, projectID int64, uid, expected, actor string, enabled, discard bool) (db.CronJob, error)
	ListCronWorkflows(ctx context.Context, projectID int64, includeDeleted bool) ([]generated.CronWorkflow, error)
	ArchiveCronDefinition(ctx context.Context, projectID int64, change CronArchiveChange) error
	ShowCronWorkflow(ctx context.Context, projectID int64, uid string) (db.CronWorkflow, error)
	PutCronWorkflow(ctx context.Context, projectID int64, uid string, write kataapi.PutCronWorkflowBody) error
	ListCronRuns(context.Context, int64) (CronRunPage, error)
	ListCronJobRuns(ctx context.Context, projectID int64, jobUID, beforeUID string, limit int64) ([]generated.CronRun, string, error)
	CronRunStats(ctx context.Context, projectID int64, jobUID string) (*generated.CronRunStatsResponseBody, error)
	ShowCronRun(context.Context, int64, string) (db.CronRunView, error)
	ListCronRequests(context.Context, int64) ([]db.CronRequest, error)
	RequestCron(ctx context.Context, projectID int64, uid, kind, target, actor string) error
	readCronProjectState(context.Context, int64) (cronProjectState, error)
	readCronParent(ctx context.Context, projectID int64, parentUID string) (cronParent, error)
}

type cronRuntimeAPI interface {
	ListCronRuntimes(context.Context, int64) (*generated.RuntimeInventory, error)
}

var _ cronRuntimeAPI = (*Client)(nil)
var _ cronRuntimeAPI = (*undoClient)(nil)

// cronTranscriptAPI reads the transcript link recorded when an issue closed.
type cronTranscriptAPI interface {
	CronIssueTranscript(ctx context.Context, projectID int64, issueUID string) (string, error)
}

var _ cronTranscriptAPI = (*Client)(nil)

// CronIssueTranscript returns the transcript URL recorded on the issue's
// effective close event, or "" when the issue is open or the close recorded
// no valid link.
func (c *Client) CronIssueTranscript(ctx context.Context, projectID int64, issueUID string) (string, error) {
	events, closeUID, err := c.listIssueEvents(ctx, projectID, issueUID, true)
	if err != nil || closeUID == "" {
		return "", err
	}
	return closingTranscriptURL(events, closeUID), nil
}

// CronJobsRead is a project's job list with its latest runs and missed-run cutoffs.
type CronJobsRead struct {
	Jobs      []generated.CronJob              `json:"jobs"`
	LastRuns  map[string]generated.CronRun     `json:"last_runs"` // nil on daemons before API 0.117.0
	Passovers map[string]*db.CronPassoverState `json:"passovers"`
}

// cronListQuery asks for archived definitions only when they are wanted, so
// the default request is the one the daemon has always answered.
func cronListQuery(includeDeleted bool) *bool {
	if !includeDeleted {
		return nil
	}
	return &includeDeleted
}

// ListCronJobs reads the selected project's current job definitions and the
// missed-run cutoffs that apply to them, archived ones too when asked.
func (c *Client) ListCronJobs(ctx context.Context, projectID int64, includeDeleted bool) (CronJobsRead, error) {
	client, err := c.generatedClient()
	if err != nil {
		return CronJobsRead{}, err
	}
	wire, callErr := client.ListCronJobsWithResponse(ctx, &generated.ListCronJobsRequestOptions{
		PathParams: &generated.ListCronJobsPath{ProjectID: projectID},
		Query:      &generated.ListCronJobsQuery{IncludeDeleted: cronListQuery(includeDeleted)},
	})
	if wire == nil {
		return CronJobsRead{}, callErr
	}
	var out CronJobsRead
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &out); err != nil {
		return CronJobsRead{}, err
	}
	return out, nil
}

// ListCronWorkflows reads the selected project's current workflow definitions,
// archived ones too when asked.
func (c *Client) ListCronWorkflows(ctx context.Context, projectID int64, includeDeleted bool) ([]generated.CronWorkflow, error) {
	client, err := c.generatedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := client.ListCronWorkflowsWithResponse(ctx, &generated.ListCronWorkflowsRequestOptions{
		PathParams: &generated.ListCronWorkflowsPath{ProjectID: projectID},
		Query:      &generated.ListCronWorkflowsQuery{IncludeDeleted: cronListQuery(includeDeleted)},
	})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return nil, err
	}
	return wire.JSON200.Workflows, nil
}

// cronRealRunStatuses is every run status but skipped. A daemon that can filter
// is asked for these so a burst of skipped runs cannot push real outcomes out
// of the 100-run window.
var cronRealRunStatuses = []generated.ListCronRunsQueryStatus{"running", "succeeded", "failed", "cancelled", "unknown"}

// CronRunPage is the loaded runs and whether skipped runs were left out of the
// request, in which case a skipped count would always read zero.
type CronRunPage struct {
	runs     []generated.CronRun
	filtered bool
}

// cronAPIVersion returns the daemon's API version, asking /health once per
// connection. A failed probe is not cached and fails the read, so the run list
// never flips between filtered and unfiltered across refreshes.
func (c *Client) cronAPIVersion(ctx context.Context, client *generated.Client) (string, error) {
	c.mu.RLock()
	version := c.apiVersion
	c.mu.RUnlock()
	if version != "" {
		return version, nil
	}
	version, err := daemonAPIVersion(ctx, client, "reading cron runs")
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	c.apiVersion = version
	c.mu.Unlock()
	return version, nil
}

// ListCronRuns reads the newest 100 observations, leaving out skipped runs when
// the daemon can filter by status.
func (c *Client) ListCronRuns(ctx context.Context, projectID int64) (CronRunPage, error) {
	client, err := c.generatedClient()
	if err != nil {
		return CronRunPage{}, err
	}
	query := &generated.ListCronRunsQuery{Limit: new(int64(100))}
	version, err := c.cronAPIVersion(ctx, client)
	if err != nil {
		return CronRunPage{}, err
	}
	filtered := semver.Compare(version, "v"+cron.APIVersionRunStatusFilter) >= 0
	if filtered {
		query.Status = cronRealRunStatuses
	}
	runs, _, err := listCronRuns(ctx, client, projectID, query)
	if err != nil {
		return CronRunPage{}, err
	}
	return CronRunPage{runs: runs, filtered: filtered}, nil
}

// ListCronJobRuns reads one page of a job's runs, newest first, older than
// beforeUID when it is set. It returns the next page's cursor, or "" at the end.
func (c *Client) ListCronJobRuns(ctx context.Context, projectID int64, jobUID, beforeUID string, limit int64) ([]generated.CronRun, string, error) {
	client, err := c.generatedClient()
	if err != nil {
		return nil, "", err
	}
	query := &generated.ListCronRunsQuery{JobUID: &jobUID, Limit: &limit}
	if beforeUID != "" {
		query.BeforeUID = &beforeUID
	}
	return listCronRuns(ctx, client, projectID, query)
}

func listCronRuns(ctx context.Context, client *generated.Client, projectID int64, query *generated.ListCronRunsQuery) ([]generated.CronRun, string, error) {
	wire, callErr := client.ListCronRunsWithResponse(ctx, &generated.ListCronRunsRequestOptions{
		PathParams: &generated.ListCronRunsPath{ProjectID: projectID},
		Query:      query,
	})
	if wire == nil {
		return nil, "", callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return nil, "", err
	}
	return wire.JSON200.Runs, deref(wire.JSON200.NextBeforeUID), nil
}

// CronRunStats reads one job's run statistics over the daemon's default
// window, the 30 days ending now.
func (c *Client) CronRunStats(ctx context.Context, projectID int64, jobUID string) (*generated.CronRunStatsResponseBody, error) {
	client, err := c.generatedClient()
	if err != nil {
		return nil, err
	}
	if err := requireAPIVersion(ctx, client, kataapi.CronRunStatsAPIVersion, "run statistics require daemon API "+kataapi.CronRunStatsAPIVersion+" or newer"); err != nil {
		// A failed health check says nothing about the daemon's version.
		if _, ok := errors.AsType[apiVersionError](err); ok {
			return nil, err
		}
		if inner := errors.Unwrap(err); inner != nil {
			return nil, fmt.Errorf("check daemon API version: %w", inner)
		}
		return nil, fmt.Errorf("check daemon API version: %w", err)
	}
	wire, callErr := client.GetCronRunStatsWithResponse(ctx, &generated.GetCronRunStatsRequestOptions{
		PathParams: &generated.GetCronRunStatsPath{ProjectID: projectID},
		Query:      &generated.GetCronRunStatsQuery{JobUID: &jobUID},
	})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return nil, err
	}
	return wire.JSON200, nil
}

// cronParent is what a native job's parent issue tells the Jobs tab: whether
// the daemon still delivers (only an open parent does) and each job's progress.
type cronParent struct {
	open     bool
	progress map[string]cron.RecurringProgress
}

// readCronParent reads a parent issue's status and the delivery checkpoints its
// native recurring jobs keep, keyed by job UID, in one show request.
func (c *Client) readCronParent(ctx context.Context, projectID int64, parentUID string) (cronParent, error) {
	client, err := c.generatedClient()
	if err != nil {
		return cronParent{}, err
	}
	parent, err := recurrenceclient.ReadCronParent(ctx, client, projectID, parentUID)
	if status, ok := errors.AsType[*recurrenceclient.StatusError](err); ok {
		return cronParent{}, decodeError(status.Body, status.Status, status.Method, status.URI)
	}
	if err != nil {
		return cronParent{}, err
	}
	return cronParent{open: parent.Status == "open" && parent.DeletedAt == nil, progress: cronProgressFromMetadata(parent.Metadata)}, nil
}

// cronProgressFromMetadata decodes each cron.progress.<job-uid> value. An entry
// that does not decode is skipped, so only its own job loses the preview.
func cronProgressFromMetadata(metadata map[string]jsontext.Value) map[string]cron.RecurringProgress {
	out := map[string]cron.RecurringProgress{}
	for key, value := range metadata {
		jobUID, ok := strings.CutPrefix(key, recurrenceclient.CronProgressPrefix)
		if !ok {
			continue
		}
		if progress, err := cron.DecodeRecurringProgress(value); err == nil {
			out[jobUID] = progress
		}
	}
	return out
}

// CronJobRead is one job with the missed-run cutoff that applies to it.
type CronJobRead struct {
	Job      db.CronJob
	Passover *db.CronPassoverState
}

// decodeCronJobRecord reads the envelope without passing options through a
// generated map, keeping the passover state beside the strict inner job.
func decodeCronJobRecord(body []byte) (CronJobRead, error) {
	var wire struct {
		Job      jsontext.Value        `json:"job"`
		Passover *db.CronPassoverState `json:"passover"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return CronJobRead{}, err
	}
	job, err := decodeCronJob(wire.Job)
	return CronJobRead{job, wire.Passover}, err
}

func decodeCronJob(body []byte) (db.CronJob, error) {
	var job kataapi.CronJob
	if err := json.Unmarshal(body, &job, json.RejectUnknownMembers(true)); err != nil {
		return db.CronJob{}, fmt.Errorf("use a newer kata to edit this job: %w", err)
	}
	return db.CronJob{CronDefinition: job.CronDefinition, Definition: job.Definition.Native()}, nil
}

// ShowCronJob reads one job, archived or not, with its missed-run cutoff.
func (c *Client) ShowCronJob(ctx context.Context, projectID int64, uid string) (CronJobRead, error) {
	client, err := c.generatedClient()
	if err != nil {
		return CronJobRead{}, err
	}
	wire, callErr := client.ShowCronJobWithResponse(ctx, &generated.ShowCronJobRequestOptions{
		PathParams: &generated.ShowCronJobPath{ProjectID: projectID, CronUID: uid},
	})
	if wire == nil {
		return CronJobRead{}, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return CronJobRead{}, err
	}
	return decodeCronJobRecord(wire.Body)
}

// PutCronJob creates or replaces a job, the same call `kata cron job create`
// and `update` make. The body reaches the generated type through its own
// decoder, which keeps option numbers exact.
func (c *Client) PutCronJob(ctx context.Context, projectID int64, uid string, write kataapi.PutCronJobBody) error {
	client, err := c.generatedClient()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(write)
	if err != nil {
		return err
	}
	var body generated.PutCronJobBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	wire, callErr := client.ReplaceCronJobWithResponse(ctx, &generated.ReplaceCronJobRequestOptions{
		PathParams: &generated.ReplaceCronJobPath{ProjectID: projectID, CronUID: uid},
		Body:       &body,
	})
	if wire == nil {
		return callErr
	}
	return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
}

// Allow the daemon's 15-second federation forward plus response overhead.
const cronEnabledTimeout = 20 * time.Second

// CronJobEnabled pauses or resumes a job under the revision counted or selected
// by the UI. discard resumes and discards the job's scheduled backlog.
func (c *Client) CronJobEnabled(ctx context.Context, projectID int64, uid, expected, actor string, enabled, discard bool) (db.CronJob, error) {
	client, err := generated.NewDefaultClient(c.base, runtime.WithHTTPClient(tuiRequestDoer{client: c, timeout: cronEnabledTimeout}))
	if err != nil {
		return db.CronJob{}, err
	}
	var resp *http.Response
	var body []byte
	if enabled {
		resume := generated.CronJobResumeBody{Actor: &actor, ExpectedEventUID: &expected}
		if discard {
			resume.DiscardMissed = &discard
		}
		wire, callErr := client.ResumeCronJobWithResponse(ctx, &generated.ResumeCronJobRequestOptions{PathParams: &generated.ResumeCronJobPath{ProjectID: projectID, CronUID: uid}, Body: &resume})
		if wire == nil {
			return db.CronJob{}, callErr
		}
		resp, body, err = wire.HTTPResponse, wire.Body, callErr
	} else {
		pause := generated.CronJobEnabledActionBody{Actor: &actor, ExpectedEventUID: &expected}
		wire, callErr := client.PauseCronJobWithResponse(ctx, &generated.PauseCronJobRequestOptions{PathParams: &generated.PauseCronJobPath{ProjectID: projectID, CronUID: uid}, Body: &pause})
		if wire == nil {
			return db.CronJob{}, callErr
		}
		resp, body, err = wire.HTTPResponse, wire.Body, callErr
	}
	if err := decodeGeneratedResponse(resp, body, err, nil); err != nil {
		return db.CronJob{}, err
	}
	read, err := decodeCronJobRecord(body)
	return read.Job, err
}

// CronArchiveChange archives or restores one job or workflow under the
// definition revision the user selected, as `kata cron job delete|restore
// --expected-event-uid` does.
type CronArchiveChange struct {
	UID, ExpectedEventUID, Actor string
	Workflow, Restore            bool
}

// ArchiveCronDefinition archives or restores a job or workflow. A definition
// that changed since the expected revision is refused with the daemon's
// conflict and nothing changes.
func (c *Client) ArchiveCronDefinition(ctx context.Context, projectID int64, change CronArchiveChange) error {
	client, err := generated.NewDefaultClient(c.base, runtime.WithHTTPClient(tuiRequestDoer{client: c, timeout: cronEnabledTimeout}))
	if err != nil {
		return err
	}
	body := generated.CronDefinitionActionBody{Actor: &change.Actor, ExpectedEventUID: change.ExpectedEventUID}
	var resp *http.Response
	var raw []byte
	switch {
	case !change.Workflow && !change.Restore:
		wire, callErr := client.ArchiveCronJobWithResponse(ctx, &generated.ArchiveCronJobRequestOptions{PathParams: &generated.ArchiveCronJobPath{ProjectID: projectID, CronUID: change.UID}, Body: &body})
		if wire == nil {
			return callErr
		}
		resp, raw, err = wire.HTTPResponse, wire.Body, callErr
	case !change.Workflow:
		wire, callErr := client.RestoreCronJobWithResponse(ctx, &generated.RestoreCronJobRequestOptions{PathParams: &generated.RestoreCronJobPath{ProjectID: projectID, CronUID: change.UID}, Body: &body})
		if wire == nil {
			return callErr
		}
		resp, raw, err = wire.HTTPResponse, wire.Body, callErr
	case !change.Restore:
		wire, callErr := client.ArchiveCronWorkflowWithResponse(ctx, &generated.ArchiveCronWorkflowRequestOptions{PathParams: &generated.ArchiveCronWorkflowPath{ProjectID: projectID, CronUID: change.UID}, Body: &body})
		if wire == nil {
			return callErr
		}
		resp, raw, err = wire.HTTPResponse, wire.Body, callErr
	default:
		wire, callErr := client.RestoreCronWorkflowWithResponse(ctx, &generated.RestoreCronWorkflowRequestOptions{PathParams: &generated.RestoreCronWorkflowPath{ProjectID: projectID, CronUID: change.UID}, Body: &body})
		if wire == nil {
			return callErr
		}
		resp, raw, err = wire.HTTPResponse, wire.Body, callErr
	}
	if err := decodeGeneratedResponse(resp, raw, err, nil); err != nil {
		return err
	}
	return checkCronArchiveAnswer(raw, change)
}

// checkCronArchiveAnswer accepts the daemon's answer only when it shows the
// asked definition in the state asked for; a bare 2xx proves nothing. It reads
// just the uid and deleted_at, so members a newer daemon adds do not matter.
func checkCronArchiveAnswer(raw []byte, change CronArchiveChange) error {
	kind := "job"
	if change.Workflow {
		kind = "workflow"
	}
	var envelope map[string]jsontext.Value
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("the daemon's answer was not readable: %w", err)
	}
	var record struct {
		UID       string     `json:"uid"`
		DeletedAt *time.Time `json:"deleted_at"`
	}
	field, ok := envelope[kind]
	if ok {
		if err := json.Unmarshal(field, &record); err != nil {
			return fmt.Errorf("the daemon's answer was not readable: %w", err)
		}
	}
	if !ok || record.UID == "" {
		return fmt.Errorf("the daemon's answer did not include the %s", kind)
	}
	if record.UID != change.UID || (record.DeletedAt != nil) == change.Restore {
		return errors.New("the daemon's answer does not show the change")
	}
	return nil
}

// cronProjectState is optional on older daemons. Keep it separate from the
// strictly decoded inner job records.
type cronProjectState struct {
	usage    *generated.CronUsageSource
	pause    *db.CronProjectPause
	controls []string
	// agentsView reports that the serving daemon has AgentsView configured.
	agentsView bool
}

func (c *Client) readCronProjectState(ctx context.Context, projectID int64) (cronProjectState, error) {
	client, err := c.generatedClient()
	if err != nil {
		return cronProjectState{}, err
	}
	wire, callErr := client.GetCronCapabilitiesWithResponse(ctx, &generated.GetCronCapabilitiesRequestOptions{PathParams: &generated.GetCronCapabilitiesPath{ProjectID: projectID}})
	if wire == nil {
		return cronProjectState{}, callErr
	}
	var response struct {
		Usage        *generated.CronUsageSource `json:"usage"`
		ProjectPause *db.CronProjectPause       `json:"project_pause"`
		Controls     []string                   `json:"controls"`
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &response); err != nil {
		return cronProjectState{}, err
	}
	agentsView := response.Usage != nil && response.Usage.Source == generated.CronUsageSourceAgentsView
	return cronProjectState{usage: response.Usage, pause: response.ProjectPause, controls: response.Controls, agentsView: agentsView}, nil
}

// Allow the daemon its five-second lookup budget plus transport time.
const cronUsageTimeout = 8 * time.Second

// CronRunUsage reads the live cost of one run on the selected daemon.
func (c *Client) CronRunUsage(ctx context.Context, projectID int64, uid string) (generated.RunUsage, error) {
	client, err := generated.NewDefaultClient(c.base, runtime.WithHTTPClient(tuiRequestDoer{client: c, timeout: max(cronUsageTimeout, c.requestTimeout())}))
	if err != nil {
		return generated.RunUsage{}, err
	}
	wire, callErr := client.GetCronRunUsageWithResponse(ctx, &generated.GetCronRunUsageRequestOptions{PathParams: &generated.GetCronRunUsagePath{ProjectID: projectID, RunUID: uid}})
	if wire == nil {
		return generated.RunUsage{}, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return generated.RunUsage{}, err
	}
	if wire.JSON200 == nil || wire.JSON200.RunUID != uid {
		return generated.RunUsage{}, errors.New("missing or mismatched run usage")
	}
	return *wire.JSON200, nil

}

// ShowCronRun reads the live observation used to confirm cancellation eligibility.
func (c *Client) ShowCronRun(ctx context.Context, pid int64, id string) (db.CronRunView, error) {
	client, err := c.generatedClient()
	if err != nil {
		return db.CronRunView{}, err
	}
	wire, callErr := client.ShowCronRunWithResponse(ctx, &generated.ShowCronRunRequestOptions{PathParams: &generated.ShowCronRunPath{ProjectID: pid, RunUID: id}})
	if wire == nil {
		return db.CronRunView{}, callErr
	}
	var response struct {
		Run db.CronRunView `json:"run"`
	}
	err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &response)
	return response.Run, err
}

// ListCronRequests reads retained identities and their current derived state.
func (c *Client) ListCronRequests(ctx context.Context, pid int64) ([]db.CronRequest, error) {
	client, err := c.generatedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := client.ListCronRequestsWithResponse(ctx, &generated.ListCronRequestsRequestOptions{PathParams: &generated.ListCronRequestsPath{ProjectID: pid}})
	if wire == nil {
		return nil, callErr
	}
	var response struct {
		Requests []db.CronRequest `json:"requests"`
	}
	err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &response)
	return response.Requests, err
}

// RequestCron submits one caller-retained identity without implicit new retries.
func (c *Client) RequestCron(ctx context.Context, pid int64, id, kind, target, actor string) error {
	client, err := c.generatedClient()
	if err != nil {
		return err
	}
	body := generated.CronRequestBody{UID: id, Actor: &actor}
	if kind == db.CronRequestKindRun {
		wire, callErr := client.RequestCronJobRunWithResponse(ctx, &generated.RequestCronJobRunRequestOptions{PathParams: &generated.RequestCronJobRunPath{ProjectID: pid, CronUID: target}, Body: &body})
		if wire == nil {
			return callErr
		}
		return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
	}
	wire, callErr := client.RequestCronRunCancelWithResponse(ctx, &generated.RequestCronRunCancelRequestOptions{PathParams: &generated.RequestCronRunCancelPath{ProjectID: pid, RunUID: target}, Body: &body})
	if wire == nil {
		return callErr
	}
	return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
}

// cronConflictCurrent returns the server's current record from a refused
// guarded save (a cron_conflict answer), or false for any other error.
func cronConflictCurrent(err error) (jsontext.Value, bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr == nil || apiErr.Status != http.StatusConflict || apiErr.Code != "cron_conflict" {
		return nil, false
	}
	var data struct {
		Current jsontext.Value `json:"current"`
	}
	if json.Unmarshal(apiErr.Data, &data) != nil || len(data.Current) == 0 {
		return nil, false
	}
	return data.Current, true
}

// decodeCronWorkflow reads a workflow without passing options through a generated map.
func decodeCronWorkflow(body []byte) (db.CronWorkflow, error) {
	var workflow kataapi.CronWorkflow
	if err := json.Unmarshal(body, &workflow, json.RejectUnknownMembers(true)); err != nil {
		return db.CronWorkflow{}, fmt.Errorf("use a newer kata to edit this workflow: %w", err)
	}
	return db.CronWorkflow{CronDefinition: workflow.CronDefinition, Definition: workflow.Definition.Native()}, nil
}

// PutCronWorkflow creates or replaces a workflow. The body reaches the
// generated type through its own decoder, which keeps option numbers exact.
func (c *Client) PutCronWorkflow(ctx context.Context, projectID int64, uid string, write kataapi.PutCronWorkflowBody) error {
	client, err := c.generatedClient()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(write)
	if err != nil {
		return err
	}
	var body generated.PutCronWorkflowBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	wire, callErr := client.ReplaceCronWorkflowWithResponse(ctx, &generated.ReplaceCronWorkflowRequestOptions{
		PathParams: &generated.ReplaceCronWorkflowPath{ProjectID: projectID, CronUID: uid},
		Body:       &body,
	})
	if wire == nil {
		return callErr
	}
	return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
}

// ShowCronWorkflow reads one workflow, archived or not.
func (c *Client) ShowCronWorkflow(ctx context.Context, projectID int64, uid string) (db.CronWorkflow, error) {
	client, err := c.generatedClient()
	if err != nil {
		return db.CronWorkflow{}, err
	}
	wire, callErr := client.ShowCronWorkflowWithResponse(ctx, &generated.ShowCronWorkflowRequestOptions{
		PathParams: &generated.ShowCronWorkflowPath{ProjectID: projectID, CronUID: uid},
	})
	if wire == nil {
		return db.CronWorkflow{}, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return db.CronWorkflow{}, err
	}
	var envelope struct {
		Workflow jsontext.Value `json:"workflow"`
	}
	if err := json.Unmarshal(wire.Body, &envelope); err != nil {
		return db.CronWorkflow{}, err
	}
	return decodeCronWorkflow(envelope.Workflow)
}

// ListCronRuntimes reads the selected daemon's local observations.
func (c *Client) ListCronRuntimes(ctx context.Context, projectID int64) (*generated.RuntimeInventory, error) {
	client, err := c.generatedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := client.ListCronRuntimesWithResponse(ctx, &generated.ListCronRuntimesRequestOptions{PathParams: &generated.ListCronRuntimesPath{ProjectID: projectID}})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil); err != nil {
		return nil, err
	}
	if wire.JSON200 == nil {
		return nil, fmt.Errorf("cron runtime inventory missing from successful response")
	}
	return wire.JSON200, nil
}
