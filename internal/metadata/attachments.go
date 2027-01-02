package metadata

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	"go.kenn.io/kata/internal/uid"
)

// AttachmentPrefix gives each file an independent, opaque metadata key.
const AttachmentPrefix = "attachment."

// Attachment refers to an immutable Docbank content version.
type Attachment struct {
	// Origin is the serving Kata instance UID. Empty means a legacy reference.
	Origin         string    `json:"origin,omitempty"`
	Name           string    `json:"name"`
	MediaType      string    `json:"media_type"`
	Size           int64     `json:"size"`
	DocbankVersion uuid.UUID `json:"docbank_version"`
	// SHA256 is the lowercase hex SHA-256 digest of the immutable content.
	// Empty means a legacy reference saved before checksum pinning.
	SHA256 string `json:"sha256,omitempty"`
}

// rejectNull refuses a null size, which would otherwise decode as zero bytes.
var rejectNull = json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ *int64) error {
	if dec.PeekKind() == 'n' {
		return errors.New("size is null")
	}
	return errors.ErrUnsupported
}))

// Valid decodes supported references at use time. Storage remains opaque.
// A missing size keeps the -1 sentinel and fails the size check.
func Valid(raw jsontext.Value) (Attachment, bool) {
	e := Attachment{Size: -1}
	if json.Unmarshal(raw, &e, json.RejectUnknownMembers(true), rejectNull) != nil {
		return e, false
	}
	var fields map[string]jsontext.Value
	_ = json.Unmarshal(raw, &fields)
	if origin, exists := fields["origin"]; exists && (len(origin) == 0 || origin[0] != '"' || !uid.Valid(e.Origin)) {
		return e, false
	}
	if sha, exists := fields["sha256"]; exists && (len(sha) == 0 || sha[0] != '"' || !ValidAttachmentSHA256(e.SHA256)) {
		return e, false
	}
	return e, ValidAttachmentName(e.Name) && e.MediaType != "" && e.Size >= 0 && e.DocbankVersion != uuid.Nil()
}

// ValidAttachmentSHA256 checks that s is a 64-character lowercase hex SHA-256 digest.
func ValidAttachmentSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ValidAttachmentName checks the basename shared by uploads and stored references.
func ValidAttachmentName(name string) bool {
	return utf8.ValidString(name) && name != "" && len(name) <= 255 && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`) && !strings.ContainsFunc(name, unicode.IsControl)
}

// HasNonNullAttachmentKey reports whether values sets any attachment.* key to
// a non-null JSON value. Setting an attachment.* key to null unlinks an
// existing attachment and does not introduce a new vault reference.
func HasNonNullAttachmentKey(values map[string]jsontext.Value) bool {
	for key, raw := range values {
		if !strings.HasPrefix(key, AttachmentPrefix) {
			continue
		}
		if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		return true
	}
	return false
}

// HasNonNullAttachmentKeyJSON reports whether a JSON metadata object sets any
// attachment.* key to a non-null value. Invalid JSON or non-object values
// return false so the caller's normal schema validation rejects them as 400.
func HasNonNullAttachmentKeyJSON(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var values map[string]jsontext.Value
	if json.Unmarshal(trimmed, &values) != nil {
		return false
	}
	return HasNonNullAttachmentKey(values)
}
