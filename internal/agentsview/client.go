// Package agentsview reads live usage without persisting upstream data.
package agentsview

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/transcript"
)

// SessionUsage contains only the named facts Kata exposes from AgentsView.
type SessionUsage struct {
	State              string   `json:"state" enum:"priced,unpriced,no_usage,not_found,ambiguous,unauthorized,unavailable,agent_mismatch,unsupported_version,budget_exhausted"`
	CanonicalSessionID string   `json:"canonical_session_id,omitempty"`
	CostMicrodollars   *int64   `json:"cost_microdollars,omitempty"`
	CostSource         string   `json:"cost_source,omitempty"`
	Models             []string `json:"models,omitempty"`
	UnpricedModels     []string `json:"unpriced_models,omitempty"`
	TotalOutputTokens  *int64   `json:"total_output_tokens,omitempty"`
	Candidates         []string `json:"candidates,omitempty"`
}

// Client reads usage from a credential-pinned AgentsView endpoint.
type Client struct {
	base string
	http *http.Client
}

// NewClient pins its credential to the validated origin and refuses redirects.
func NewClient(cfg config.ResolvedAgentsView, trustPrivate bool) (*Client, error) {
	h := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if err := (config.BearerPolicy{TrustPrivateNetwork: trustPrivate}).ConfigureClient(h, cfg.URL, cfg.Token); err != nil {
		return nil, err
	}
	return &Client{base: strings.TrimRight(cfg.URL, "/"), http: h}, nil
}

func (c *Client) lookup(ctx context.Context, id string, expectedAgent *string) (SessionUsage, int) {
	unavailable := SessionUsage{State: "unavailable"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v1/sessions/"+url.PathEscape(id)+"/usage", nil)
	if err != nil {
		return unavailable, 0
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return unavailable, 0
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return SessionUsage{State: "unauthorized"}, resp.StatusCode
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return unavailable, resp.StatusCode
	}
	var envelope struct {
		Error struct {
			Code       string   `json:"code"`
			Message    string   `json:"message"`
			Candidates []string `json:"candidates"`
		} `json:"error"`
	}
	validEnvelope := json.Unmarshal(body, &envelope) == nil && envelope.Error.Code != ""
	switch resp.StatusCode {
	case http.StatusNotFound:
		if validEnvelope && envelope.Error.Code == "session_not_found" && envelope.Error.Message != "" {
			return SessionUsage{State: "not_found"}, resp.StatusCode
		}
		return unavailable, resp.StatusCode
	case http.StatusConflict:
		if validEnvelope && envelope.Error.Code == "ambiguous_session_id" && len(envelope.Error.Candidates) <= 5 {
			return SessionUsage{State: "ambiguous", Candidates: envelope.Error.Candidates}, resp.StatusCode
		}
		return unavailable, resp.StatusCode
	case http.StatusOK:
	default:
		return unavailable, resp.StatusCode
	}
	var v struct {
		Agent        string `json:"agent"`
		SessionID    string `json:"session_id"`
		HasCost      *bool  `json:"has_cost"`
		HasTokenData *bool  `json:"has_token_data"`
		Cost         *struct {
			Microdollars *int64 `json:"microdollars"`
		} `json:"cost"`
		CostSource        string   `json:"cost_source"`
		Models            []string `json:"models"`
		UnpricedModels    []string `json:"unpriced_models"`
		TotalOutputTokens *int64   `json:"total_output_tokens"`
	}
	if json.Unmarshal(body, &v) != nil || (expectedAgent != nil && !transcript.ValidAgent(v.Agent)) || v.SessionID == "" || v.HasCost == nil || v.HasTokenData == nil || (v.TotalOutputTokens != nil && *v.TotalOutputTokens < 0) || (v.Cost != nil && v.Cost.Microdollars != nil && *v.Cost.Microdollars < 0) {
		return unavailable, resp.StatusCode
	}
	result := SessionUsage{CanonicalSessionID: v.SessionID, Models: v.Models, UnpricedModels: v.UnpricedModels, TotalOutputTokens: v.TotalOutputTokens}
	switch {
	case *v.HasCost:
		if v.Cost == nil || v.Cost.Microdollars == nil || (v.CostSource != "reported" && v.CostSource != "computed" && v.CostSource != "mixed") {
			return unavailable, resp.StatusCode
		}
		result.State = "priced"
		result.CostMicrodollars = v.Cost.Microdollars
		result.CostSource = v.CostSource
	case *v.HasTokenData:
		result.State = "unpriced"
	default:
		result.State = "no_usage"
	}
	if expectedAgent != nil && v.Agent != *expectedAgent {
		return SessionUsage{State: "agent_mismatch"}, resp.StatusCode
	}
	return result, resp.StatusCode
}

// MinAPIVersion is the first released API with raw session ID pricing.
// AgentsView also increments the version for additive changes.
const MinAPIVersion = 15

// versionState checks the wire contract using the same pinned client as usage.
func (c *Client) versionState(ctx context.Context) (string, *int) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v1/version", nil)
	if err != nil {
		return "unavailable", nil
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "unavailable", nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "unauthorized", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "unavailable", nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return "unavailable", nil
	}
	var v struct {
		APIVersion *int `json:"api_version"`
	}
	if json.Unmarshal(body, &v) != nil || v.APIVersion == nil {
		return "unsupported_version", nil
	}
	if *v.APIVersion < MinAPIVersion {
		return "unsupported_version", v.APIVersion
	}
	return "", nil
}

// Probe checks one synthetic identity through the same credential-pinned client.
func (c *Client) Probe(ctx context.Context) (string, *int) {
	state, version := c.versionState(ctx)
	switch state {
	case "unsupported_version":
		if version != nil {
			return state, version
		}
		return "not_agentsview", nil
	case "unauthorized":
		return "unauthorized", nil
	case "unavailable":
		return "unreachable", nil
	}
	result, status := c.lookup(ctx, "00000000-0000-4000-8000-000000000000", nil)
	switch {
	case result.State == "unauthorized":
		return "unauthorized", nil
	case result.State == "priced" || result.State == "unpriced" || result.State == "no_usage" || result.State == "not_found" || result.State == "ambiguous":
		return "ok", nil
	case status == 0 || status == http.StatusTooManyRequests || status >= 500 || status >= 300 && status < 400:
		return "unreachable", nil
	default:
		return "not_agentsview", nil
	}
}
