package httpd

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

// ValidateExactConfirm checks the X-Kata-Confirm header of a destructive
// request.
func ValidateExactConfirm(got, expected string) error {
	if got == "" {
		return api.NewError(412, "confirm_required",
			"this action requires X-Kata-Confirm",
			"set the header to "+expected, nil)
	}
	if got != expected {
		return api.NewError(412, "confirm_mismatch",
			"X-Kata-Confirm header value does not match",
			"expected "+expected, nil)
	}
	return nil
}

const (
	// PollLimitDefault is the event page size when the request gives none.
	PollLimitDefault = 100
	// PollLimitMax is the largest event page.
	PollLimitMax = 1000
)

// ResolveLimit normalizes the optional Limit query param: explicit non-positive
// values are a 400 validation error; missing or zero values default to
// PollLimitDefault; values above PollLimitMax silently clamp.
func ResolveLimit(rawLimit api.OptionalInt) (int, error) {
	if rawLimit.IsSet && rawLimit.Value <= 0 {
		return 0, api.NewError(400, "validation", "limit must be a positive integer", "", nil)
	}
	if !rawLimit.IsSet {
		return PollLimitDefault, nil
	}
	if rawLimit.Value > PollLimitMax {
		return PollLimitMax, nil
	}
	return rawLimit.Value, nil
}

// IssuePublicationPendingError is the conflict for an issue whose last publish
// attempt has no known result.
func IssuePublicationPendingError(p *db.IssuePublicationPendingError) error {
	return api.NewError(http.StatusConflict, "issue_publication_pending", p.Error(), "Inspect the provider first.", map[string]any{"attempt_uid": p.AttemptUID, "provider": p.Provider, "issue_uid": p.IssueUID, "phase": p.Phase})
}

// IssueWebURL returns the browser link to an issue, or "" when the server has
// no web UI.
func IssueWebURL(cfg Config, uid string) string {
	if cfg.WebSessions == nil || uid == "" {
		return ""
	}
	link, _ := SafeUILaunchURL(cfg.WebSessions, uid)
	return link
}

// ParseOptionalIfMatchRevision parses the metadata patch endpoints' OPTIONAL
// If-Match header. An absent header returns nil: the patch is unconditional
// last-write-wins, the intended default for convention keys (a stop hook and
// an agent writing work.attention concurrently must never see a spurious
// 412). A present header must still be a well-formed "rev-N" ETag — unlike
// move/recurrences, absence here is a choice, not an error.
func ParseOptionalIfMatchRevision(raw string) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	rev, err := ParseIfMatchRevision(raw)
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

// IssueRevisionConflictError is the error for a write that expected another
// issue revision.
func IssueRevisionConflictError(current int64) error {
	return api.NewError(412, "revision_conflict",
		fmt.Sprintf("issue revision is %d", current), "", nil)
}

// ValidatePriorityRange enforces the 0..4 range at the API layer so callers
// see a 400 validation error rather than the database CHECK's 500. Nil
// priority (clear) is always valid.
func ValidatePriorityRange(priority *int64) error {
	if priority == nil {
		return nil
	}
	if *priority < db.MinPriority || *priority > db.MaxPriority {
		return api.NewError(400, "validation",
			"priority must be between 0 and 4", "0 = highest, 4 = lowest", nil)
	}
	return nil
}

// parsePriorityQuery parses a query-string priority filter. Empty string
// means no filter; otherwise must parse as 0..4. Errors are 400-shaped so
// the wire user sees them as validation failures.
func parsePriorityQuery(raw, field string) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, api.NewError(400, "validation",
			field+" must be an integer 0..4", "", nil)
	}
	if n < db.MinPriority || n > db.MaxPriority {
		return nil, api.NewError(400, "validation",
			field+" must be between 0 and 4", "0 = highest, 4 = lowest", nil)
	}
	return &n, nil
}

// IncludeContains reports whether the comma-separated ?include= value
// names the given token. Whitespace is trimmed; matching is case-
// insensitive on the token side. Spec §7.1.
func IncludeContains(includeParam, token string) bool {
	for part := range strings.SplitSeq(includeParam, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// ParseIfMatchRevision parses an If-Match header in the form `"rev-N"`
// (quoted ETag, where N is the revision integer) and returns N.
// Returns an api.NewError(400, ...) if the value is missing or malformed.
func ParseIfMatchRevision(raw string) (int64, error) {
	if raw == "" {
		return 0, api.NewError(400, "validation", "If-Match header required", "", nil)
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return 0, api.NewError(400, "validation", "If-Match must be a quoted ETag", "", nil)
	}
	inner := raw[1 : len(raw)-1]
	if !strings.HasPrefix(inner, "rev-") {
		return 0, api.NewError(400, "validation", "If-Match must be of the form rev-N", "", nil)
	}
	n, err := strconv.ParseInt(inner[len("rev-"):], 10, 64)
	if err != nil {
		return 0, api.NewError(400, "validation", "If-Match revision is not a valid integer", "", nil)
	}
	return n, nil
}

// NewPlaintextToken returns a new random API token.
func NewPlaintextToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return "kata_" + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// DaemonObservationTime returns the server's current time in UTC.
func DaemonObservationTime(cfg Config) time.Time {
	if cfg.UIClock != nil {
		return cfg.UIClock().UTC()
	}
	return time.Now().UTC()
}

// SafeUILaunchURL returns the browser link to an issue, and false when the web
// origin is not a plain HTTP origin.
func SafeUILaunchURL(manager *WebSessionManager, issueUID string) (string, bool) {
	if manager == nil {
		return "", false
	}
	origin, err := url.Parse(manager.Origin())
	if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" ||
		origin.User != nil || (origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" ||
		origin.Fragment != "" || origin.Opaque != "" {
		return "", false
	}
	origin.Path = "/kata"
	origin.RawPath = ""
	query := url.Values{}
	query.Set("issue", issueUID)
	origin.RawQuery = query.Encode()
	origin.Fragment = "direct=1"
	return origin.String(), true
}
