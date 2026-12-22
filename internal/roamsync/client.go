package roamsync

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/kata/internal/issuesync"
)

// get_block returns annotated markdown. Query the raw string with a bound
// input so neither references nor whitespace are rewritten on a round-trip.
const blockQuery = `[:find ?s ?t :in $ ?uid :where [?b :block/uid ?uid] [?b :block/string ?s] [(get-else $ ?b :edit/time 0) ?t]]`

type client struct {
	target Config
	token  string
}

func (c *client) read(ctx context.Context, uid string) (string, time.Time, error) {
	raw, err := c.call(ctx, "q", []any{blockQuery, uid}, "datalog_query", map[string]any{"query": blockQuery, "inputs": []string{uid}}, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	var rows [][]jsontext.Value
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		return "", time.Time{}, invalidReply(false)
	}
	if len(rows) == 0 {
		return "", time.Time{}, &issuesync.StatusError{Message: "Roam block " + uid + " was not found", Blocked: true}
	}
	var text *string
	var at *int64
	if len(rows) != 1 || len(rows[0]) != 2 || json.Unmarshal(rows[0][0], &text) != nil || text == nil || json.Unmarshal(rows[0][1], &at) != nil || at == nil || *at < 0 || *at > 253402300799999 {
		return "", time.Time{}, invalidReply(false)
	}
	return *text, time.UnixMilli(*at).UTC(), nil
}

func (c *client) update(ctx context.Context, uid, text string, admit func() error) error {
	fields := map[string]any{"uid": uid, "string": text}
	_, err := c.call(ctx, "data.block.update", []any{map[string]any{"block": fields}}, "update_block", fields, admit)
	return err
}

// Only failures shared by the binding stop a scan. An individual bad reply
// must leave the next mapping eligible. Never surface a response body.
func invalidReply(write bool) error {
	return &issuesync.StatusError{Message: "invalid Roam block response", Ambiguous: write}
}

// requestFailure sets RetryAfter, which ends the scan at this mapping, only for
// failures shared by the binding. Any other 4xx rejects one block's request.
func requestFailure(status int, write bool) error {
	e := &issuesync.StatusError{Message: "Roam Desktop unavailable or graph locked", HTTPStatus: status, RetryAfter: time.Minute}
	switch {
	case status == 401 || status == 403:
		e.AuthFailure = true
		e.Message = "Roam authentication or permissions refused"
	case status == 429:
		e.RateLimited = true
		e.Message = "Roam request rate limited"
	case status >= 400 && status < 500:
		return &issuesync.StatusError{Message: fmt.Sprintf("Roam rejected the block request (HTTP %d)", status), HTTPStatus: status, Blocked: true}
	default:
		e.Ambiguous = write && (status == 0 || status >= 500)
	}
	return e
}

// Use a direct transport even if the daemon has an HTTP proxy configured.
var direct = &http.Transport{IdleConnTimeout: 90 * time.Second}

type bearerTransport struct {
	token  string
	status atomic.Int64
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	resp, err := direct.RoundTrip(req)
	if err == nil {
		t.status.Store(int64(resp.StatusCode))
	}
	return resp, err
}

func (c *client) call(ctx context.Context, action string, args []any, tool string, params map[string]any, admit func() error) (jsontext.Value, error) {
	transport := &bearerTransport{token: c.token}
	httpClient := &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if c.target.Transport == "mcp" {
		params["graph"] = c.target.Graph
		return c.mcpCall(ctx, httpClient, transport, tool, params, admit)
	}
	raw, err := json.Marshal(map[string]any{"action": action, "args": args, "expectedApiVersion": "1.1.5"})
	if err != nil {
		return nil, invalidReply(false)
	}
	endpoint, err := url.JoinPath(c.target.Endpoint, "api", c.target.Graph)
	if err != nil {
		return nil, invalidReply(false)
	}
	traced, sent := issuesync.TrackRequestWrite(ctx)
	req, err := http.NewRequestWithContext(traced, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, invalidReply(false)
	}
	req.Header.Set("Content-Type", "application/json")
	if admit != nil {
		if err := admit(); err != nil {
			return nil, err
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, requestFailure(0, admit != nil && sent())
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return nil, requestFailure(resp.StatusCode, admit != nil)
	}
	var body struct {
		Success bool           `json:"success"`
		Result  jsontext.Value `json:"result"`
		Error   jsontext.Value `json:"error"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 8<<20), &body); err != nil {
		return nil, invalidReply(admit != nil)
	}
	if !body.Success || resp.StatusCode == http.StatusBadRequest {
		var detail struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(body.Error, &detail) == nil && detail.Code == "VERSION_MISMATCH" {
			return nil, &issuesync.StatusError{Message: "Roam Local API version mismatch", RetryAfter: time.Minute}
		}
		return nil, invalidReply(admit != nil && resp.StatusCode != http.StatusBadRequest)
	}
	return body.Result, nil
}

func (c *client) mcpCall(ctx context.Context, hc *http.Client, transport *bearerTransport, tool string, params map[string]any, admit func() error) (jsontext.Value, error) {
	peer := mcp.NewClient(&mcp.Implementation{Name: "kata", Version: "1"}, nil)
	session, err := peer.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: c.target.Endpoint, HTTPClient: hc, DisableStandaloneSSE: true, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		status := int(transport.status.Load())
		if status != 0 && status < 500 && status != 401 && status != 403 && status != 429 {
			return nil, &issuesync.StatusError{Message: "Roam MCP handshake failed, check the endpoint and protocol version", HTTPStatus: status, RetryAfter: time.Minute}
		}
		return nil, requestFailure(status, false)
	}
	defer func() { _ = session.Close() }()
	// Only the tool call can have delivered the update.
	transport.status.Store(0)
	if admit != nil {
		if err := admit(); err != nil {
			return nil, err
		}
	}
	traced, sent := issuesync.TrackRequestWrite(ctx)
	result, err := session.CallTool(traced, &mcp.CallToolParams{Name: tool, Arguments: params})
	if err != nil {
		status := int(transport.status.Load())
		if status >= 200 && status < 300 {
			return nil, invalidReply(admit != nil)
		}
		return nil, requestFailure(status, admit != nil && sent())
	}
	if result.IsError {
		return nil, mcpToolFailure(result, admit != nil)
	}
	if admit != nil {
		return nil, nil
	}
	if len(result.Content) == 0 {
		return nil, invalidReply(false)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return nil, invalidReply(false)
	}
	return jsontext.Value(text.Text), nil
}

// Roam wraps some listener-wide failures in a successful tools/call reply.
// Only use its typed codes. The message can contain sensitive graph data.
func mcpToolFailure(result *mcp.CallToolResult, write bool) error {
	var detail struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if len(result.Content) > 0 {
		if text, ok := result.Content[0].(*mcp.TextContent); ok && json.Unmarshal([]byte(text.Text), &detail) == nil {
			switch detail.Error.Code {
			case "MISSING_TOKEN", "INVALID_TOKEN_FORMAT", "WRONG_GRAPH_TYPE", "TOKEN_NOT_FOUND":
				return requestFailure(http.StatusUnauthorized, false)
			case "INSUFFICIENT_SCOPE", "SCOPE_EXCEEDS_PERMISSION", "USER_REJECTED", "GRAPH_BLOCKED":
				return requestFailure(http.StatusForbidden, false)
			case "VALIDATION_ERROR":
				return &issuesync.StatusError{Message: "Roam MCP rejected the block arguments"}
			case "CONNECTION_FAILED", "INTERNAL_ERROR", "TIMEOUT":
				return requestFailure(0, write)
			case "CONFIG_NOT_FOUND", "CONFIG_TOO_NEW", "GRAPH_NOT_CONFIGURED", "GRAPH_NOT_SELECTED", "TOKEN_FILE_CORRUPTED", "UNKNOWN_ACTION":
				return &issuesync.StatusError{Message: "Check Roam MCP configuration and graph access", RetryAfter: time.Minute}
			case "VERSION_MISMATCH":
				return &issuesync.StatusError{Message: "Roam Local API version mismatch", RetryAfter: time.Minute}
			}
		}
	}
	return &issuesync.StatusError{Message: "Roam MCP block operation failed", Ambiguous: write}
}
