package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/db"
)

func TestCloseTranscript_AbsentPreservesLegacyRetryFingerprint(t *testing.T) {
	// A receipt issued before transcript support must still replay. Keep the
	// previous fingerprint document as the independent compatibility oracle.
	legacy := struct {
		IssueUID   string         `json:"issue_uid"`
		RequestRef string         `json:"request_ref"`
		Actor      string         `json:"actor"`
		Reason     string         `json:"reason"`
		Message    string         `json:"message"`
		Source     string         `json:"source"`
		Evidence   []api.Evidence `json:"evidence"`
		DryRun     bool           `json:"dry_run"`
		IfMatchRev *int64         `json:"if_match_revision"`
	}{IssueUID: "example-issue", RequestRef: "abc4", Actor: "worker", Reason: "done", Message: "Implemented the example behavior and ran the focused tests.", Evidence: []api.Evidence{{Type: api.EvidenceTest, Command: "go test ./internal/example"}}, IfMatchRev: new(int64(7))}
	encoded, err := json.Marshal(legacy)
	require.NoError(t, err)
	sum := sha256.Sum256(encoded)
	got := closeIdempotencyFingerprint(legacy.IssueUID, legacy.RequestRef, legacy.Actor, legacy.Reason, legacy.Message, legacy.Source, legacy.Evidence, legacy.DryRun, legacy.IfMatchRev, nil)
	require.Equal(t, hex.EncodeToString(sum[:]), got)
}

func TestCloseFileEvidenceLegacyRetryFingerprint(t *testing.T) {
	// The pre-capture fingerprint document did not contain capture_sha256.
	legacy := `{"issue_uid":"issue","request_ref":"ref","actor":"worker","reason":"done","message":"verified","source":"","evidence":[{"type":"file","file":{"source":"docs","path":"a.txt"}}],"dry_run":false,"if_match_revision":null}`
	sum := sha256.Sum256([]byte(legacy))
	evidence := []api.Evidence{{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "docs", Path: "a.txt"}}}
	got := closeIdempotencyFingerprint("issue", "ref", "worker", "done", "verified", "", evidence, false, nil, nil)
	require.Equal(t, hex.EncodeToString(sum[:]), got)
}

func TestCloseFileEvidenceCaptureRetryIdentity(t *testing.T) {
	evidence := []api.Evidence{{Type: api.EvidenceFile, File: &db.FileEvidenceRef{Source: "docs", Path: "a.txt"}}}
	fingerprint := func() string {
		return closeIdempotencyFingerprint("issue", "ref", "worker", "done", "verified", "", evidence, false, nil, nil)
	}
	without := fingerprint()
	evidence[0].File.CaptureSHA256 = true
	require.NotEqual(t, without, fingerprint())
	evidence[0].File.CaptureSHA256 = false
	require.Equal(t, without, fingerprint())
}
