// Package tuiclient is the daemon client of the terminal interface.
package tuiclient

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/httpurl"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	"go.kenn.io/kata/internal/shortid"
	"go.kenn.io/kata/internal/telemetry"
	katauid "go.kenn.io/kata/internal/uid"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kata/pkg/federationprovider"
	"go.kenn.io/kit/telemetry/posthog"
	"golang.org/x/mod/semver"
)

// DefaultHTTPTimeout is the budget for one request to a daemon on this machine.
const DefaultHTTPTimeout = 5 * time.Second

// SearchIssuesTimeout bounds a daemon search request, which may embed the query
// before ranking results.
const SearchIssuesTimeout = 15 * time.Second

// Client is the typed adapter the TUI uses to talk to the daemon. Errors
// include the request method+path so toast messages stay actionable.
type Client struct {
	BaseURL                string
	hc                     *http.Client
	refreshLocalHTTPClient func(context.Context) (*http.Client, error)
	tuiClientLogPath       func() (string, error)
	mu                     sync.RWMutex
	Telemetry              *TelemetryGate
	TelemetryTarget        string
	apiVersion             string // daemon API version, learned once per connection
}

// selfRecoveringTransport reconnects to a restarted daemon by itself, so the
// client does not retry its failures.
type selfRecoveringTransport interface{ RecoversConnection() }

type suppressIssueActionTelemetryKey struct{}

// SuppressIssueActionTelemetry marks requests that do not count as a user's own
// action, such as an undo.
func SuppressIssueActionTelemetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, suppressIssueActionTelemetryKey{}, true)
}

func issueActionSurface(ctx context.Context) *string {
	if !telemetry.Eligible() || ctx.Value(suppressIssueActionTelemetryKey{}) == true {
		return nil
	}
	return new("tui")
}

// NewClient wraps a pre-built *http.Client with a typed daemon adapter.
// base is the daemon URL — "http://kata.invalid" for unix-socket transport.
func NewClient(base string, hc *http.Client) *Client {
	return &Client{
		BaseURL:                base,
		Telemetry:              NewTelemetryGate(),
		TelemetryTarget:        base,
		hc:                     hc,
		refreshLocalHTTPClient: RefreshLocalHTTPClient,
		tuiClientLogPath:       defaultTUIClientLogPath,
	}
}

// HTTPTimeout returns the per-request timeout configured by KATA_HTTP_TIMEOUT,
// falling back to DefaultHTTPTimeout when unset or invalid.
func HTTPTimeout() time.Duration {
	timeout, _ := clientpkg.ParseHTTPTimeout(os.Getenv(clientpkg.HTTPTimeoutEnvVar), DefaultHTTPTimeout)
	return timeout
}

// RequestTimeout is the budget for one request to this daemon.
func (c *Client) RequestTimeout() time.Duration {
	timeout := HTTPTimeout()
	if c == nil {
		return timeout
	}
	return httpurl.TimeoutFor(c.BaseURL, timeout)
}

// RequestTimeoutFor is the budget for one request through api. A daemon on
// another host gets the remote minimum so a dial can move past an address that
// never answers; the local daemon keeps HTTPTimeout.
func RequestTimeoutFor(api any) time.Duration {
	if c, ok := api.(interface{ RequestTimeout() time.Duration }); ok {
		return c.RequestTimeout()
	}
	return HTTPTimeout()
}

// RequestContext bounds one request through api. Bubble Tea commands own their
// request lifetime; the framework supplies no context.
func RequestContext(api any) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), RequestTimeoutFor(api))
}

// GeneratedClient returns the generated API client on this connection. It shares
// the connection's timeout and reconnect behavior.
func (c *Client) GeneratedClient() (*generated.Client, error) {
	return generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(tuiRequestDoer{client: c}))
}

type tuiRequestDoer struct {
	client  *Client
	timeout time.Duration
}

func (d tuiRequestDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return d.client.sendRequest(ctx, req, d.timeout)
}

func (c *Client) sendRequest(ctx context.Context, req *http.Request, timeout time.Duration) (*http.Response, error) {
	hc := c.HTTPClient()
	if hc == nil {
		return nil, fmt.Errorf("%s %s: daemon client is not initialized", req.Method, req.URL.RequestURI())
	}
	if timeout > 0 {
		// Keep transport, authentication, and reconnect behavior without changing shared read timeouts.
		clone := *hc
		clone.Timeout = timeout
		hc = &clone
	}
	resp, err := hc.Do(req) //nolint:gosec // G704: generated requests use the daemon selected by the local TUI.
	_, profileTransport := hc.Transport.(selfRecoveringTransport)
	if err != nil && !profileTransport && !IsTelemetryRequest(ctx) {
		resp, err = c.retryLocalTransportFailure(ctx, req, err, false)
	}
	if resp != nil && resp.Request == nil {
		resp.Request = req
	}
	return resp, err
}

func decodeGeneratedResponse(resp *http.Response, body []byte, callErr error, out any) error {
	if resp.StatusCode >= 400 {
		return decodeError(body, resp.StatusCode, resp.Request.Method, resp.Request.URL.RequestURI())
	}
	if callErr != nil {
		return callErr
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

// RefreshLocalHTTPClient finds or starts the local daemon and connects to it.
// Tests replace it.
var RefreshLocalHTTPClient = func(ctx context.Context) (*http.Client, error) {
	endpoint, err := clientpkg.EnsureLocalRunning(ctx)
	if err != nil {
		return nil, err
	}
	return clientpkg.NewHTTPClient(ctx, endpoint, clientpkg.Opts{Timeout: HTTPTimeout()})
}

func defaultTUIClientLogPath() (string, error) {
	dir, err := config.RuntimeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "tui.log"), nil
}

// GetInstance returns the daemon instance identity and schema version.
func (c *Client) GetInstance(ctx context.Context) (InstanceInfo, error) {
	var resp InstanceInfo
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.InstanceWithResponse(ctx)
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	if scope := resp.Auth.Scope; scope != nil {
		if scope.Kind != "issue_subtree" || !katauid.Valid(scope.ProjectUID) || !katauid.Valid(scope.RootIssueUID) ||
			resp.Auth.ExpiresAt == nil || !time.Now().UTC().Before(*resp.Auth.ExpiresAt) ||
			!resp.Auth.CloseRequiresEvidence || !slices.Contains(resp.Auth.AllowedActions, "issue.read") {
			return InstanceInfo{}, fmt.Errorf("incomplete issue-scoped capabilities from daemon")
		}
	}
	return resp, nil
}

// ReportAppOpened sends app_opened with surface=tui to the connected daemon,
// which applies its own allowlist and opt-out before anything leaves the machine.
func (c *Client) ReportAppOpened(ctx context.Context) error {
	return c.ReportUsage(ctx, "app_opened", map[string]any{"surface": "tui"})
}

// ReportSessionEnded queues the terminal lifetime with a one-second request deadline
// and waits at most ExitWait for delivery.
func (c *Client) ReportSessionEnded(elapsed time.Duration) {
	var sends posthog.SendGroup
	sends.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = c.ReportUsage(ctx, "session_ended", map[string]any{"surface": "tui", "duration_bucket": telemetry.DurationBucket(elapsed)})
	})
	sends.Wait(telemetry.ExitWait)
}

// ReportUsage sends one usage event through the daemon. It does nothing when
// telemetry is off.
func (c *Client) ReportUsage(ctx context.Context, event string, properties map[string]any) error {
	if !telemetry.Eligible() {
		return nil
	}
	screen, _ := properties["screen"].(string)
	return c.Telemetry.report(ctx, telemetryClaimKey{target: c.TelemetryTarget, event: event, screen: screen}, func(ctx context.Context) (*generated.CaptureTelemetryEventResponse, error) {
		apiClient, err := c.GeneratedClient()
		if err != nil {
			return nil, err
		}
		return apiClient.CaptureTelemetryEvent(ctx, &generated.CaptureTelemetryEventRequestOptions{
			Body: &generated.CaptureTelemetryEventBody{Event: event, Properties: properties},
		})
	})
}

// ReportScreenViewed sends each visible screen once per daemon and UTC day.
func (c *Client) ReportScreenViewed(ctx context.Context, screen string) error {
	return c.ReportUsage(ctx, "screen_viewed", map[string]any{"surface": "tui", "screen": screen})
}

// ListTokens returns the daemon's redacted credential audit inventory and
// the instant at which the daemon classified each token's state.
func (c *Client) ListTokens(ctx context.Context) ([]TokenInfo, time.Time, error) {
	var resp struct {
		Tokens     []TokenInfo `json:"tokens"`
		ObservedAt time.Time   `json:"observed_at"`
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, time.Time{}, err
	}
	wire, callErr := apiClient.ListTokensWithResponse(ctx)
	if wire == nil {
		return nil, time.Time{}, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, time.Time{}, err
	}
	return resp.Tokens, resp.ObservedAt, nil
}

// ListIssues returns the issues for projectID filtered by f.
func (c *Client) ListIssues(ctx context.Context, projectID int64, f ListFilter) ([]Issue, error) {
	return c.listIssuesAt(ctx, &projectID, f)
}

// ListAllIssues lists issues across every project. The daemon may not yet
// implement /api/v1/issues; in that case the request surfaces as a 404
// APIError that callers can downgrade.
func (c *Client) ListAllIssues(ctx context.Context, f ListFilter) ([]Issue, error) {
	return c.listIssuesAt(ctx, nil, f)
}

func (c *Client) listIssuesAt(ctx context.Context, projectID *int64, f ListFilter) ([]Issue, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	params := &generated.ListIssuesQuery{OmitBody: new(true)}
	if f.Status != "" {
		params.Status = new(generated.ListIssuesQueryStatus(f.Status))
	}
	if f.Limit > 0 {
		params.Limit = new(int64(f.Limit))
	}
	var resp struct {
		Issues []Issue `json:"issues"`
	}
	if projectID != nil {
		wire, callErr := apiClient.ListIssuesWithResponse(ctx, &generated.ListIssuesRequestOptions{
			PathParams: &generated.ListIssuesPath{ProjectID: *projectID}, Query: params,
		})
		if wire == nil {
			return nil, callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp)
	} else {
		query := &generated.ListAllIssuesQuery{Limit: params.Limit, OmitBody: new(true)}
		if f.Status != "" {
			query.Status = new(generated.ListAllIssuesQueryStatus(f.Status))
		}
		wire, callErr := apiClient.ListAllIssuesWithResponse(ctx, &generated.ListAllIssuesRequestOptions{Query: query})
		if wire == nil {
			return nil, callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp)
	}
	if err == nil {
		for i := range resp.Issues {
			resp.Issues[i].BodyOmitted = true
		}
	}
	return resp.Issues, err
}

// SearchIssues asks the daemon to rank one project's issues for q.Query. The
// daemon picks words or words and meaning itself.
func (c *Client) SearchIssues(ctx context.Context, projectID int64, q SearchQuery) (*SearchAnswer, error) {
	apiClient, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(tuiRequestDoer{
		client:  c,
		timeout: max(SearchIssuesTimeout, c.RequestTimeout()),
	}))
	if err != nil {
		return nil, err
	}
	params := &generated.SearchIssuesQuery{Q: q.Query}
	if q.Limit > 0 {
		params.Limit = new(int64(q.Limit))
	}
	wire, callErr := apiClient.SearchIssuesWithResponse(ctx, &generated.SearchIssuesRequestOptions{
		PathParams: &generated.SearchIssuesPath{ProjectID: projectID}, Query: params,
	})
	if wire == nil {
		return nil, callErr
	}
	var resp struct {
		Mode    string `json:"mode"`
		Results []struct {
			Issue Issue `json:"issue"`
		} `json:"results"`
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	answer := &SearchAnswer{Issues: make([]Issue, len(resp.Results)), Mode: resp.Mode}
	for i, hit := range resp.Results {
		answer.Issues[i] = hit.Issue
	}
	return answer, nil
}

// GetIssueDetail fetches a single issue plus hierarchy metadata by ref.
// ref is a short_id, qualified short_id, or UID — the daemon's path
// resolver picks the matching column.
func (c *Client) GetIssueDetail(ctx context.Context, projectID int64, ref string) (*IssueDetail, error) {
	detail, err := c.ReadIssue(ctx, projectID, ref)
	if err != nil {
		return nil, err
	}
	detail.Recurrence, detail.RecurrenceErr = c.readRecurrence(ctx, detail.Issue.ProjectID, detail.Issue.RecurrenceID)
	return detail, nil
}

// ReadIssue is GetIssueDetail without the recurrence read, for callers that
// read the recurrence themselves or do not need it.
func (c *Client) ReadIssue(ctx context.Context, projectID int64, ref string) (*IssueDetail, error) {
	body, err := c.showIssue(ctx, projectID, ref)
	if err != nil {
		return nil, err
	}
	lease := body.Lease
	if lease == nil {
		lease = body.Claim
	}
	return &IssueDetail{
		Issue:    &body.Issue,
		Comments: body.Comments,
		Parent:   body.Parent,
		Children: body.Children,
		Lease:    lease,
	}, nil
}

// readRecurrence reads the live recurrence while preserving a daemon refusal.
func (c *Client) readRecurrence(ctx context.Context, projectID int64, id *int64) (*recurrenceclient.View, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	rec, err := recurrenceclient.Active(ctx, apiClient, projectID, id)
	if err != nil {
		if status, ok := errors.AsType[*recurrenceclient.StatusError](err); ok {
			return nil, decodeError(status.Body, status.Status, status.Method, status.URI)
		}
		return nil, err
	}
	return rec, nil
}

// CreateIssue posts a new issue. body.IdempotencyKey rides the
// Idempotency-Key header per spec §4.4 when non-empty.
func (c *Client) CreateIssue(ctx context.Context, projectID int64, body CreateIssueBody) (*MutationResp, error) {
	payload := &generated.CreateIssueBody{Title: body.Title, Actor: &body.Actor, Owner: body.Owner, Labels: body.Labels}
	if body.Body != "" {
		payload.Body = &body.Body
	}
	if body.ForceNew {
		payload.ForceNew = &body.ForceNew
	}
	for _, link := range body.Links {
		item := generated.CreateInitialLinkBody{Type: generated.CreateInitialLinkBodyType(link.Type), ToRef: link.ToRef}
		if link.Incoming {
			item.Incoming = new(true)
		}
		payload.Links = append(payload.Links, item)
	}
	options := &generated.CreateIssueRequestOptions{PathParams: &generated.CreateIssuePath{ProjectID: fmt.Sprint(projectID)}, Body: payload, Header: &generated.CreateIssueHeaders{XKataSurface: issueActionSurface(ctx)}}
	if body.IdempotencyKey != "" {
		options.Header.IdempotencyKey = &body.IdempotencyKey
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.CreateIssueWithResponse(ctx, options)
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Close transitions the issue to status=closed. source=tui asks an
// owner-local daemon to skip the substance and evidence checks that gate
// CLI-side closes; forwarded and non-loopback requests reject that exemption.
// The structural guards (parent-close completeness, sibling throttle,
// repeated-message) still apply.
func (c *Client) Close(ctx context.Context, projectID int64, ref, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.CloseIssueWithResponse(ctx, &generated.CloseIssueRequestOptions{PathParams: &generated.CloseIssuePath{ProjectID: projectID, Ref: ref}, Header: &generated.CloseIssueHeaders{XKataSurface: issueActionSurface(ctx)}, Body: &generated.CloseIssueBody{Actor: &actor, Source: new(generated.CloseActionRequestBodySource("tui")), Reason: new(generated.CloseActionRequestBodyReason("done"))}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CloseWithEvidence performs the authenticated completion contract used when
// /instance says the current principal cannot use the owner-local shortcut.
func (c *Client) CloseWithEvidence(
	ctx context.Context, projectID int64, ref string, in CloseInput,
) (*MutationResp, error) {
	body := api.CloseActionRequestBody{ //nolint:modernize // Embedded wire type is required by the current compiler.
		ActionRequestBody: api.ActionRequestBody{
			Actor: in.Actor, Reason: in.Reason, Message: in.Message, Source: "tui", Evidence: in.Evidence,
		}}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var payload generated.CloseIssueBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, err
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.CloseIssueWithResponse(ctx, &generated.CloseIssueRequestOptions{
		PathParams: &generated.CloseIssuePath{ProjectID: projectID, Ref: ref}, Body: &payload,
		Header: &generated.CloseIssueHeaders{XKataSurface: issueActionSurface(ctx)},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Reopen transitions the issue back to status=open.
func (c *Client) Reopen(ctx context.Context, projectID int64, ref, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ReopenIssueWithResponse(ctx, &generated.ReopenIssueRequestOptions{PathParams: &generated.ReopenIssuePath{ProjectID: projectID, Ref: ref}, Body: &generated.ReopenIssueBody{Actor: &actor}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AddComment appends a new comment to the issue. Sending the same comment
// again with the same idempotencyKey does not append it twice; an empty key
// sends none.
func (c *Client) AddComment(ctx context.Context, projectID int64, ref, body, actor, idempotencyKey string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	options := &generated.CreateCommentRequestOptions{PathParams: &generated.CreateCommentPath{ProjectID: fmt.Sprint(projectID), Ref: ref}, Body: &generated.CreateCommentBody{Actor: &actor, Body: body}}
	if idempotencyKey != "" {
		options.Header = &generated.CreateCommentHeaders{IdempotencyKey: &idempotencyKey}
	}
	wire, callErr := apiClient.CreateCommentWithResponse(ctx, options)
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AddLabel attaches a label to the issue.
func (c *Client) AddLabel(ctx context.Context, projectID int64, ref, label, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.AddLabelWithResponse(ctx, &generated.AddLabelRequestOptions{PathParams: &generated.AddLabelPath{ProjectID: fmt.Sprint(projectID), Ref: ref}, Body: &generated.AddLabelBody{Actor: &actor, Label: label}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RemoveLabel sends actor in the query string because DELETE bodies are
// non-portable; the label is path-escaped to survive '/' and similar.
func (c *Client) RemoveLabel(ctx context.Context, projectID int64, ref, label, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.RemoveLabelWithResponse(ctx, &generated.RemoveLabelRequestOptions{PathParams: &generated.RemoveLabelPath{ProjectID: projectID, Ref: ref, Label: label}, Query: &generated.RemoveLabelQuery{Actor: &actor}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Assign sets the issue owner. Empty owner routes to /actions/unassign
// because the daemon's PATCH endpoint cannot represent the clear case
// (string vs null) and /actions/assign rejects empty owners with 400.
func (c *Client) Assign(ctx context.Context, projectID int64, ref, owner, actor string) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	var resp MutationResp
	if owner == "" {
		wire, callErr := apiClient.UnassignIssueWithResponse(ctx, &generated.UnassignIssueRequestOptions{PathParams: &generated.UnassignIssuePath{ProjectID: projectID, Ref: ref}, Body: &generated.UnassignIssueBody{Actor: &actor}})
		if wire == nil {
			return nil, callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp)
	} else {
		wire, callErr := apiClient.AssignIssueWithResponse(ctx, &generated.AssignIssueRequestOptions{PathParams: &generated.AssignIssuePath{ProjectID: projectID, Ref: ref}, Body: &generated.AssignIssueBody{Actor: &actor, Owner: owner}})
		if wire == nil {
			return nil, callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp)
	}
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ClaimTimedAssignmentTimeout bounds a timed claim. On a spoke the daemon
// forwards it to the hub for up to 15 s, since the TUI sends no request budget;
// this allows that forward plus response overhead.
const ClaimTimedAssignmentTimeout = 20 * time.Second

// ClaimTimedAssignment assigns the issue to actor for a bounded duration or
// renews actor's current timed assignment.
func (c *Client) ClaimTimedAssignment(
	ctx context.Context, projectID int64, ref, actor string, ttl time.Duration,
) (*MutationResp, error) {
	apiClient, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(tuiRequestDoer{client: c, timeout: ClaimTimedAssignmentTimeout}))
	if err != nil {
		return nil, err
	}
	ttlSeconds := int64(ttl / time.Second)
	wire, callErr := apiClient.ClaimIssueWithResponse(ctx, &generated.ClaimIssueRequestOptions{
		PathParams: &generated.ClaimIssuePath{ProjectID: projectID, Ref: ref},
		Body: &generated.ClaimIssueBody{
			Actor: &actor, TTLSeconds: &ttlSeconds,
		},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetPriority sends the issue's priority through /actions/priority. A
// nil priority clears the field. Mirrors Assign's pattern of routing
// the optional/clear case through the same endpoint with a nil body
// field; the daemon distinguishes set-vs-clear from the JSON shape.
func (c *Client) SetPriority(ctx context.Context, projectID int64, ref string, priority *int64, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.SetIssuePriorityWithResponse(ctx, &generated.SetIssuePriorityRequestOptions{PathParams: &generated.SetIssuePriorityPath{ProjectID: projectID, Ref: ref}, Body: &generated.SetIssuePriorityBody{Actor: &actor, Priority: priority}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetDates patches scheduled_on and deadline_on in one metadata request,
// guarded by If-Match on the revision the caller read. A nil value clears
// its key. A stale revision comes back as a 412 *APIError and writes nothing.
func (c *Client) SetDates(ctx context.Context, projectID int64, ref string, in DatesInput) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	patch := make(map[string]any, len(in.Set))
	for key, value := range in.Set {
		if value == nil {
			patch[key] = nil
		} else {
			patch[key] = *value
		}
	}
	etag := fmt.Sprintf(`"rev-%d"`, in.IfMatchRevision)
	wire, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: projectID, Ref: ref},
		Header:     &generated.PatchIssueMetadataHeaders{IfMatch: &etag},
		Body:       &generated.PatchIssueMetadataBody{Actor: &in.Actor, Patch: patch},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// moveSubtreeAPIVersion is the first daemon API that moves an issue together
// with its descendants; older daemons move only the selected issue and would
// ignore the difference. It also answers dry runs, so one check covers both.
const moveSubtreeAPIVersion = "0.35.0"

// MoveIssue moves an issue and its active descendants to another project, or
// previews that with DryRun. A move is guarded by If-Match on
// in.IfMatchRevision; a stale revision comes back as a 412 *APIError and moves
// nothing. A preview first checks the daemon is new enough to answer with the
// subtree, so an old daemon is refused before any move request is sent.
func (c *Client) MoveIssue(ctx context.Context, projectID int64, ref string, in MoveInput) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	if in.DryRun {
		if err := requireAPIVersion(ctx, apiClient, moveSubtreeAPIVersion,
			"moving an issue with its subtree requires daemon API "+moveSubtreeAPIVersion+" or newer"); err != nil {
			return nil, err
		}
	}
	options := &generated.MoveIssueRequestOptions{
		PathParams: &generated.MoveIssuePath{ProjectID: projectID, Ref: ref},
		Body:       &generated.MoveIssueBody{Actor: &in.Actor, ToProjectUID: in.ToProjectUID},
	}
	if in.DryRun {
		options.Body.DryRun = &in.DryRun
	}
	if in.IfMatchRevision != 0 {
		etag := fmt.Sprintf(`"rev-%d"`, in.IfMatchRevision)
		options.Header = &generated.MoveIssueHeaders{IfMatch: &etag}
	}
	wire, callErr := apiClient.MoveIssueWithResponse(ctx, options)
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	if rev, ok := strings.CutPrefix(strings.Trim(wire.HTTPResponse.Header.Get("ETag"), `"`), "rev-"); ok {
		_, _ = fmt.Sscan(rev, &resp.Revision)
	}
	return &resp, nil
}

// AddLink creates a typed link from this issue to body.ToRef. The
// daemon's CreateLinkRequest.Body is {actor, type, to_ref}; ToRef
// accepts a short_id, qualified short_id ("kata#abc4"), or a 26-char
// ULID. An Incoming link goes through addBlocker instead.
func (c *Client) AddLink(ctx context.Context, projectID int64, ref string, body LinkBody, actor string) (*MutationResp, error) {
	if body.Incoming {
		return c.addBlocker(ctx, projectID, ref, body.ToRef, actor)
	}

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	options := &generated.CreateLinkRequestOptions{PathParams: &generated.CreateLinkPath{ProjectID: projectID, Ref: ref}, Body: &generated.CreateLinkBody{Actor: &actor, Type: generated.CreateLinkRequestBodyType(body.Type), ToRef: body.ToRef, Replace: &body.Replace}}
	if body.IfMatchRevision != 0 {
		etag := recurrenceclient.ETag(body.IfMatchRevision)
		options.Header = &generated.CreateLinkHeaders{IfMatch: &etag}
	}
	wire, callErr := apiClient.CreateLinkWithResponse(ctx, options)
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// addBlocker records blocker as blocking ref. POST /links only points away
// from the URL issue, so this edits the issue's blocked_by links and reads back
// the created link, which undo removes by id.
func (c *Client) addBlocker(ctx context.Context, projectID int64, ref, blocker, actor string) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.EditIssueWithResponse(ctx, &generated.EditIssueRequestOptions{
		PathParams: &generated.EditIssuePath{ProjectID: fmt.Sprint(projectID), Ref: ref},
		Body: &generated.EditIssueBody{Actor: &actor,
			LinksDelta: &generated.LinksDelta{AddBlockedBy: []string{blocker}}},
	})
	if wire == nil {
		return nil, callErr
	}
	var edited struct {
		MutationResp
		Changes struct {
			BlockedByAdded []LinkPeer `json:"blocked_by_added"`
		} `json:"changes"`
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &edited); err != nil {
		return nil, err
	}
	resp, added := &edited.MutationResp, edited.Changes.BlockedByAdded
	if resp.Issue == nil || len(added) != 1 {
		return resp, nil
	}
	// The link is already written, so a failed read is not a failed add: the
	// response then names no link and undo reports that it cannot remove it.
	links, err := c.ListLinks(ctx, projectID, ref)
	if err != nil {
		return resp, nil
	}
	for _, link := range links {
		if link.Type == "blocks" && link.From.UID == added[0].UID && link.To.UID == resp.Issue.UID {
			resp.Link = &link
		}
	}
	return resp, nil
}

// RemoveLink deletes a link by id. actor rides the query string per the
// DELETE-body portability convention.
func (c *Client) RemoveLink(ctx context.Context, projectID int64, ref string, linkID int64, actor string) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.DeleteLinkWithResponse(ctx, &generated.DeleteLinkRequestOptions{PathParams: &generated.DeleteLinkPath{ProjectID: projectID, Ref: ref, LinkID: linkID}, Query: &generated.DeleteLinkQuery{Actor: actor}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ContentRevisionAPIVersion is the first daemon API that accepts
// expected_content_revision on an issue edit.
const ContentRevisionAPIVersion = "0.53.0"

// EditBody replaces issue.body via PATCH. v1 only supports body edits
// from the TUI; title edits would reuse the same endpoint. A non-nil
// expectedContentRevision is the content_revision the caller read the body
// at; the daemon refuses the write with 412 revision_conflict when a title
// or body edit has landed since. nil writes unconditionally, and so does a
// daemon older than ContentRevisionAPIVersion, which would reject the field.
// A daemon whose version cannot be read fails the save with a
// MutationPreflightError: the write is never sent without a guard the caller
// asked for, and nothing was written.
func (c *Client) EditBody(ctx context.Context, projectID int64, ref, body, actor string, expectedContentRevision *int64) (*MutationResp, error) {

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, &MutationPreflightError{err}
	}
	if expectedContentRevision != nil {
		requirement := "guarded body edits require daemon API " + ContentRevisionAPIVersion + " or newer"
		reported, err := daemonAPIVersion(ctx, apiClient, requirement)
		if err != nil {
			return nil, &MutationPreflightError{err}
		}
		if semver.Compare(reported, "v"+ContentRevisionAPIVersion) < 0 {
			expectedContentRevision = nil
		}
	}
	wire, callErr := apiClient.EditIssueWithResponse(ctx, &generated.EditIssueRequestOptions{PathParams: &generated.EditIssuePath{ProjectID: fmt.Sprint(projectID), Ref: ref}, Body: &generated.EditIssueBody{Actor: &actor, Body: &body, ExpectedContentRevision: expectedContentRevision}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResolveProject runs the §4.2 resolution flow against startPath.
//
// Wire shape is chosen client-side so the daemon never has to stat the
// client's filesystem (issue #35): {name, alias?} when .kata.toml is
// readable, {alias} for a git workspace without .kata.toml, and
// {start_path} as a legacy local-only fallback. When the daemon
// returns a canonical name that differs from the local .kata.toml, the
// client rewrites the file in place.
func (c *Client) ResolveProject(ctx context.Context, startPath string) (*ResolveResp, error) {
	return c.resolveProject(ctx, startPath, true)
}

// ErrPathFreeProjectNotInitialized reports a workspace with nothing that a daemon
// on another host could resolve to a project.
var ErrPathFreeProjectNotInitialized = errors.New("project not initialized in client workspace")

// ResolveProjectPathFree resolves only wire shapes that a daemon on another
// host can understand. Client filesystem paths, whether represented as
// start_path or a local:/// alias, never cross the wire.
func (c *Client) ResolveProjectPathFree(ctx context.Context, startPath string) (*ResolveResp, error) {
	return c.resolveProject(ctx, startPath, false)
}

func (c *Client) resolveProject(
	ctx context.Context,
	startPath string,
	allowStartPath bool,
) (*ResolveResp, error) {
	req, repair, err := buildResolveRequest(ctx, startPath)
	if err != nil {
		return nil, err
	}
	if !allowStartPath {
		if err := makeResolveRequestPathFree(req); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var payload generated.ResolveProjectBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, err
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ResolveProjectWithResponse(ctx, &generated.ResolveProjectRequestOptions{Body: &payload})
	if wire == nil {
		return nil, callErr
	}
	var resp ResolveResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	if repair != nil {
		if err := repair(resp.Project.Name); err != nil {
			return nil, err
		}
	}
	return &resp, nil
}

func makeResolveRequestPathFree(req map[string]any) error {
	if _, ok := req["start_path"]; ok {
		return ErrPathFreeProjectNotInitialized
	}
	rawAlias, ok := req["alias"]
	if !ok {
		return nil
	}
	alias, ok := rawAlias.(map[string]any)
	if !ok {
		return errors.New("build path-free resolve request: invalid alias")
	}
	switch alias["kind"] {
	case "git":
		return nil
	case "local":
		if name, ok := req["name"].(string); ok && name != "" {
			delete(req, "alias")
			return nil
		}
		return ErrPathFreeProjectNotInitialized
	default:
		return fmt.Errorf("build path-free resolve request: invalid alias kind %q", alias["kind"])
	}
}

// buildResolveRequest selects the resolve wire shape and returns an
// optional callback that rewrites .kata.toml when the daemon's
// canonical name differs from the local binding.
func buildResolveRequest(ctx context.Context, startPath string) (map[string]any, func(string) error, error) {
	disc, err := config.DiscoverPaths(startPath)
	if err != nil {
		// Path doesn't exist locally — pass through to start_path so
		// the daemon's not-initialized error surfaces uniformly, same
		// as the pre-12ced3a behavior. Permission and other stat
		// errors still propagate (they indicate a real problem the
		// user needs to know about).
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{"start_path": startPath}, nil, nil
		}
		return nil, nil, err
	}
	var tomlCfg *config.ProjectConfig
	if disc.WorkspaceRoot != "" {
		cfg, err := config.ReadProjectConfig(disc.WorkspaceRoot)
		switch {
		case err == nil:
			tomlCfg = cfg
		case errors.Is(err, config.ErrProjectConfigMissing):
			// no .kata.toml
		default:
			// Surface the parse error directly so the user sees the
			// fix-it message instead of a confusing daemon-side stat
			// failure under remote-client mode.
			return nil, nil, fmt.Errorf("read .kata.toml: %w", err)
		}
	}

	var alias *config.AliasInfo
	if disc.GitRoot != "" || disc.WorkspaceRoot != "" {
		info, derr := config.ComputeAliasIdentity(ctx, disc)
		switch {
		case derr == nil:
			alias = &info
		case tomlCfg == nil:
			return nil, nil, derr
		}
	}

	body := map[string]any{}
	if tomlCfg != nil && tomlCfg.Project.Name != "" {
		body["name"] = tomlCfg.Project.Name
		if alias != nil {
			body["alias"] = aliasInputBody(*alias)
		}
		workspaceRoot := disc.WorkspaceRoot
		current := tomlCfg.Project.Name
		repair := func(canonical string) error {
			if canonical == "" || canonical == current {
				return nil
			}
			if err := config.RepairProjectConfig(workspaceRoot, canonical); err != nil {
				return fmt.Errorf("rewrite .kata.toml: %w", err)
			}
			return nil
		}
		return body, repair, nil
	}

	if alias != nil {
		body["alias"] = aliasInputBody(*alias)
		return body, nil, nil
	}

	body["start_path"] = startPath
	return body, nil, nil
}

// aliasInputBody marshals a config.AliasInfo into the api.AliasInput
// wire shape (untyped map to keep the daemon-facing JSON local to
// this file).
func aliasInputBody(info config.AliasInfo) map[string]any {
	return map[string]any{
		"identity": info.Identity,
		"kind":     info.Kind,
	}
}

// ListLabels returns the per-label aggregate counts for projectID. The
// daemon's GET /api/v1/projects/{id}/labels endpoint backs the +
// suggestion menu; counts drive the "most-used first" sort.
func (c *Client) ListLabels(ctx context.Context, projectID int64) ([]LabelCount, error) {
	var resp struct {
		Labels []LabelCount `json:"labels"`
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ListLabelsWithResponse(ctx, &generated.ListLabelsRequestOptions{PathParams: &generated.ListLabelsPath{ProjectID: projectID}})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return resp.Labels, nil
}

// ListProjects returns the daemon's known projects.
func (c *Client) ListProjects(ctx context.Context) ([]ProjectSummary, error) {
	var resp struct {
		Projects []ProjectSummary `json:"projects"`
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ListProjectsWithResponse(ctx, nil)
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return resp.Projects, nil
}

// EnsureProject creates or returns a project by name on the target daemon.
func (c *Client) EnsureProject(ctx context.Context, name, actor string) (ProjectSummary, error) {
	var resp struct {
		Project ProjectSummary `json:"project"`
	}

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp.Project, err
	}
	wire, callErr := apiClient.InitProjectWithResponse(ctx, &generated.InitProjectRequestOptions{Body: &generated.InitProjectBody{Name: &name, Actor: &actor}})
	if wire == nil {
		return resp.Project, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp.Project, err
	}
	return resp.Project, nil
}

// FederationStatus returns redacted federation status for all local bindings.
func (c *Client) FederationStatus(ctx context.Context) (FederationStatusBody, error) {
	var resp FederationStatusBody
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.GetFederationStatusWithResponse(ctx, nil)
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

// EnableFederation enables federation metadata for an existing project.
func (c *Client) EnableFederation(ctx context.Context, projectID int64, actor string) (ProjectFederationMetadata, error) {
	var resp ProjectFederationMetadata

	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.EnableProjectFederationWithResponse(ctx, &generated.EnableProjectFederationRequestOptions{PathParams: &generated.EnableProjectFederationPath{ProjectID: projectID}, Body: &generated.EnableProjectFederationBody{Actor: &actor}})
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

// CreateFederationEnrollment creates a temporary hub enrollment token.
func (c *Client) CreateFederationEnrollment(ctx context.Context, body CreateFederationEnrollmentInput) (FederationEnrollment, error) {
	var resp FederationEnrollment
	encoded, err := json.Marshal(body)
	if err != nil {
		return resp, err
	}
	var payload generated.CreateFederationEnrollmentBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return resp, err
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.CreateFederationEnrollmentWithResponse(ctx, &generated.CreateFederationEnrollmentRequestOptions{Body: &payload})
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

// CreateFederationReplica joins or adopts a local project as a spoke.
func (c *Client) CreateFederationReplica(ctx context.Context, body CreateFederationReplicaInput) (FederationReplicaResult, error) {
	var resp FederationReplicaResult
	encoded, err := json.Marshal(body)
	if err != nil {
		return resp, err
	}
	var payload generated.CreateFederationReplicaBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return resp, err
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.CreateFederationReplicaWithResponse(ctx, &generated.CreateFederationReplicaRequestOptions{Body: &payload})
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

// ListFederationEnrollments lists the hub's federation transport grants. Used
// by the leave flow to find the active enrollments to revoke before teardown.
// Tokens are never returned by this endpoint.
func (c *Client) ListFederationEnrollments(ctx context.Context) ([]FederationEnrollment, error) {
	var resp struct {
		Enrollments []FederationEnrollment `json:"enrollments"`
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ListFederationEnrollmentsWithResponse(ctx)
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return resp.Enrollments, nil
}

// NameFederationSpoke sets a hub-local name, or clears it when name is empty.
func (c *Client) NameFederationSpoke(ctx context.Context, instanceUID, name string) (string, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return "", err
	}
	var result struct {
		SpokeName string `json:"spoke_name"`
	}
	if name == "" {
		wire, callErr := apiClient.ClearFederationSpokeNameWithResponse(ctx, &generated.ClearFederationSpokeNameRequestOptions{
			PathParams: &generated.ClearFederationSpokeNamePath{SpokeInstanceUID: instanceUID},
		})
		if wire == nil {
			return "", callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &result)
	} else {
		wire, callErr := apiClient.SetFederationSpokeNameWithResponse(ctx, &generated.SetFederationSpokeNameRequestOptions{
			PathParams: &generated.SetFederationSpokeNamePath{SpokeInstanceUID: instanceUID},
			Body:       &generated.SetFederationSpokeNameBody{Name: name},
		})
		if wire == nil {
			return "", callErr
		}
		err = decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &result)
	}
	return result.SpokeName, err
}

// RevokeFederationEnrollment revokes one hub enrollment by ID. Revocation is
// idempotent at the daemon; an already-revoked row still reports revoked.
func (c *Client) RevokeFederationEnrollment(ctx context.Context, enrollmentID int64) error {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return err
	}
	wire, callErr := apiClient.RevokeFederationEnrollmentWithResponse(ctx, &generated.RevokeFederationEnrollmentRequestOptions{PathParams: &generated.RevokeFederationEnrollmentPath{EnrollmentID: enrollmentID}})
	if wire == nil {
		return callErr
	}
	return decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, nil)
}

// FederationLeaveRequestTimeout leaves room for the daemon's own attempts to
// reach the hub.
const FederationLeaveRequestTimeout = 2*federationprovider.AttemptTimeout + 15*time.Second

// LeaveFederationReplica tears down a local spoke replica (detach or archive).
// This is the local-only daemon primitive; the hub revoke is composed by the
// caller before invoking it, mirroring the CLI leave orchestration.
func (c *Client) LeaveFederationReplica(ctx context.Context, projectID int64, body LeaveFederationReplicaInput) (LeaveFederationReplicaResult, error) {
	var resp LeaveFederationReplicaResult
	encoded, err := json.Marshal(body)
	if err != nil {
		return resp, err
	}
	var payload generated.LeaveFederationReplicaBody
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return resp, err
	}
	apiClient, err := generated.NewDefaultClient(c.BaseURL, runtime.WithHTTPClient(tuiRequestDoer{client: c, timeout: FederationLeaveRequestTimeout}))
	if err != nil {
		return resp, err
	}
	wire, callErr := apiClient.LeaveFederationReplicaWithResponse(ctx, &generated.LeaveFederationReplicaRequestOptions{PathParams: &generated.LeaveFederationReplicaPath{ProjectID: projectID}, Body: &payload})
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	return resp, nil
}

// ListProjectsWithStats returns every active project with per-project
// aggregates {open, closed, last_event_at} populated. Used by the
// projects view. Spec §7.3.
func (c *Client) ListProjectsWithStats(ctx context.Context) ([]ProjectSummaryWithStats, error) {
	var resp struct {
		Projects []ProjectSummaryWithStats `json:"projects"`
	}
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ListProjectsWithResponse(ctx, &generated.ListProjectsRequestOptions{Query: &generated.ListProjectsQuery{Include: new("stats")}})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	if resp.Projects == nil {
		resp.Projects = []ProjectSummaryWithStats{}
	}
	return resp.Projects, nil
}

// ListComments and ListLinks route through GET /issues/{ref} because
// the daemon embeds both slices there. Events use issue-filtered polling.
func (c *Client) ListComments(
	ctx context.Context, projectID int64, ref string,
) ([]CommentEntry, error) {
	body, err := c.showIssue(ctx, projectID, ref)
	if err != nil {
		return nil, err
	}
	return body.Comments, nil
}

// ListEvents paginates history filtered by the daemon before the page limit.
// Every page must acknowledge the resolved issue UID; otherwise an older daemon
// could silently ignore the query and download the entire project history.
// Filtered history never resets; an unexpected reset is an error rather than
// a partial history presented as complete.
func (c *Client) ListEvents(ctx context.Context, projectID int64, ref string) ([]EventLogEntry, error) {
	events, _, err := c.listIssueEvents(ctx, projectID, ref, false)
	return events, err
}

// listIssueEvents reads one issue's whole history. With effectiveClose it also
// returns the UID of the close event the daemon folds as effective, "" while
// the issue is open.
func (c *Client) listIssueEvents(ctx context.Context, projectID int64, ref string, effectiveClose bool) ([]EventLogEntry, string, error) {
	subjectUID := ""
	if parsed, err := shortid.Parse(ref); err == nil {
		subjectUID = parsed.ULID
	}
	var out []EventLogEntry
	closeUID := ""
	afterID := int64(0)
	for {
		resp, err := c.listEventsPage(ctx, projectID, afterID, ref, effectiveClose && afterID == 0)
		if err != nil {
			return nil, "", err
		}
		if !katauid.Valid(resp.IssueUID) || (subjectUID != "" && resp.IssueUID != subjectUID) {
			return nil, "", fmt.Errorf("issue-filtered event history was not acknowledged for this issue; upgrade the daemon and retry")
		}
		subjectUID = resp.IssueUID
		if resp.ResetRequired {
			return nil, "", fmt.Errorf("issue history changed while loading; retry")
		}
		if afterID == 0 {
			closeUID = resp.EffectiveCloseEventUID
			if effectiveClose && closeUID == "" {
				// An open issue has no effective close to find.
				return nil, "", nil
			}
		}
		for _, e := range resp.Events {
			if e.IssueUID == subjectUID {
				out = append(out, e)
				if effectiveClose && e.UID == closeUID {
					return out, closeUID, nil
				}
			}
		}
		if len(resp.Events) == 0 || resp.NextAfterID <= afterID {
			return out, closeUID, nil
		}
		afterID = resp.NextAfterID
	}
}

// A poll beyond the event head returns the daemon's durable reset cursor
// without reading history. If the probe fails, replay from zero as usual.
func (c *Client) CurrentEventID(ctx context.Context) int64 {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return 0
	}
	// The generated query encoder passes integers through float64.
	const maxExactCursor int64 = 1<<53 - 1
	resp, err := apiClient.PollEventsWithResponse(ctx, &generated.PollEventsRequestOptions{
		Query: &generated.PollEventsQuery{AfterID: new(maxExactCursor)},
	})
	if err != nil || resp.JSON200 == nil || !resp.JSON200.ResetRequired {
		return 0
	}
	return resp.JSON200.NextAfterID
}

type eventsPageResp struct {
	IssueUID               string          `json:"-"`
	EffectiveCloseEventUID string          `json:"effective_close_event_uid,omitempty"`
	Events                 []EventLogEntry `json:"events"`
	NextAfterID            int64           `json:"next_after_id"`
	ResetRequired          bool            `json:"reset_required"`
	ResetAfterID           int64           `json:"reset_after_id,omitzero"`
}

func (c *Client) listEventsPage(ctx context.Context, projectID, afterID int64, ref string, effectiveClose bool) (eventsPageResp, error) {
	var resp eventsPageResp
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return resp, err
	}
	params := &generated.PollProjectEventsQuery{Limit: new(int64(1000)), Issue: &ref}
	if afterID > 0 {
		params.AfterID = &afterID
	}
	if effectiveClose {
		params.IncludeEffectiveCloseEventUID = &effectiveClose
	}
	wire, callErr := apiClient.PollProjectEventsWithResponse(ctx, &generated.PollProjectEventsRequestOptions{PathParams: &generated.PollProjectEventsPath{ProjectID: projectID}, Query: params})
	if wire == nil {
		return resp, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return resp, err
	}
	resp.IssueUID = wire.HTTPResponse.Header.Get("X-Kata-Events-Issue-UID")
	return resp, nil
}

// ListLinks returns the links tab data for one issue.
func (c *Client) ListLinks(ctx context.Context, projectID int64, ref string) ([]LinkEntry, error) {
	body, err := c.showIssue(ctx, projectID, ref)
	if err != nil {
		return nil, err
	}
	return body.Links, nil
}

func (c *Client) showIssue(ctx context.Context, projectID int64, ref string) (*ShowIssueBody, error) {
	var resp ShowIssueBody
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.ShowIssueWithResponse(ctx, &generated.ShowIssueRequestOptions{PathParams: &generated.ShowIssuePath{ProjectID: projectID, Ref: ref}})
	if wire == nil {
		return nil, callErr
	}
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	// Lift the sibling labels slice onto resp.Issue.Labels so detail
	// rendering reads a single field. Sort alphabetically so the wire
	// order (insertion-order from the daemon) doesn't bleed into the
	// chip rendering — list-row decode produces sorted labels too,
	// so the detail and list paths agree.
	if len(resp.Labels) > 0 {
		labels := make([]string, len(resp.Labels))
		for i, lbl := range resp.Labels {
			labels[i] = lbl.Label
		}
		sort.Strings(labels)
		resp.Issue.Labels = labels
	}
	for i := range resp.Children {
		sort.Strings(resp.Children[i].Labels)
	}
	return &resp, nil
}

// HTTPClient returns the current HTTP client. A reconnect replaces it.
func (c *Client) HTTPClient() *http.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.hc
}

// SetHTTPClient replaces the HTTP client and forgets the daemon's API version.
func (c *Client) SetHTTPClient(hc *http.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hc = hc
	c.apiVersion = ""
}

// SetReconnect sets how the client reconnects after a transport failure. Nil
// turns reconnecting off.
func (c *Client) SetReconnect(fn func(context.Context) (*http.Client, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocalHTTPClient = fn
}

// Reconnect returns the function that SetReconnect set.
func (c *Client) Reconnect() func(context.Context) (*http.Client, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.refreshLocalHTTPClient
}

// retryLocalTransportFailure refreshes the local daemon client after a
// transport failure and replays an idempotent request. A streaming replay runs
// without the client's overall timeout, which would cut off a long body.
func (c *Client) retryLocalTransportFailure(ctx context.Context, original *http.Request, err error, streaming bool) (*http.Response, error) {
	method, path := original.Method, original.URL.RequestURI()
	refresh := c.Reconnect()
	canReplay := CanRetryLocalTransport(method, map[string]string{"Idempotency-Key": original.Header.Get("Idempotency-Key")})
	phase := "request failed"
	if c.BaseURL == clientpkg.UnixBase && refresh != nil && ctx.Err() == nil {
		if canReplay {
			phase = "request failed; retrying local daemon"
		} else {
			phase = "request failed; retry skipped for non-idempotent request"
		}
	}
	c.logTUIClientTransport(phase, method, path, c.BaseURL, err)
	if c.BaseURL != clientpkg.UnixBase || refresh == nil || ctx.Err() != nil {
		return nil, transportError(method, path, c.BaseURL, err)
	}
	hc, refreshErr := refresh(ctx)
	if refreshErr != nil {
		c.logTUIClientTransport("retry refresh failed", method, path, c.BaseURL, refreshErr)
		return nil, transportError(method, path, c.BaseURL, err)
	}
	c.SetHTTPClient(hc)
	if !canReplay {
		return nil, transportError(method, path, c.BaseURL, err)
	}
	req := original.Clone(ctx)
	if original.GetBody != nil {
		var reqErr error
		req.Body, reqErr = original.GetBody()
		if reqErr != nil {
			return nil, reqErr
		}
	}
	if streaming {
		long := *hc
		long.Timeout = 0
		hc = &long
	}
	resp, retryErr := hc.Do(req) //nolint:gosec // G704: c.base built from our own daemon discovery
	if retryErr != nil {
		c.logTUIClientTransport("retry failed", method, path, c.BaseURL, retryErr)
		return nil, transportError(method, path, c.BaseURL, retryErr)
	}
	c.logTUIClientTransport("retry succeeded", method, path, c.BaseURL, nil)
	return resp, nil
}

// CanRetryLocalTransport reports whether a request is safe to send twice.
func CanRetryLocalTransport(method string, headers map[string]string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Idempotency-Key") && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func transportError(method, path, base string, err error) error {
	if base == clientpkg.UnixBase {
		return fmt.Errorf("%s %s: local kata daemon connection failed: %s",
			method, path, sanitizeLocalDaemonError(err))
	}
	return fmt.Errorf("%s %s: %w", method, path, err)
}

func sanitizeLocalDaemonError(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), clientpkg.UnixBase, "local daemon")
}

type tuiClientTransportLogEntry struct {
	Time   string `json:"time"`
	Phase  string `json:"phase"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Base   string `json:"base"`
	Error  string `json:"error,omitempty"`
}

func (c *Client) logTUIClientTransport(phase, method, path, base string, err error) {
	logPathFn := c.tuiClientLogPath
	if logPathFn == nil {
		logPathFn = defaultTUIClientLogPath
	}
	logPath, pathErr := logPathFn()
	if pathErr != nil || logPath == "" {
		return
	}
	if mkErr := os.MkdirAll(filepath.Dir(logPath), 0o700); mkErr != nil {
		return
	}
	//nolint:gosec // logPath is the fixed tui.log under config.RuntimeDir().
	f, openErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if openErr != nil {
		return
	}
	defer func() { _ = f.Close() }()
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	entry, marshalErr := json.Marshal(tuiClientTransportLogEntry{
		Time:   time.Now().UTC().Format(time.RFC3339Nano),
		Phase:  phase,
		Method: method,
		Path:   path,
		Base:   redactURLUserinfo(base),
		Error:  errText,
	})
	if marshalErr != nil {
		return
	}
	_, _ = f.Write(append(entry, '\n'))
}

func redactURLUserinfo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.User("***")
	return u.String()
}

func decodeError(body []byte, status int, method, path string) error {
	var env struct {
		Status int `json:"status"`
		Error  struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Hint    string         `json:"hint"`
			Data    jsontext.Value `json:"data"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	return &APIError{
		Method:  method,
		Path:    path,
		Status:  status,
		Code:    env.Error.Code,
		Message: env.Error.Message,
		Hint:    env.Error.Hint,
		Data:    env.Error.Data,
	}
}

// MutationPreflightError identifies a failure before a write request was sent.
type MutationPreflightError struct{ error }

// NewMutationPreflightError marks err as a failure before the write request.
func NewMutationPreflightError(err error) *MutationPreflightError {
	return &MutationPreflightError{err}
}

func (e *MutationPreflightError) Unwrap() error { return e.error }

// CheckDateFilter verifies that list rows include resolved planning dates.
func (c *Client) CheckDateFilter(ctx context.Context) error {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return err
	}
	return requireAPIVersion(ctx, apiClient, "0.36.0", "date filters require daemon API 0.36.0 or newer")
}

func requireAPIVersion(ctx context.Context, apiClient *generated.Client, minimum, requirement string) error {
	reported, err := daemonAPIVersion(ctx, apiClient, requirement)
	if err != nil {
		return err
	}
	if semver.Compare(reported, "v"+minimum) < 0 {
		return APIVersionError{Requirement: requirement}
	}
	return nil
}

// APIVersionError reports a daemon older than an operation requires, as
// distinct from a failed version check.
type APIVersionError struct{ Requirement string }

func (e APIVersionError) Error() string { return e.Requirement + "; upgrade the daemon" }

// daemonAPIVersion returns the daemon's API schema version as a semver
// string with the "v" prefix. It errors, naming requirement, when the health
// probe fails or reports no valid version.
func daemonAPIVersion(ctx context.Context, apiClient *generated.Client, requirement string) (string, error) {
	health, err := apiClient.Health(ctx)
	if err != nil {
		return "", fmt.Errorf("%s: %w", requirement, err)
	}
	reported := ""
	if health.APISchemaVersion != nil {
		reported = *health.APISchemaVersion
	}
	if !semver.IsValid("v" + reported) {
		return "", APIVersionError{Requirement: requirement}
	}
	return "v" + reported, nil
}

// AddCommentReply sends an attributed typed reply with a retry-stable key.
func (c *Client) AddCommentReply(ctx context.Context, projectID int64, ref, body, actor, target, kind string, force bool, key string) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, &MutationPreflightError{err}
	}
	if err := requireAPIVersion(ctx, apiClient, "0.28.0", "typed replies require daemon API 0.28.0 or newer"); err != nil {
		return nil, &MutationPreflightError{err}
	}
	replyKind := generated.CommentRequestBodyKind(kind)
	wire, callErr := apiClient.CreateCommentWithResponse(ctx, &generated.CreateCommentRequestOptions{PathParams: &generated.CreateCommentPath{ProjectID: fmt.Sprint(projectID), Ref: ref}, Body: &generated.CreateCommentBody{Actor: &actor, Body: body, ReplyTo: &target, Kind: &replyKind, Force: &force}, Header: &generated.CreateCommentHeaders{IdempotencyKey: &key}})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReportOutcome sends only the fixed outcome properties.
func (c *Client) ReportOutcome(ctx context.Context, event, kind string) error {
	properties := map[string]any{"surface": "tui"}
	if kind != "" {
		properties["kind"] = kind
	}
	return c.ReportUsage(ctx, event, properties)
}

// DeleteIssue soft-deletes the issue. The daemon only accepts the delete when
// X-Kata-Confirm reads "DELETE <project>#<short_id>"; qualifiedID is that
// "<project>#<short_id>".
func (c *Client) DeleteIssue(ctx context.Context, projectID int64, ref, qualifiedID, actor string) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	confirm := "DELETE " + qualifiedID
	wire, callErr := apiClient.DeleteIssueWithResponse(ctx, &generated.DeleteIssueRequestOptions{
		PathParams: &generated.DeleteIssuePath{ProjectID: projectID, Ref: ref},
		Body:       &generated.DeleteIssueBody{Actor: actor},
		Header:     &generated.DeleteIssueHeaders{XKataConfirm: &confirm},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RestoreIssue clears a soft delete. The daemon answers changed=false when the
// issue is not deleted.
func (c *Client) RestoreIssue(ctx context.Context, projectID int64, ref, actor string) (*MutationResp, error) {
	apiClient, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}
	wire, callErr := apiClient.RestoreIssueWithResponse(ctx, &generated.RestoreIssueRequestOptions{
		PathParams: &generated.RestoreIssuePath{ProjectID: projectID, Ref: ref},
		Body:       &generated.RestoreIssueBody{Actor: actor},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
