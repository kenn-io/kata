package linearsync

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"time"

	"go.kenn.io/kata/internal/issuesync"
)

// StatusSession supports independent reads and state-only admitted writes.
type StatusSession interface {
	ReadStatus(context.Context, Config, string) (issuesync.StatusObservation, error)
	WriteStatus(context.Context, Config, string, string, func() error) (issuesync.StatusObservation, error)
}

const statusFields = `id updatedAt archivedAt trashed completedAt canceledAt team { id } project { id } state { id }`
const statusQuery = `query KataLinearStatus($id: String!) { issue(id: $id) { ` + statusFields + ` } }`
const statusBatchQuery = `query KataLinearBatchStatus($after: String, $filter: IssueFilter!) { issues(first: 100, after: $after, includeArchived: true, filter: $filter) { nodes { ` + statusFields + ` } pageInfo { hasNextPage endCursor } } }`
const updateQuery = `mutation KataLinearUpdate($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { id } } }`

func (s *clientSession) statusSchema(ctx context.Context, c Config) (statusSchema, error) {
	if _, err := s.Scope(ctx, c); err != nil {
		return statusSchema{}, statusReadError(err)
	}
	states, err := s.States(ctx, c)
	if err != nil {
		return statusSchema{}, statusReadError(err)
	}
	return resolveStatusSchema(states)
}
func (s *clientSession) ensureStatusSchema(ctx context.Context, c Config, cache *statusSchema) (statusSchema, error) {
	if cache != nil && cache.types != nil {
		return *cache, nil
	}
	schema, err := s.statusSchema(ctx, c)
	if err != nil {
		return statusSchema{}, err
	}
	if cache != nil {
		*cache = schema
	}
	return schema, nil
}
func (s *clientSession) readStatusCached(ctx context.Context, c Config, id string, cache *statusSchema) (issuesync.StatusObservation, statusSchema, error) {
	var zero issuesync.StatusObservation
	canonical, err := CanonicalID(id)
	if err != nil {
		return zero, statusSchema{}, statusReadError(err)
	}
	if err := s.validate(c); err != nil {
		return zero, statusSchema{}, statusReadError(err)
	}
	schema, err := s.ensureStatusSchema(ctx, c, cache)
	if err != nil {
		return zero, schema, err
	}
	raw, err := s.query(ctx, statusQuery, map[string]any{"id": canonical})
	if err != nil {
		return zero, schema, statusReadError(err)
	}
	var data struct {
		Issue jsontext.Value `json:"issue"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return zero, schema, blockedStatus("invalid Linear status response")
	}
	i, err := decodeIssue(data.Issue, c, false)
	if err != nil {
		return zero, schema, statusReadError(err)
	}
	if i.ID != canonical || i.Trashed {
		return zero, schema, blockedStatus("linked Linear issue is in the trash or unavailable")
	}
	typ, ok := schema.types[i.StateID]
	if !ok {
		schema, err = s.statusSchema(ctx, c)
		if err != nil {
			return zero, schema, err
		}
		if cache != nil {
			*cache = schema
		}
		typ, ok = schema.types[i.StateID]
	}
	if !ok {
		return zero, schema, blockedStatus("Linear issue state is absent from selected team workflow")
	}
	obs, err := statusObservation(i, typ)
	if err != nil {
		return zero, schema, statusReadError(err)
	}
	return obs, schema, nil
}
func statusObservation(i Issue, typ string) (issuesync.StatusObservation, error) {
	status, reason, at, err := issueStatus(i, typ)
	if err != nil {
		return issuesync.StatusObservation{}, err
	}
	obs := issuesync.StatusObservation{RawStatus: &i.StateID, Archived: i.ArchivedAt != nil, Status: status, ClosedAt: at, Version: i.UpdatedAt.UTC().Truncate(time.Millisecond)}
	if reason != nil {
		obs.ClosedReason = *reason
	}
	return obs, nil
}
func (s *clientSession) ReadStatuses(ctx context.Context, c Config, ids []string, cache *statusSchema) (map[string]issuesync.StatusObservation, error) {
	schema, err := s.ensureStatusSchema(ctx, c, cache)
	if err != nil {
		return nil, err
	}
	rows, err := readCollection(ctx, s, statusBatchQuery, map[string]any{"filter": map[string]any{"id": map[string]any{"in": ids}}}, "issues")
	if err != nil {
		return nil, statusReadError(err)
	}
	out := make(map[string]issuesync.StatusObservation, len(rows))
	for _, raw := range rows {
		i, err := decodeIssue(raw, c, false)
		if err != nil || i.Trashed {
			continue
		}
		typ, ok := schema.types[i.StateID]
		if !ok {
			continue
		}
		obs, err := statusObservation(i, typ)
		if err != nil {
			continue
		}
		out[i.ID] = obs
	}
	return out, nil
}
func (s *clientSession) ReadStatus(ctx context.Context, c Config, id string) (issuesync.StatusObservation, error) {
	obs, _, err := s.readStatusCached(ctx, c, id, nil)
	return obs, err
}

// WriteStatus dispatches once. Unproven execution retains durable pending intent.
func (s *clientSession) WriteStatus(ctx context.Context, c Config, id, desired string, admission func() error) (issuesync.StatusObservation, error) {
	var zero issuesync.StatusObservation
	if c.StatusSync != "two-way" || admission == nil {
		return zero, blockedStatus("Linear writes require two-way mode and delivery admission")
	}
	if desired != "open" && desired != "closed" {
		return zero, blockedStatus("Linear status must be open or closed")
	}
	obs, schema, err := s.readStatusCached(ctx, c, id, nil)
	if err != nil || obs.Status == desired {
		return obs, err
	}
	if obs.Archived {
		return zero, blockedStatus("linked Linear issue is archived; unarchive it in Linear to sync")
	}
	target, err := schema.target(c, desired)
	if err != nil {
		return zero, err
	}
	id, err = CanonicalID(id)
	if err != nil {
		return zero, statusReadError(err)
	}
	payload, err := json.Marshal(map[string]any{"query": updateQuery, "variables": map[string]any{"id": id, "input": map[string]string{"stateId": target}}})
	if err != nil {
		return zero, blockedStatus("cannot encode Linear status write")
	}
	raw, _, err := s.mutate(ctx, payload, admission)
	if err != nil {
		return zero, err
	}
	var data struct {
		Update *struct {
			Success *bool     `json:"success"`
			Issue   *identity `json:"issue"`
		} `json:"issueUpdate"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Update == nil || data.Update.Success == nil || !*data.Update.Success || data.Update.Issue == nil || data.Update.Issue.ID != id {
		return zero, &issuesync.StatusError{Message: "Linear status write payload is unproven", Ambiguous: true}
	}
	obs, _, err = s.readStatusCached(ctx, c, id, &schema)
	if err != nil || obs.Status != desired || obs.RawStatus == nil || *obs.RawStatus != target {
		return zero, &issuesync.StatusError{Message: "Linear status write could not be verified", Ambiguous: true}
	}
	return obs, nil
}

// mutate is the shared one-send GraphQL mutation transport. It never uses the
// retrying query helper, even though both operations use HTTP POST. The refused
// result is the HTTP status of a GraphQL request error, or zero: errors with no
// data entry at all, which the GraphQL specification allows only when execution
// never began. A null data entry can follow a committed mutation, so it does not
// count.
func (s *clientSession) mutate(ctx context.Context, payload []byte, admission func() error) (data jsontext.Value, refused int, err error) {
	if admission == nil {
		return nil, 0, blockedStatus("Linear mutation requires admission")
	}
	if err := s.client.admit(ctx); err != nil {
		return nil, 0, err
	}
	if err := admission(); err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	traced, sent := issuesync.TrackRequestWrite(ctx)
	req, err := http.NewRequestWithContext(traced, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, blockedStatus("cannot build Linear status write")
	}
	req.Header.Set("Authorization", s.authorization)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := s.client.http.Do(req)
	if err != nil {
		return nil, 0, &issuesync.StatusError{Message: "Linear status write response unavailable", Ambiguous: sent()}
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	_ = res.Body.Close()
	s.client.headersCooldown(res.Header, false, 0)
	var envelope graphEnvelope
	decodeErr := json.Unmarshal(raw, &envelope)
	limited, auth := graphClassification(envelope.Errors)
	limited = limited || res.StatusCode == 429
	if limited || res.StatusCode >= 500 {
		s.client.headersCooldown(res.Header, true, 0)
	}
	if readErr == nil && decodeErr == nil && len(raw) <= maxResponseBytes && envelope.Data == nil && len(envelope.Errors) > 0 && !limited {
		refused = res.StatusCode
	}
	// A rejection is definitive only when no mutation data accompanies it.
	hasData := len(envelope.Data) > 0 && string(envelope.Data) != "null" && string(envelope.Data) != "{}"
	if !hasData && (limited || auth || res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode >= 300 && res.StatusCode < 400) {
		return nil, refused, &issuesync.StatusError{Message: "Linear status write rejected", HTTPStatus: res.StatusCode, Blocked: !limited, RateLimited: limited, AuthFailure: auth, RetryAfter: s.client.cooldownRemaining()}
	}
	if res.StatusCode != 200 || readErr != nil || len(raw) > maxResponseBytes || decodeErr != nil || len(envelope.Errors) > 0 {
		return envelope.Data, refused, &issuesync.StatusError{Message: "Linear status write outcome is unproven", HTTPStatus: res.StatusCode, Ambiguous: true}
	}
	return envelope.Data, 0, nil
}
