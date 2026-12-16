package db

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
)

const issueStatusScanKey = "_status_sync"

// NextIssueSyncBindingUpdatedAt advances the binding timestamp enough to fence
// operator edits, even within one millisecond or when the clock moves backward.
func NextIssueSyncBindingUpdatedAt(previous, now time.Time) time.Time {
	now = now.UTC().Truncate(time.Millisecond)
	minimum := previous.UTC().Truncate(time.Millisecond).Add(time.Millisecond)
	if now.Before(minimum) {
		return minimum
	}
	return now
}

// IssueStatusScanCursor stores one bounded private status-scan interval.
type IssueStatusScanCursor struct {
	After   int64 `json:"after"`
	Through int64 `json:"through"`
}

// IssueStatusScanState stores daemon-owned scan progress outside the content
// cursor, without a per-object retry schedule or provider metadata.
type IssueStatusScanState struct {
	Pending     IssueStatusScanCursor `json:"pending"`
	Sweep       IssueStatusScanCursor `json:"sweep"`
	LocatorPage int                   `json:"locator_page,omitzero"`
}

// IssueStatusScanStore persists the fenced scan checkpoint for a binding.
type IssueStatusScanStore interface {
	UpdateIssueStatusScan(context.Context, IssueSyncImportGuard, IssueStatusScanState) (IssueSyncBinding, error)
}

// DecodeIssueStatusScan reads and validates daemon-owned scan progress.
func DecodeIssueStatusScan(config jsontext.Value) (IssueStatusScanState, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return IssueStatusScanState{}, invalidIssueStatusState()
	}
	var state IssueStatusScanState
	if raw, ok := fields[issueStatusScanKey]; ok {
		if err := json.Unmarshal(raw, &state, json.RejectUnknownMembers(true)); err != nil || string(raw) == "null" {
			return state, invalidIssueStatusState()
		}
	}
	if err := validateStatusScan(state); err != nil {
		return state, err
	}
	return state, nil
}

func validateStatusScan(state IssueStatusScanState) error {
	for _, cursor := range []IssueStatusScanCursor{state.Pending, state.Sweep} {
		if cursor.After < 0 || cursor.Through < 0 || cursor.After > cursor.Through {
			return invalidIssueStatusState()
		}
	}
	if state.LocatorPage < 0 {
		return invalidIssueStatusState()
	}
	return nil
}

// SetIssueStatusScanConfig replaces only the private scan checkpoint.
func SetIssueStatusScanConfig(config jsontext.Value, state IssueStatusScanState) (jsontext.Value, error) {
	if err := validateStatusScan(state); err != nil {
		return nil, err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	fields[issueStatusScanKey] = raw
	return json.Marshal(fields, json.Deterministic(true))
}

// PublicIssueSyncConfig excludes daemon-owned scan checkpoints from typed
// provider validation and ordinary restores; user configuration remains intact.
func PublicIssueSyncConfig(config jsontext.Value) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	_, statusPresent := fields[issueStatusScanKey]
	_, checkpointPresent := fields[IssueSyncProviderCheckpointKey]
	if !statusPresent && !checkpointPresent {
		return config, nil
	}
	delete(fields, issueStatusScanKey)
	delete(fields, IssueSyncProviderCheckpointKey)
	return json.Marshal(fields, json.Deterministic(true))
}

// IssueSyncConfigMatches compares user-selected fields without allowing daemon
// scan progress or top-level object ordering to invalidate an operator snapshot.
func IssueSyncConfigMatches(left, right jsontext.Value) (bool, error) {
	return issueSyncConfigMatches(left, right, nil)
}

// issueStatusSettingKeys select status sync mode and write targets. Content
// imports never read them.
var issueStatusSettingKeys = []string{"status_sync", "todo_group_id", "closed_status_id", "open_status_id", "closed_state_id", "open_state_id", "open_status"}

// IssueSyncContentConfigMatches reports whether two configs produce the same
// content imports, so a change between them keeps the content cursor.
func IssueSyncContentConfigMatches(left, right jsontext.Value) (bool, error) {
	return issueSyncConfigMatches(left, right, issueStatusSettingKeys)
}

func issueSyncConfigMatches(left, right jsontext.Value, ignored []string) (bool, error) {
	var normalized [2][]byte
	for i, raw := range []jsontext.Value{left, right} {
		public, err := PublicIssueSyncConfig(raw)
		if err != nil {
			return false, err
		}
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(public, &fields); err != nil {
			return false, err
		}
		for _, key := range ignored {
			delete(fields, key)
		}
		normalized[i], err = json.Marshal(fields, json.Deterministic(true))
		if err != nil {
			return false, err
		}
	}
	return string(normalized[0]) == string(normalized[1]), nil
}

// PreserveIssueStatusScanConfig prevents a config edit or metadata refresh from
// supplying or losing private progress. Only the fenced scan method changes it.
func PreserveIssueStatusScanConfig(previous, next jsontext.Value) (jsontext.Value, error) {
	clean, err := PublicIssueSyncConfig(next)
	if err != nil {
		return nil, err
	}
	var old map[string]jsontext.Value
	if err := json.Unmarshal(previous, &old); err != nil || old == nil {
		return nil, invalidIssueStatusState()
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(clean, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	for _, key := range []string{issueStatusScanKey, IssueSyncProviderCheckpointKey} {
		if raw, present := old[key]; present {
			if key == issueStatusScanKey {
				if _, err := DecodeIssueStatusScan(previous); err != nil {
					return nil, err
				}
			}
			fields[key] = raw
		}
	}
	return json.Marshal(fields, json.Deterministic(true))
}

// IssueStatusMode returns the configured mode, defaulting to one-way sync.
func IssueStatusMode(config jsontext.Value) (string, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return "", invalidIssueStatusState()
	}
	mode := "one-way"
	if raw, present := fields["status_sync"]; present {
		if err := json.Unmarshal(raw, &mode); err != nil || (mode != "one-way" && mode != "two-way") {
			return "", invalidIssueStatusState()
		}
	}
	return mode, nil
}

// IssueSyncProviderCheckpointKey holds an adapter's private checkpoint inside
// binding config. Exports and operator edits never supply or expose it.
const IssueSyncProviderCheckpointKey = "_provider_checkpoint"

// IssueSyncPublishedRevisionsKey names the map, inside the private provider
// checkpoint, from an external ID to the native content revision its
// publication sent. An observation-only provider's first import consumes the
// entry to tell whether the native title or body changed after publication.
const IssueSyncPublishedRevisionsKey = "published_content_revisions"

var errPublishedRevisions = fmt.Errorf("%w: invalid issue sync publication checkpoint", ErrImportValidation)

// publishedRevisions decodes the config, its provider checkpoint, and the
// published revisions the checkpoint holds. Absent levels decode as empty.
func publishedRevisions(config jsontext.Value) (fields, checkpoint map[string]jsontext.Value, revisions map[string]int64, err error) {
	checkpoint, revisions = map[string]jsontext.Value{}, map[string]int64{}
	if json.Unmarshal(config, &fields) != nil || fields == nil {
		return nil, nil, nil, errPublishedRevisions
	}
	if raw, ok := fields[IssueSyncProviderCheckpointKey]; ok {
		if len(raw) > 2<<20 || json.Unmarshal(raw, &checkpoint) != nil || checkpoint == nil {
			return nil, nil, nil, errPublishedRevisions
		}
	}
	if raw, ok := checkpoint[IssueSyncPublishedRevisionsKey]; ok {
		if json.Unmarshal(raw, &revisions) != nil || revisions == nil {
			return nil, nil, nil, errPublishedRevisions
		}
	}
	return fields, checkpoint, revisions, nil
}

// HasIssueSyncPublishedRevision reports whether externalID was published and
// has not completed its first import under this binding.
func HasIssueSyncPublishedRevision(config jsontext.Value, externalID string) (bool, error) {
	_, _, revisions, err := publishedRevisions(config)
	_, ok := revisions[externalID]
	return ok, err
}

// WithIssueSyncPublishedRevision records the content revision published as
// externalID, leaving the rest of the provider checkpoint unchanged.
func WithIssueSyncPublishedRevision(config jsontext.Value, externalID string, revision int64) (jsontext.Value, error) {
	fields, checkpoint, revisions, err := publishedRevisions(config)
	if err != nil || externalID == "" || revision < 0 {
		return nil, errPublishedRevisions
	}
	revisions[externalID] = revision
	return withPublishedRevisions(fields, checkpoint, revisions)
}

func withPublishedRevisions(fields, checkpoint map[string]jsontext.Value, revisions map[string]int64) (jsontext.Value, error) {
	var err error
	if checkpoint[IssueSyncPublishedRevisionsKey], err = json.Marshal(revisions, json.Deterministic(true)); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(checkpoint, json.Deterministic(true))
	if err != nil || len(raw) > 2<<20 {
		return nil, errors.Join(err, errPublishedRevisions)
	}
	fields[IssueSyncProviderCheckpointKey] = raw
	return json.Marshal(fields, json.Deterministic(true))
}

// IssueSyncConfigForRestore strips live daemon progress like
// PublicIssueSyncConfig, but keeps published content revisions: a restored
// issue that was published and edited before its first import still needs
// them to keep the native text.
func IssueSyncConfigForRestore(config jsontext.Value) (jsontext.Value, error) {
	public, err := PublicIssueSyncConfig(config)
	if err != nil {
		return nil, err
	}
	_, _, revisions, err := publishedRevisions(config)
	if err != nil || len(revisions) == 0 {
		return public, err
	}
	fields, _, _, err := publishedRevisions(public)
	if err != nil {
		return nil, err
	}
	return withPublishedRevisions(fields, map[string]jsontext.Value{}, revisions)
}

// RefreshIssueSyncConfig stages a provider checkpoint only under a worker claim.
// Normal metadata refresh and enable preserve private state rather than accept it.
func RefreshIssueSyncConfig(previous IssueSyncBinding, p IssueSyncBindingUpdateParams) (jsontext.Value, error) {
	merged, err := PreserveIssueStatusScanConfig(previous.Config, p.Config)
	if err == nil && previous.LinkOnly() {
		merged, err = WithLinkOnly(merged)
	}
	if err != nil || !p.ReplaceProviderCheckpoint {
		return merged, err
	}
	if p.StartedAt == nil || p.BindingUpdatedAt == nil {
		return nil, fmt.Errorf("%w: provider checkpoint requires a fenced worker claim", ErrImportValidation)
	}
	var next, fields map[string]jsontext.Value
	if err = json.Unmarshal(p.Config, &next); err != nil {
		return nil, err
	}
	raw, ok := next[IssueSyncProviderCheckpointKey]
	if !ok || len(raw) > 2<<20 || len(raw) == 0 || raw[0] != '{' {
		return nil, fmt.Errorf("%w: invalid provider checkpoint", ErrImportValidation)
	}
	if err = json.Unmarshal(merged, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	fields[IssueSyncProviderCheckpointKey] = raw
	return json.Marshal(fields, json.Deterministic(true))
}

// LinkOnly reports whether this binding polls statuses without importing content.
func (b IssueSyncBinding) LinkOnly() bool {
	var c struct {
		LinkOnly bool `json:"link_only"`
	}
	return json.Unmarshal(b.Config, &c) == nil && c.LinkOnly
}

// IssueSyncLinkOnlyConfig is the shared binding setting retained by provider configs.
type IssueSyncLinkOnlyConfig struct {
	LinkOnly bool `json:"link_only,omitzero"`
}

// WithLinkOnly preserves a provider's source identity and validation options.
func WithLinkOnly(config jsontext.Value) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	fields["link_only"] = jsontext.Value("true")
	return json.Marshal(fields, json.Deterministic(true))
}

// WithoutLinkOnly resumes content imports for a binding.
func WithoutLinkOnly(config jsontext.Value) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(config, &fields); err != nil || fields == nil {
		return nil, invalidIssueStatusState()
	}
	delete(fields, "link_only")
	return json.Marshal(fields, json.Deterministic(true))
}
