package daemontest

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/githubsync"
)

// RequestExternalRootJSON sends a JSON request without a token and returns the
// status and body.
func RequestExternalRootJSON(t *testing.T, baseURL, method, path string, body any) (int, []byte) {
	return RequestExternalRootJSONWithBearer(t, baseURL, method, path, body, "")
}

// RequestExternalRootJSONWithBearer sends a JSON request with an optional
// token and returns the status and body.
func RequestExternalRootJSONWithBearer(t *testing.T, baseURL, method, path string, body any, bearer string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, baseURL+path, reader)
	require.NoError(t, err)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	responseBody, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, responseBody
}

// EventTypesFromSink lists the types of events in order.
func EventTypesFromSink(events []db.Event) []string {
	types := make([]string, len(events))
	for i := range events {
		types[i] = events[i].Type
	}
	return types
}

// FederationIngestEnvelope builds one event of a federation ingest request.
func FederationIngestEnvelope(t *testing.T, sourceEventID int64, ev db.RemoteEvent) map[string]any {
	t.Helper()
	var payload any
	require.NoError(t, json.Unmarshal(ev.Payload, &payload))
	out := map[string]any{
		"event_id":            sourceEventID,
		"event_uid":           ev.EventUID,
		"origin_instance_uid": ev.OriginInstanceUID,
		"project_uid":         ev.ProjectUID,
		"project_name":        ev.ProjectName,
		"type":                ev.Type,
		"actor":               ev.Actor,
		"hlc_physical_ms":     ev.HLCPhysicalMS,
		"hlc_counter":         ev.HLCCounter,
		"content_hash":        ev.ContentHash,
		"payload":             payload,
		"created_at":          ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
	}
	if ev.IssueUID != nil {
		out["issue_uid"] = *ev.IssueUID
	}
	if ev.RelatedIssueUID != nil {
		out["related_issue_uid"] = *ev.RelatedIssueUID
	}
	return out
}

// FederationIngestBody builds a federation ingest request.
func FederationIngestBody(events ...any) map[string]any {
	if events == nil {
		events = []any{}
	}
	return map[string]any{
		"schema_version": db.CurrentSchemaVersion(),
		"events":         events,
	}
}

// MustDaemonGitHubSyncConfig encodes a GitHub sync configuration.
func MustDaemonGitHubSyncConfig(t testing.TB, host, owner, repo string, repoID int64) []byte {
	t.Helper()
	config, err := githubsync.EncodeConfig(githubsync.Config{
		Host:   host,
		Owner:  owner,
		Repo:   repo,
		RepoID: repoID,
	})
	require.NoError(t, err)
	return config
}

const (
	// RebindTargetURL is the hub address that a rebind moves to.
	RebindTargetURL = "https://hub.example/kata"
)

// CountingFederationAccess records every host federation authorization the
// daemon asks for, so a test can assert how many times one request was
// evaluated.
type CountingFederationAccess struct {
	mu         sync.Mutex
	operations []httpd.HostFederationOperation
}

// AuthorizeFederation records the operation and allows it.
func (c *CountingFederationAccess) AuthorizeFederation(
	_ context.Context,
	request httpd.HostFederationAccessRequest,
) (httpd.HostFederationAccessDecision, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.operations = append(c.operations, request.Operation)
	return httpd.HostFederationAccessDecision{
		TransactionFence: func(context.Context, db.Transaction) error { return nil },
	}, nil
}

// Snapshot returns a copy of the recorded operations.
func (c *CountingFederationAccess) Snapshot() []httpd.HostFederationOperation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]httpd.HostFederationOperation(nil), c.operations...)
}
