package cli

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/notification"
	"go.kenn.io/kata/internal/textsafe"
)

// MetaIssueWire is the minimal shared decode of the show-issue response body
// (`{"issue": {...}}`) used by meta, wait, and the attention hook: short_id,
// status, metadata, and revision are the only fields those consumers read.
// show.go keeps its own richer struct for the full `kata show` surface. Status
// is unused by meta but lets waitFetchState and liveAttnDaemon.lookup decode the
// lifecycle status through the same struct instead of anonymous copies. The
// content fields, ProjectID and RecurrenceID are read by kata schedule --repeat.
type MetaIssueWire struct {
	ClosedReason *string                   `json:"closed_reason"`
	ProjectID    int64                     `json:"project_id"`
	UID          string                    `json:"uid"`
	ShortID      string                    `json:"short_id"`
	Status       string                    `json:"status"`
	Title        string                    `json:"title"`
	Body         string                    `json:"body"`
	Priority     *int64                    `json:"priority"`
	Metadata     map[string]jsontext.Value `json:"metadata"`
	Revision     int64                     `json:"revision"`
	RecurrenceID *int64                    `json:"recurrence_id"`
}

// MetaShowResponse is an issue response with its metadata.
type MetaShowResponse struct {
	Issue MetaIssueWire `json:"issue"`
}

// ParseMetaValue converts a flag value to JSON. With asJSON, raw must already
// be JSON.
func ParseMetaValue(raw string, asJSON bool, nullMessage string) (jsontext.Value, error) {
	if !asJSON {
		bs, err := json.Marshal(raw)
		return jsontext.Value(bs), err
	}
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	var v jsontext.Value
	if err := json.UnmarshalDecode(dec, &v); err != nil {
		return nil, &Error{
			Message:  "invalid JSON for --json-value: " + err.Error(),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	var extra any
	if err := json.UnmarshalDecode(dec, &extra); err == nil {
		return nil, &Error{
			Message:  "invalid JSON for --json-value: trailing data",
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	} else if err != io.EOF {
		return nil, &Error{
			Message:  "invalid JSON for --json-value: " + err.Error(),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	if v.Kind() == 'n' {
		return nil, &Error{
			Message:  nullMessage,
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	compact := jsontext.Value(raw)
	if err := compact.Compact(); err != nil {
		return nil, &Error{
			Message:  "invalid JSON for --json-value: " + err.Error(),
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	return compact, nil
}

// ValidateMetaIfMatchFlag distinguishes an absent --if-match (unconditional
// write, the deliberate default) from a present-but-blank value, which is
// almost always a scripting bug (e.g. an unset shell variable interpolated
// into the flag) rather than an intentional unconditional request. The
// daemon already rejects a present-but-empty If-Match header the same way
// (see internal/daemon/issueapi/handlers_metadata.go); this catches it client-side
// before any request is sent.
func ValidateMetaIfMatchFlag(cmd *cobra.Command, ifMatch string) error {
	if cmd.Flags().Changed("if-match") && strings.TrimSpace(ifMatch) == "" {
		return &Error{
			Message:  "--if-match must not be blank; omit the flag for an unconditional write",
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	return nil
}

// NormalizeMetaIfMatch converts a revision such as 3 or rev-3 to an If-Match
// value.
func NormalizeMetaIfMatch(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.Trim(raw, `"`)
	raw = strings.TrimPrefix(raw, "rev-")
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return "", &Error{
			Message:  "--if-match must be a revision like 7 or rev-7",
			Kind:     KindValidation,
			ExitCode: ExitValidation,
		}
	}
	return fmt.Sprintf(`"rev-%d"`, n), nil
}

// PrintMetaTextValue prints a metadata value as text.
func PrintMetaTextValue(cmd *cobra.Command, value jsontext.Value) error {
	var s string
	if err := json.Unmarshal(value, &s); err == nil {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(s))
		return err
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(string(value)))
	return err
}

// CompactRaw removes the whitespace from raw, or returns it unchanged when it
// does not parse.
func CompactRaw(raw jsontext.Value) jsontext.Value {
	buf := raw.Clone()
	if err := buf.Compact(); err != nil {
		return raw
	}
	return buf
}

// NormalizeNotificationRecipient checks a recipient name and returns its
// stored form.
func NormalizeNotificationRecipient(raw string) (string, error) {
	recipient, err := notification.NormalizeRecipient(raw)
	if err != nil && strings.TrimSpace(raw) == "" {
		return "", NotificationValidationError("--to must not be blank")
	}
	if err != nil {
		return "", NotificationValidationError(err.Error())
	}
	return recipient, nil
}

// NotificationValidationError returns a validation error about a notification.
func NotificationValidationError(message string) *Error {
	return &Error{Message: message, Kind: KindValidation, ExitCode: ExitValidation}
}

const (
	// AttentionKey / AttentionMsgKey are the flat (dotted) metadata keys the
	// attention convention writes; opaque to the daemon.
	AttentionKey = "work.attention"
	// AttentionMsgKey holds the message that goes with AttentionKey.
	AttentionMsgKey = "work.attention_msg"
)

// DecodeJSONString unwraps a JSON string metadata value, returning "" for
// absent, null, or non-string values (attention values are opaque strings).
func DecodeJSONString(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}
