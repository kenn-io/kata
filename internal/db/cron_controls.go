package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/metadata"
)

// CronProjectPauseMetadataKey is root-owned cron admission policy.
const CronProjectPauseMetadataKey = "cron.pause"

// CronProjectPause describes a retained pause. Invalid is a fail-closed read
// marker for old malformed state, never a writable member of the value.
type CronProjectPause struct {
	PausedBy string    `json:"paused_by,omitempty"`
	PausedAt time.Time `json:"paused_at,omitzero"`
	Reason   string    `json:"reason"`
	Invalid  bool      `json:"invalid,omitempty"`
}

type cronPauseValue struct {
	PausedBy string    `json:"paused_by"`
	PausedAt time.Time `json:"paused_at"`
	Reason   string    `json:"reason"`
}

// decodeCronControl decodes one control object strictly: duplicate, unknown
// and mistyped members fail. The returned members let callers tell an
// explicit null from an absent member, which typed decoding cannot.
func decodeCronControl(raw jsontext.Value, value any) (map[string]jsontext.Value, error) {
	var members map[string]jsontext.Value
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, err
	}
	return members, json.Unmarshal(raw, value, json.RejectUnknownMembers(true))
}

func decodeCronProjectPause(raw jsontext.Value) (CronProjectPause, error) {
	var value cronPauseValue
	members, err := decodeCronControl(raw, &value)
	if err != nil || members["reason"].Kind() != jsontext.KindString || strings.TrimSpace(value.PausedBy) == "" || len(value.PausedBy) > 256 || value.PausedAt.IsZero() || len(value.Reason) > 256 {
		return CronProjectPause{}, fmt.Errorf("%w: invalid cron pause value", cron.ErrInvalid)
	}
	return CronProjectPause{PausedBy: value.PausedBy, PausedAt: value.PausedAt, Reason: value.Reason}, nil
}

// CronProjectPauseFromMetadata treats malformed present state as paused. Only
// absence or null means unpaused; other malformed values stay blocked.
func CronProjectPauseFromMetadata(blob JSONBlob) *CronProjectPause {
	if blob == "" {
		return nil
	}
	var values map[string]jsontext.Value
	if err := json.Unmarshal([]byte(blob), &values); err != nil {
		return &CronProjectPause{Invalid: true}
	}
	raw, exists := values[CronProjectPauseMetadataKey]
	if !exists || raw.Kind() == jsontext.KindNull {
		return nil
	}
	value, err := decodeCronProjectPause(raw)
	if err != nil {
		return &CronProjectPause{Invalid: true}
	}
	return &value
}

// cronControlKey identifies metadata reserved for root-owned cron controls.
func cronControlKey(key string) bool {
	return key == CronProjectPauseMetadataKey || strings.HasPrefix(key, CronRequestMetadataPrefix) || cronPassoverKey(key)
}

// PrepareCronControlAdoption prevents retained root policy from becoming a
// spoke-origin baseline. A project pause and live runtime requests still
// refuse adoption. A discard cutoff that no live job uses is removed, because
// a spoke cannot carry root policy; one that a live job uses refuses adoption
// so the hub never admits occurrences discarded here.
// Null controls are absent under metadata semantics.
func PrepareCronControlAdoption(ctx context.Context, tx *sql.Tx, project Project) (Project, error) {
	var values map[string]jsontext.Value
	if len(project.Metadata) == 0 || json.Unmarshal([]byte(project.Metadata), &values) != nil {
		return project, nil // Existing adoption validation reports corrupt metadata.
	}
	var passovers []string
	for key, value := range values {
		if !cronControlKey(key) || value.Kind() == jsontext.KindNull {
			continue
		}
		switch {
		case key == CronProjectPauseMetadataKey:
			return project, fmt.Errorf("%w: resume the project cron pause before federation adoption", ErrFederatedSpokeUnsupported)
		case strings.HasPrefix(key, CronRequestMetadataPrefix):
			return project, fmt.Errorf("%w: wait until retained requests expire and the root collects them before federation adoption", ErrFederatedSpokeUnsupported)
		default:
			passovers = append(passovers, key)
		}
	}
	if len(passovers) == 0 {
		return project, nil
	}
	if err := checkCronPassoversApplied(ctx, tx, project); err != nil {
		return project, err
	}
	for _, key := range passovers {
		delete(values, key)
	}
	raw, err := json.Marshal(values, json.Deterministic(true))
	if err != nil {
		return project, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET metadata=$1 WHERE id=$2`, string(raw), project.ID); err != nil {
		return project, err
	}
	project.Metadata = JSONBlob(raw)
	return project, nil
}

// checkCronPassoversApplied refuses adoption while a live job still has an
// applicable discard cutoff. Adoption already refuses native delivery state,
// so these are adapter jobs, which apply a cutoff only at admission.
func checkCronPassoversApplied(ctx context.Context, tx *sql.Tx, project Project) error {
	rows, err := tx.QueryContext(ctx, `SELECT uid FROM cron_jobs WHERE project_id=$1 AND deleted_at IS NULL ORDER BY uid`, project.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return err
		}
		if CronPassoverFromMetadata(project.Metadata, uid) != nil {
			return fmt.Errorf("%w: job %s still has a discard cutoff; delete the job, or enable federation on this project as the hub, before federation adoption", ErrFederatedSpokeUnsupported, uid)
		}
	}
	return rows.Err()
}

// CheckCronProjectMetadataWrite reserves typed cron control state. Other
// cron-prefixed project metadata remains ordinary user metadata.
func CheckCronProjectMetadataWrite(values map[string]jsontext.Value) error {
	for key := range values {
		if cronControlKey(key) {
			return fmt.Errorf("%w: %s requires the typed cron control API", metadata.ErrInvalidValue, key)
		}
	}
	return nil
}

// ValidateCronControlEvent authenticates root policy independently of a peer's
// asserted origin. authorityUID is the pinned root; untrusted ingress uses "".
// Deletion accepts malformed old values so a root can recover legacy state.
func ValidateCronControlEvent(event RemoteEvent, authorityUID string) error {
	if event.Type != "project.metadata_updated" {
		return nil
	}
	var payload struct {
		Diff map[string]struct {
			From jsontext.Value `json:"from"`
			To   jsontext.Value `json:"to"`
		} `json:"diff"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return fmt.Errorf("%w: invalid cron control diff", ErrFederationIngestValidation)
	}
	for key, change := range payload.Diff {
		if !cronControlKey(key) {
			continue
		}
		if authorityUID == "" || event.OriginInstanceUID != authorityUID {
			return fmt.Errorf("%w: cron controls require root origin", ErrFederationIngestValidation)
		}
		if err := validateCronControlChange(key, change.From, change.To); err != nil {
			return err
		}
	}
	return nil
}

// validateCronControlChange checks a control value after root authentication.
func validateCronControlChange(key string, from, to jsontext.Value) error {
	var err error
	switch {
	case cronPassoverKey(key):
		err = ValidateCronPassoverChange(key, from, to)
	case strings.HasPrefix(key, CronRequestMetadataPrefix):
		err = validateCronRequestEventChange(strings.TrimPrefix(key, CronRequestMetadataPrefix), from, to)
	case key == CronProjectPauseMetadataKey && to.Kind() != jsontext.KindNull:
		_, err = decodeCronProjectPause(to)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
	}
	return nil
}

// SetCronProjectPauseIn changes only the project's cron admission switch.
type SetCronProjectPauseIn struct {
	ProjectID        int64
	Actor, Reason    string
	Paused           bool
	DiscardMissed    bool
	ExpectedRevision *int64
}
