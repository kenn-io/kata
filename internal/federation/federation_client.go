package federation

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/httpurl"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/kata/internal/api"
	clientpkg "go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/pkg/client/generated"
)

var errRelayCrossProjectLinks = errors.New("hub relay cross-project links refusal")

// HubStatusError reports a non-2xx response from the configured hub.
type HubStatusError struct {
	relayCrossProjectLinks bool
	Path                   string
	StatusCode             int
	Body                   string
	// RetryAfter is the hub's Retry-After hint, or zero when it sent none.
	RetryAfter time.Duration
}

// Is classifies the canonical refusal even through joined sync errors.
func (e *HubStatusError) Is(target error) bool {
	return target == errRelayCrossProjectLinks && e.relayCrossProjectLinks
}

// HTTPStatus exposes the hub response code to outcome classification.
func (e *HubStatusError) HTTPStatus() int { return e.StatusCode }

// HTTPBody returns the hub's refusal body.
func (e *HubStatusError) HTTPBody() string { return e.Body }

// HTTPRetryAfter returns the hub's retry delay.
func (e *HubStatusError) HTTPRetryAfter() time.Duration { return e.RetryAfter }

func (e *HubStatusError) Error() string {
	if e.StatusCode == http.StatusRequestEntityTooLarge {
		if _, body, ok := api.ParsePrefixedErrorEnvelope(e.Body); !ok || body.Code == "" {
			return fmt.Sprintf("hub %s returned 413: request body too large; a proxy or server refused the request size (raise its request body size limit, such as nginx client_max_body_size)", e.Path)
		}
	}
	return fmt.Sprintf("hub %s returned %d: %s", e.Path, e.StatusCode, e.Body)
}

// Client is the outbound hub client used by pull replication.
type Client struct {
	baseURL     string
	certificate string
	client      *http.Client
	// credentialDigest identifies the bearer and its TLS trust for held polls.
	credentialDigest [sha256.Size]byte
}

// HTTPClient returns the transport used for hub requests.
func (c *Client) HTTPClient() *http.Client { return c.client }

// NewClient builds a bearer-pinned HTTP client for a trusted hub.
func NewClient(ctx context.Context, baseURL string, token string, opts clientpkg.Opts) (*Client, error) {
	canonicalBaseURL, err := httpurl.CanonicalHTTPBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	var c *http.Client
	if opts.FederationCertificate != "" {
		transport, pinErr := config.CertificateTransport(canonicalBaseURL, opts.FederationCertificate)
		if pinErr != nil {
			return nil, pinErr
		}
		c, err = clientpkg.NewHTTPClientForTarget(ctx, canonicalBaseURL, clientpkg.TargetAuth{Transport: transport, Token: token}, opts)
	} else {
		c, err = clientpkg.NewHTTPClientWithBearer(ctx, canonicalBaseURL, token, opts)
	}
	if err != nil {
		return nil, err
	}
	if opts.FederationSigning != nil {
		if err := federationsigning.ConfigureClient(c, canonicalBaseURL, token, *opts.FederationSigning); err != nil {
			return nil, err
		}
	}
	return &Client{
		baseURL:          canonicalBaseURL,
		certificate:      opts.FederationCertificate,
		client:           c,
		credentialDigest: sha256.Sum256([]byte(token + "\x00" + opts.FederationCertificate)),
	}, nil
}

// PollProjectEvents fetches hub project events strictly after afterID.
func (c *Client) PollProjectEvents(
	ctx context.Context, hubProjectID, afterID int64, limit int,
) (api.PollEventsBody, error) {
	body, _, err := c.pollProjectEvents(ctx, hubProjectID, "", afterID, limit, 0)
	return body, err
}

// PollIssueEvents reads retained history for an issue currently owned by the
// authenticated hub project, independently of that project's polling cursor.
func (c *Client) PollIssueEvents(ctx context.Context, hubProjectID int64, issueUID string, afterID int64, limit int) (api.PollEventsBody, error) {
	body, _, err := c.pollProjectEvents(ctx, hubProjectID, issueUID, afterID, limit, 0)
	return body, err
}

// hubPollAdvertisement is what a hub says about the polls it can hold: the
// longest wait, zero when it holds none, and how many projects one watch may
// name, zero when it takes no watches.
type hubPollAdvertisement struct {
	wait     time.Duration
	watchMax int
}

func parseHubPollAdvertisement(header http.Header) hubPollAdvertisement {
	var out hubPollAdvertisement
	if seconds, err := strconv.Atoi(header.Get(federationPollWaitMaxHeader)); err == nil && seconds > 0 {
		out.wait = time.Duration(seconds) * time.Second
	}
	if projects, err := strconv.Atoi(header.Get(federationWatchMaxHeader)); err == nil && projects > 0 {
		out.watchMax = projects
	}
	return out
}

// pollProjectEvents polls hub project events strictly after afterID. A
// positive wait asks the hub to hold a caught-up poll for up to that long. The
// result reports what the hub advertises about held polls and watches.
func (c *Client) pollProjectEvents(
	ctx context.Context, hubProjectID int64, issueUID string, afterID int64, limit int, wait time.Duration,
) (api.PollEventsBody, hubPollAdvertisement, error) {
	httpClient := c.client
	if wait > 0 {
		httpClient = noRedirects(httpClient)
	}
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{httpClient}))
	if err != nil {
		return api.PollEventsBody{}, hubPollAdvertisement{}, err
	}
	query := &generated.PollFederationProjectEventsQuery{AfterID: &afterID}
	if issueUID != "" {
		query.IssueUID = &issueUID
	}
	if limit > 0 {
		query.Limit = new(int64(limit))
	}
	if wait > 0 {
		query.Wait = new(int64(wait / time.Second))
	}
	response, callErr := apiClient.PollFederationProjectEventsWithResponse(ctx, &generated.PollFederationProjectEventsRequestOptions{PathParams: &generated.PollFederationProjectEventsPath{ProjectID: hubProjectID}, Query: query})
	var body api.PollEventsBody
	if response == nil {
		return body, hubPollAdvertisement{}, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &body)
	if body.Events == nil {
		body.Events = []api.EventEnvelope{}
	}
	if err != nil {
		return body, hubPollAdvertisement{}, err
	}
	return body, parseHubPollAdvertisement(response.HTTPResponse.Header), nil
}

// watchProjectEvents holds one request at the hub for hubProjectID, which this
// client's bearer authorizes, and for each of others, which its own token
// authorizes. The hub answers with the projects that have work after their
// cursors, or with none when the wait ends.
func (c *Client) watchProjectEvents(
	ctx context.Context, hubProjectID, afterID int64, others []generated.FederationWatchProject, wait time.Duration,
) (api.FederationWatchEventsBody, hubPollAdvertisement, error) {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{noRedirects(c.client)}))
	if err != nil {
		return api.FederationWatchEventsBody{}, hubPollAdvertisement{}, err
	}
	waitSeconds := int64(wait / time.Second)
	response, callErr := apiClient.WatchFederationProjectEventsWithResponse(ctx, &generated.WatchFederationProjectEventsRequestOptions{
		PathParams: &generated.WatchFederationProjectEventsPath{ProjectID: hubProjectID},
		Query:      &generated.WatchFederationProjectEventsQuery{Wait: &waitSeconds},
		Body:       &generated.WatchFederationProjectEventsBody{AfterID: afterID, Projects: others},
	})
	var body api.FederationWatchEventsBody
	if response == nil {
		return body, hubPollAdvertisement{}, callErr
	}
	if err := decodeReplicationResponse(response.HTTPResponse, response.Body, &body); err != nil {
		return body, hubPollAdvertisement{}, err
	}
	return body, parseHubPollAdvertisement(response.HTTPResponse.Header), nil
}

// IngestProjectEvents pushes local spoke events into the hub transport
// endpoint.
func (c *Client) IngestProjectEvents(
	ctx context.Context,
	hubProjectID int64,
	events []api.FederationIngestEventEnvelope,
) (api.FederationIngestEventsBody, error) {
	return c.IngestProjectEventsWithOptions(ctx, hubProjectID, events, IngestProjectEventsOptions{})
}

// IngestProjectEventsOptions carries optional metadata for federation ingest.
type IngestProjectEventsOptions struct {
	MoveSourceTokens           map[string]string
	AdoptionBaseline           string
	AdoptionBaselineEndEventID int64
	PartialNotEnrolled         bool
}

// IngestProjectEventsWithOptions pushes local spoke events with optional
// transport metadata used by chunked adoption baselines.
func (c *Client) IngestProjectEventsWithOptions(
	ctx context.Context,
	hubProjectID int64,
	events []api.FederationIngestEventEnvelope,
	opts IngestProjectEventsOptions,
) (api.FederationIngestEventsBody, error) {
	httpClient := c.client
	if len(opts.MoveSourceTokens) > 0 {
		// Supplemental credentials belong to this mount. A redirect can name a
		// different mount on the same origin and can replay the request body.
		httpClient = noRedirects(httpClient)
	}
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{httpClient}))
	if err != nil {
		return api.FederationIngestEventsBody{}, err
	}
	// Schema30 accepts every pre-cron envelope supported here. Database
	// schema versions are not feature negotiation: ordinary traffic remains
	// compatible, while cron publication requires positive hub support and
	// reply-bearing comments require a hub that understands replies.
	schemaVersion := 30
	requiredFeatures := ""
	for _, event := range events {
		version, required, err := db.FederationEventPayloadWireVersion(event.Type, event.Payload)
		if err != nil {
			return api.FederationIngestEventsBody{}, err
		}
		schemaVersion = max(schemaVersion, version)
		if required != "" {
			requiredFeatures = db.MergeEventFeatures(requiredFeatures, required)
		}
	}
	if requiredFeatures != "" {
		_, supported, err := c.projectFederationFeatures(ctx, hubProjectID)
		if err != nil {
			return api.FederationIngestEventsBody{}, err
		}
		if err := db.RequireEventFeatures(supported, requiredFeatures); err != nil {
			return api.FederationIngestEventsBody{}, fmt.Errorf("%w: %w", errFederationPushAwaitsHubUpgrade, err)
		}
	}
	data, err := json.Marshal(api.FederationIngestEventsRequestBody{
		SchemaVersion: schemaVersion, AdoptionBaseline: opts.AdoptionBaseline,
		AdoptionBaselineEndEventID: opts.AdoptionBaselineEndEventID, Events: events, MoveSourceTokens: opts.MoveSourceTokens,
	})
	if err != nil {
		return api.FederationIngestEventsBody{}, err
	}
	var payload generated.IngestFederationProjectEventsBody
	if err := json.Unmarshal(data, &payload); err != nil {
		return api.FederationIngestEventsBody{}, err
	}
	var query *generated.IngestFederationProjectEventsQuery
	if opts.PartialNotEnrolled {
		query = &generated.IngestFederationProjectEventsQuery{PartialNotEnrolled: new(true)}
	}
	response, callErr := apiClient.IngestFederationProjectEventsWithResponse(ctx, &generated.IngestFederationProjectEventsRequestOptions{
		PathParams: &generated.IngestFederationProjectEventsPath{ProjectID: hubProjectID},
		Query:      query,
		Body:       &payload,
	})
	var body api.FederationIngestEventsBody
	if response == nil {
		return body, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &body)
	return body, err
}

// ProjectFederation fetches the hub metadata needed to bind a spoke replica.
func (c *Client) ProjectFederation(ctx context.Context, hubProjectID int64) (api.ProjectFederationBody, error) {
	body, _, err := c.projectFederationFeatures(ctx, hubProjectID)
	return body, err
}
func (c *Client) projectFederationFeatures(ctx context.Context, hubProjectID int64) (api.ProjectFederationBody, string, error) {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return api.ProjectFederationBody{}, "", err
	}
	response, callErr := apiClient.GetFederationProjectMetadataWithResponse(ctx, &generated.GetFederationProjectMetadataRequestOptions{PathParams: &generated.GetFederationProjectMetadataPath{ProjectID: hubProjectID}})
	var body api.ProjectFederationBody
	if response == nil {
		return body, "", callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &body)
	return body, response.HTTPResponse.Header.Get(db.EventFeaturesHeader), err
}

// OfferRootKeyTransitions returns signed rotations to a restored root.
func (c *Client) OfferRootKeyTransitions(ctx context.Context, projectID int64, transitions []db.RootKeyTransition) error {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return err
	}
	raw, err := json.Marshal(struct {
		Transitions []db.RootKeyTransition `json:"transitions"`
	}{transitions})
	if err != nil {
		return err
	}
	var body generated.RelayRootKeyTransitionsBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	_, err = apiClient.RelayRootKeyTransitionsWithResponse(ctx, &generated.RelayRootKeyTransitionsRequestOptions{PathParams: &generated.RelayRootKeyTransitionsPath{ProjectID: projectID}, Body: &body})
	return err
}

// RelayReset retrieves a retained root-signed checkpoint through the same
// origin-pinned enrollment credential as ordinary relay delivery.
func (c *Client) RelayReset(ctx context.Context, projectID int64, epoch int64, minRootEpoch ...int64) (db.RelayResetCheckpoint, error) {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return db.RelayResetCheckpoint{}, err
	}
	options := &generated.GetRelayResetRequestOptions{PathParams: &generated.GetRelayResetPath{ProjectID: projectID}}
	var query generated.GetRelayResetQuery
	hasQuery := false
	if epoch > 0 {
		query.Epoch = &epoch
		hasQuery = true
	}
	if len(minRootEpoch) > 0 && minRootEpoch[0] > 0 {
		query.MinRootEpoch = &minRootEpoch[0]
		hasQuery = true
	}
	if hasQuery {
		options.Query = &query
	}
	response, callErr := apiClient.GetRelayResetWithResponse(ctx, options)
	var checkpoint db.RelayResetCheckpoint
	if response == nil {
		return checkpoint, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &checkpoint)
	return checkpoint, err
}

// OfferRelayDeliveries polls the existing enrolled connection. Offers retain
// their identity until the receiver commits and acknowledges their prefix.
func (c *Client) OfferRelayDeliveries(ctx context.Context, projectID int64, stream string, limit int, epoch ...int64) (db.RelayBatch, error) {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return db.RelayBatch{}, err
	}
	queryStream := generated.OfferRelayDeliveriesQueryStream(stream)
	queryLimit := int64(limit)
	query := &generated.OfferRelayDeliveriesQuery{Stream: &queryStream, Limit: &queryLimit}
	if len(epoch) > 0 {
		query.Epoch = &epoch[0]
	}
	response, callErr := apiClient.OfferRelayDeliveriesWithResponse(ctx, &generated.OfferRelayDeliveriesRequestOptions{PathParams: &generated.OfferRelayDeliveriesPath{ProjectID: projectID}, Query: query})
	var batch db.RelayBatch
	if response == nil {
		return batch, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &batch)
	return batch, err
}

// AcceptRelayDeliveries submits an authenticated hop batch and returns its accepted prefix.
func (c *Client) AcceptRelayDeliveries(ctx context.Context, projectID int64, batch db.RelayBatch) (db.RelayAcceptance, error) {
	required, err := db.RelayBatchRequiredFeatures(batch)
	if err != nil {
		return db.RelayAcceptance{}, err
	}
	if required != "" {
		_, supported, err := c.projectFederationFeatures(ctx, projectID)
		if err != nil {
			return db.RelayAcceptance{}, err
		}
		if err := db.RequireEventFeatures(supported, required); err != nil {
			return db.RelayAcceptance{}, err
		}
	}
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return db.RelayAcceptance{}, err
	}
	raw, err := json.Marshal(batch)
	if err != nil {
		return db.RelayAcceptance{}, err
	}
	var payload generated.AcceptRelayDeliveriesBody
	if err = json.Unmarshal(raw, &payload); err != nil {
		return db.RelayAcceptance{}, err
	}
	response, callErr := apiClient.AcceptRelayDeliveriesWithResponse(ctx, &generated.AcceptRelayDeliveriesRequestOptions{PathParams: &generated.AcceptRelayDeliveriesPath{ProjectID: projectID}, Body: &payload})
	var accepted db.RelayAcceptance
	if response == nil {
		return accepted, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &accepted)
	return accepted, err
}

// DownloadRelayArtifacts requests complete misses from the same origin-pinned
// relay route. The sender resolves each digest against its emitted epoch.
func (c *Client) DownloadRelayArtifacts(ctx context.Context, projectID, epoch int64, digests []string) (db.RelayBatch, error) {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return db.RelayBatch{}, err
	}
	stream := generated.OfferRelayDeliveriesQueryStream(db.RelayStreamArtifact)
	response, callErr := apiClient.OfferRelayDeliveriesWithResponse(ctx, &generated.OfferRelayDeliveriesRequestOptions{PathParams: &generated.OfferRelayDeliveriesPath{ProjectID: projectID}, Query: &generated.OfferRelayDeliveriesQuery{Stream: &stream, ArtifactDigest: digests, Epoch: &epoch}})
	var batch db.RelayBatch
	if response == nil {
		return batch, callErr
	}
	err = decodeReplicationResponse(response.HTTPResponse, response.Body, &batch)
	if err == nil && (batch.Stream != db.RelayStreamArtifact || len(batch.Envelopes) != 0 || len(batch.Artifacts) != len(digests)) {
		return db.RelayBatch{}, db.ErrFederationIngestValidation
	}
	return batch, err
}

// AckRelayDeliveries acknowledges an exact emitted prefix for the authenticated hop.
func (c *Client) AckRelayDeliveries(ctx context.Context, projectID, epoch int64, stream string, accepted db.RelayAcceptance) error {
	apiClient, err := generated.NewDefaultClient(c.baseURL, runtime.WithHTTPClient(replicationDoer{c.client}))
	if err != nil {
		return err
	}
	payload := generated.AckRelayDeliveriesBody{Epoch: epoch, Stream: generated.RelayAckRequestBodyStream(stream), Through: accepted.Through, Digest: accepted.Digest}
	response, callErr := apiClient.AckRelayDeliveriesWithResponse(ctx, &generated.AckRelayDeliveriesRequestOptions{PathParams: &generated.AckRelayDeliveriesPath{ProjectID: projectID}, Body: &payload})
	if response == nil {
		return callErr
	}
	var body api.RelayAckResponse
	if err = decodeReplicationResponse(response.HTTPResponse, response.Body, &body.Body); err != nil {
		return err
	}
	if !body.Body.Acknowledged {
		return fmt.Errorf("relay acknowledgement was not retained")
	}
	return nil
}

// Keep the replication error body bounded before the generated runtime reads it.
type replicationDoer struct{ client *http.Client }

type replicationBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b replicationBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && b.ctx.Err() == nil {
		return n, fmt.Errorf("%w: %w", errIncompleteHubResponse, err)
	}
	return n, err
}

func (d replicationDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	req.Header.Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { sent.Store(true) },
		GotFirstResponseByte: func() { sent.Store(false) },
	}
	resp, err := d.client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace))) //nolint:gosec // G704: generated replication routes use the explicitly configured trusted federation hub.
	if err != nil {
		if sent.Load() && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: %w", errIncompleteHubResponse, err)
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096+utf8.UTFMax))
		failure := &HubStatusError{
			Path: req.URL.Path, StatusCode: resp.StatusCode, Body: strings.TrimSpace(textcut.PrefixBytes(string(body), 4096)),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
		if resp.StatusCode == http.StatusConflict && federationHubErrorCode(string(body)) == "relay_cross_project_links" {
			canonical, _ := json.Marshal(api.NewRelayCrossProjectLinksError("hub").Envelope())
			failure.Body = string(canonical)
			failure.relayCrossProjectLinks = true
		}
		return nil, failure
	}
	if err := db.RequireEventFeatures(db.SupportedEventFeatures, resp.Header.Get(db.RequiredEventFeaturesHeader)); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	resp.Body = replicationBody{ReadCloser: resp.Body, ctx: ctx}
	return resp, nil
}

var errIncompleteHubResponse = errors.New("incomplete hub response")

func decodeReplicationResponse(resp *http.Response, body []byte, out any) error {
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode hub %s response: %w", resp.Request.URL.Path, err)
	}
	return nil
}

func noRedirects(client *http.Client) *http.Client {
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &pinned
}
