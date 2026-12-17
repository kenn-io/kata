package db

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"go.kenn.io/kata/internal/config"
)

// MaxFileEvidenceBytes bounds each complete file read for file evidence.
const MaxFileEvidenceBytes = 16 << 20

// FileEvidenceRef identifies a configured source alias and portable relative
// file path. ResolverID, origin, sha256, and size are frozen by the daemon at close time.
type FileEvidenceRef struct {
	Source        string `json:"source"`
	CaptureSHA256 bool   `json:"capture_sha256,omitempty" writeOnly:"true"`
	ResolverID    string `json:"resolver_id,omitempty" readOnly:"true"`
	Path          string `json:"path"`
	Origin        string `json:"origin,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	Size          *int64 `json:"size,omitempty"`
}

func (r FileEvidenceRef) validatePath() error {
	if !config.ValidFileEvidenceSourceAlias(r.Source) || len(r.Path) > 4096 || !fs.ValidPath(r.Path) || r.Path == "." || strings.ContainsAny(r.Path, "\\:\x00") {
		return errors.New("file evidence requires a source alias and canonical portable relative path")
	}
	return nil
}

// ValidateRequest rejects caller-supplied provenance fields.
func (r FileEvidenceRef) ValidateRequest() error {
	if err := r.validatePath(); err != nil {
		return err
	}
	if r.ResolverID != "" || r.Origin != "" || r.SHA256 != "" || r.Size != nil {
		return errors.New("file provenance is daemon-produced; supply only source, path and optional capture_sha256")
	}
	return nil
}

// ValidateRetained checks frozen file provenance without contacting disk.
func (r FileEvidenceRef) ValidateRetained() error {
	if err := r.validatePath(); err != nil {
		return err
	}
	if r.CaptureSHA256 {
		return errors.New("file capture request cannot be retained")
	}
	if r.ResolverID != "" {
		digest, ok := strings.CutPrefix(r.ResolverID, "v1:")
		if !ok || !validFileDigest(digest) {
			return errors.New("invalid file resolver identity")
		}
	}
	if r.Origin == "" || len(r.Origin) > 256 || r.Size == nil || *r.Size < 0 || *r.Size > MaxFileEvidenceBytes {
		return errors.New("inconsistent retained file provenance")
	}
	if r.SHA256 != "" && !validFileDigest(r.SHA256) {
		return errors.New("file sha256 must be 64 lowercase hexadecimal characters")
	}
	return nil
}

func validFileDigest(s string) bool {
	if len(s) != sha256.Size*2 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// FreezeFileEvidence returns a retained copy stamped with origin, size, and
// optional SHA-256 digest from raw.
func FreezeFileEvidence(r FileEvidenceRef, origin string, raw []byte, captureSHA256 bool) FileEvidenceRef {
	size := int64(len(raw))
	out := FileEvidenceRef{
		Source: r.Source,
		Path:   r.Path,
		Origin: origin,
		Size:   &size,
	}
	if captureSHA256 {
		sum := sha256.Sum256(raw)
		out.SHA256 = hex.EncodeToString(sum[:])
	}
	return out
}

// ValidateFileEvidence enforces the file evidence union invariant and checks
// retained provenance before persistence or replay.
func ValidateFileEvidence(evidence []Evidence) error {
	for _, e := range evidence {
		if e.Type != "file" {
			if e.File != nil {
				return errors.New("file payload requires file type")
			}
			continue
		}
		if e.File == nil {
			return errors.New("file reference missing")
		}
		if e.Comment != "" || e.SHA != "" || e.URL != "" || e.Command != "" || len(e.Paths) > 0 || e.Account != "" || e.Rationale != "" || e.IssueRef != "" || e.AttachmentID != "" || e.Attachment != nil {
			return errors.New("file evidence accepts only file reference")
		}
		if err := e.File.ValidateRetained(); err != nil {
			return err
		}
	}
	return nil
}

// validateFileEvidencePayload validates file evidence entries on replayed
// issue.closed events while leaving legacy close evidence shapes opaque.
func validateFileEvidencePayload(payload jsontext.Value) error {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(payload, &fields); err != nil {
		return fmt.Errorf("%w: invalid close payload", ErrFederationIngestValidation)
	}
	var entries []jsontext.Value
	if json.Unmarshal(fields["evidence"], &entries) != nil {
		return nil
	}
	for _, raw := range entries {
		var entry map[string]jsontext.Value
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}
		var kind string
		_ = json.Unmarshal(entry["type"], &kind)
		file, hasFile := entry["file"]
		if kind != "file" && (!hasFile || bytes.Equal(bytes.TrimSpace(file), []byte("null"))) {
			continue
		}
		var e Evidence
		if err := json.Unmarshal(raw, &e, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("%w: invalid file evidence", ErrFederationIngestValidation)
		}
		if err := ValidateFileEvidence([]Evidence{e}); err != nil {
			return fmt.Errorf("%w: %v", ErrFederationIngestValidation, err)
		}
	}
	return nil
}
