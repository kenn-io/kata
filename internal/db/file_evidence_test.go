package db

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileEvidenceRef_RequestRejectsProvenanceAndBadPaths(t *testing.T) {
	for _, raw := range []string{
		`{"source":"docs","path":"notes.md","origin":"inst-1"}`,
		`{"source":"docs","path":"notes.md","sha256":"deadbeef"}`,
		`{"source":"docs","path":"notes.md","size":0}`,
		`{"source":"docs","path":"../secret.txt"}`,
		`{"source":"docs","path":"/etc/passwd"}`,
		`{"source":"docs","path":"."}`,
		`{"source":"docs","path":"dir\\file.txt"}`,
		`{"source":"bad alias","path":"notes.md"}`,
	} {
		var ref FileEvidenceRef
		require.NoError(t, json.Unmarshal([]byte(raw), &ref), "raw=%s", raw)
		assert.Error(t, ref.ValidateRequest(), "expected rejection for %s", raw)
	}

	var valid FileEvidenceRef
	require.NoError(t, json.Unmarshal([]byte(`{"source":"docs","path":"sub/report.txt"}`), &valid))
	assert.NoError(t, valid.ValidateRequest())
}

func TestFileEvidenceRef_RetainedValidation(t *testing.T) {
	frozen := FreezeFileEvidence(FileEvidenceRef{Source: "docs", Path: "report.txt"}, "inst-1", []byte("hello"), true)
	assert.NoError(t, frozen.ValidateRetained())
	assert.Equal(t, int64(5), *frozen.Size)
	assert.Len(t, frozen.SHA256, 64)

	badDigest := frozen
	badDigest.SHA256 = strings.ToUpper(frozen.SHA256)
	assert.Error(t, badDigest.ValidateRetained())

	badOrigin := frozen
	badOrigin.Origin = ""
	assert.Error(t, badOrigin.ValidateRetained())
}

func TestFileEvidenceCaptureRequestWireCompatibility(t *testing.T) {
	ref := FileEvidenceRef{Source: "docs", Path: "a.txt"}
	raw, err := json.Marshal(ref)
	require.NoError(t, err)
	assert.JSONEq(t, `{"source":"docs","path":"a.txt"}`, string(raw))
	ref.CaptureSHA256 = true
	raw, err = json.Marshal(ref)
	require.NoError(t, err)
	assert.JSONEq(t, `{"source":"docs","path":"a.txt","capture_sha256":true}`, string(raw))
	frozen := FreezeFileEvidence(ref, "instance", []byte("test"), true)
	raw, err = json.Marshal(frozen)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "capture_sha256")
}

func TestValidateFileEvidencePayload_RejectsInvalidAndPreservesLegacy(t *testing.T) {
	legacy := jsontext.Value(`{"reason":"done","evidence":[{"type":"commit","sha":"abcdef1"}]}`)
	assert.NoError(t, validateFileEvidencePayload(legacy))

	validFile := jsontext.Value(`{"reason":"done","evidence":[{"type":"file","file":{"source":"docs","path":"a.txt","origin":"inst-1","size":4}}]}`)
	assert.NoError(t, validateFileEvidencePayload(validFile))

	badFile := jsontext.Value(`{"reason":"done","evidence":[{"type":"file","file":{"source":"docs","path":"../escape","origin":"inst-1","size":4}}]}`)
	assert.ErrorIs(t, validateFileEvidencePayload(badFile), ErrFederationIngestValidation)

	mismatched := jsontext.Value(`{"reason":"done","evidence":[{"type":"commit","sha":"abcdef1","file":{"source":"docs","path":"a.txt","origin":"inst-1","size":4}}]}`)
	assert.ErrorIs(t, validateFileEvidencePayload(mismatched), ErrFederationIngestValidation)
}

func TestFileEvidenceRemoteReplay(t *testing.T) {
	for _, tc := range []struct {
		extra string
		valid bool
	}{
		{`"resolver_id":"v1:` + strings.Repeat("a", 64) + `"`, true},
		{`"resolver_id":"v2:other"`, false},
		{`"capture_sha256":true`, false},
	} {
		payload := jsontext.Value(`{"evidence":[{"type":"file","file":{"source":"reports","path":"a.txt","origin":"inst-1","size":4,` + tc.extra + `}}]}`)
		assert.Equal(t, tc.valid, validateFileEvidencePayload(payload) == nil, tc.extra)
	}
}
