// Package notification owns the metadata contract shared by kata notify,
// kata inbox, and daemon-generated due-date attention requests.
package notification

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/teammate"
)

const (
	// KeyPrefix identifies metadata entries consumed by kata inbox.
	KeyPrefix = "notify."
	// RecipientMaxBytes limits the UTF-8 byte length of an inbox recipient.
	RecipientMaxBytes = 128
	// MessageMaxBytes limits the UTF-8 byte length of an inbox message.
	MessageMaxBytes = 1024
	// WebActor is who the web UI writes as when the daemon derives no actor.
	WebActor = "kata-web"
)

// unblockedMessage is the whole message of an unblock request. It names no
// blocker. The request lists the blockers in the issue's own project under
// blockers, and OtherProjectBlocker for any blocker elsewhere, so a read hides
// it from a caller who may not read every blocker: the request appears when
// they close.
const unblockedMessage = "No open blockers remain."

// OtherProjectBlocker stands in an unblock request's blockers list for every
// blocker in another project. It names no issue, so restricted reads always
// hide the request, and the stored request, which federation replicates with
// the project, carries no other project's UID.
const OtherProjectBlocker = "*"

// Kind identifies the planning date that generated an automatic notification.
type Kind string

const (
	// Scheduled identifies a notification generated from scheduled_on.
	Scheduled Kind = "scheduled_on"
	// Deadline identifies a notification generated from deadline_on.
	Deadline Kind = "deadline_on"
	// Unblocked identifies a notification generated when an opted-in issue
	// loses its last open blocker. Its source value is the comma-joined
	// sorted blockers list.
	Unblocked Kind = "unblocked"
)

// Value is the JSON payload stored in a notify.* metadata entry.
type Value struct {
	From      string `json:"from"`
	Teammate  string `json:"teammate,omitempty"`
	Message   string `json:"message"`
	Re        string `json:"re,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Broadcast bool   `json:"broadcast,omitzero"`
}

// systemValue is the payload of an automatic request. Only an unblock request
// lists blockers.
type systemValue struct {
	From     string   `json:"from"`
	Teammate string   `json:"teammate,omitempty"`
	Message  string   `json:"message"`
	Blockers []string `json:"blockers,omitempty"`
}

// DecodeValue reads an inbox entry without letting malformed optional fields
// hide a usable request. invalidTeammate lets clients report discarded attribution.
func DecodeValue(raw jsontext.Value) (value Value, invalidTeammate bool, err error) {
	var fields struct {
		From      string         `json:"from"`
		Message   string         `json:"message"`
		Teammate  jsontext.Value `json:"teammate"`
		Re        jsontext.Value `json:"re"`
		Kind      jsontext.Value `json:"kind"`
		Broadcast jsontext.Value `json:"broadcast"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return Value{}, false, err
	}
	if strings.TrimSpace(fields.From) == "" || strings.TrimSpace(fields.Message) == "" {
		return Value{}, false, errors.New("notification requires a sender and message")
	}
	value.From, value.Message = fields.From, fields.Message
	if len(fields.Teammate) > 0 && (json.Unmarshal(fields.Teammate, &value.Teammate) != nil || teammate.Validate(value.Teammate) != nil) {
		value.Teammate = ""
		invalidTeammate = true
	}
	_ = json.Unmarshal(fields.Re, &value.Re)
	_ = json.Unmarshal(fields.Kind, &value.Kind)
	_ = json.Unmarshal(fields.Broadcast, &value.Broadcast)
	return value, invalidTeammate, nil
}

// Automatic describes a system-generated notification recognized from metadata.
type Automatic struct {
	Recipient   string
	Kind        Kind
	SourceValue string
}

// NormalizeRecipient validates and canonicalizes an inbox recipient.
func NormalizeRecipient(raw string) (string, error) {
	recipient := strings.TrimSpace(raw)
	if recipient == "" {
		return "", errors.New("recipient must not be blank")
	}
	if !utf8.ValidString(recipient) || len(recipient) > RecipientMaxBytes {
		return "", errors.New("recipient must be valid UTF-8 and at most 128 bytes")
	}
	if strings.ContainsFunc(recipient, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) {
		return "", errors.New("recipient must not contain control characters")
	}
	return recipient, nil
}

// MetadataKey returns the notify.* metadata key for a normalized recipient.
func MetadataKey(recipient string) string {
	return KeyPrefix + base64.RawURLEncoding.EncodeToString([]byte(recipient))
}

// MarshalSystem builds the exact payload for a reached planning date, or for
// an unblock request from its comma-joined blocker UIDs.
func MarshalSystem(kind Kind, sourceValue string) (jsontext.Value, error) {
	value := systemValue{From: "system", Message: unblockedMessage}
	if kind == Unblocked {
		blockers, ok := parseBlockers(sourceValue)
		if !ok {
			return nil, errors.New("invalid automatic notification source")
		}
		value.Blockers = blockers
	} else {
		prefix, ok := messagePrefix(kind)
		if !ok || !validSourceValue(kind, sourceValue) {
			return nil, errors.New("invalid automatic notification source")
		}
		value.Message = prefix + sourceValue
	}
	encoded, err := json.Marshal(value)
	return jsontext.Value(encoded), err
}

// parseBlockers splits an unblock source value into its blockers list: ULIDs
// in strictly increasing order, led by OtherProjectBlocker when a blocker is
// in another project.
func parseBlockers(sourceValue string) ([]string, bool) {
	if sourceValue == "" {
		return nil, false
	}
	blockers := strings.Split(sourceValue, ",")
	for i, uid := range blockers {
		if (len(uid) != 26 && (uid != OtherProjectBlocker || i > 0)) || (i > 0 && blockers[i-1] >= uid) {
			return nil, false
		}
	}
	return blockers, true
}

// ParseAutomatic recognizes only exact system-generated notification payloads.
func ParseAutomatic(key string, raw jsontext.Value) (Automatic, bool) {
	recipient, ok := recipientFromKey(key)
	if !ok {
		return Automatic{}, false
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil {
		return Automatic{}, false
	}
	_, hasBlockers := fields["blockers"]
	want := 2
	if hasBlockers {
		want = 3
	}
	if len(fields) != want {
		return Automatic{}, false
	}
	if _, ok := fields["from"]; !ok {
		return Automatic{}, false
	}
	if _, ok := fields["message"]; !ok {
		return Automatic{}, false
	}
	var value systemValue
	if json.Unmarshal(raw, &value) != nil || value.From != "system" || value.Teammate != "" {
		return Automatic{}, false
	}
	if value.Message == unblockedMessage {
		sourceValue := strings.Join(value.Blockers, ",")
		if _, ok := parseBlockers(sourceValue); !ok {
			return Automatic{}, false
		}
		return Automatic{Recipient: recipient, Kind: Unblocked, SourceValue: sourceValue}, true
	}
	if hasBlockers {
		return Automatic{}, false
	}
	for _, kind := range []Kind{Scheduled, Deadline} {
		prefix, _ := messagePrefix(kind)
		sourceValue, found := strings.CutPrefix(value.Message, prefix)
		if found && validSourceValue(kind, sourceValue) {
			return Automatic{Recipient: recipient, Kind: kind, SourceValue: sourceValue}, true
		}
	}
	return Automatic{}, false
}

func recipientFromKey(key string) (string, bool) {
	encoded, ok := strings.CutPrefix(key, KeyPrefix)
	if !ok || encoded == "" {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	recipient, err := NormalizeRecipient(string(raw))
	return recipient, err == nil && MetadataKey(recipient) == key
}

func validSourceValue(kind Kind, value string) bool {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false
	}
	return metadata.Validate(metadata.IssueRegistry, string(kind), encoded) == nil
}

func messagePrefix(kind Kind) (string, bool) {
	switch kind {
	case Scheduled:
		return "Scheduled date reached: ", true
	case Deadline:
		return "Deadline reached: ", true
	default:
		return "", false
	}
}

// AttentionOnlyDiff reports whether an issue.metadata_updated payload changes
// only notification slots. Such a change asks someone to look at an issue; it
// is communication like a comment, not leased work on the issue.
func AttentionOnlyDiff(payload jsontext.Value) bool {
	var decoded struct {
		Diff map[string]jsontext.Value `json:"diff"`
	}
	if json.Unmarshal(payload, &decoded) != nil || len(decoded.Diff) == 0 {
		return false
	}
	for key := range decoded.Diff {
		if !strings.HasPrefix(key, KeyPrefix) {
			return false
		}
	}
	return true
}

// AnswerKey stores the latest answer when another request occupies the slot.
func AnswerKey(slotKey string) string { return slotKey + ".answer" }
