package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/httpurl"
)

// A reference binds the alias on its originating daemon to one versioned
// route without publishing the operator's network configuration.
func resolverID(endpoint, projectUID string) string {
	return fmt.Sprintf("v1:%x", sha256.Sum256([]byte(endpoint+"\x00"+projectUID)))
}

// Both the original close and the issue's current project must still have
// access. Check before loading a credential or sending the path anywhere.
func readEvidenceSource(ctx context.Context, source config.FileEvidenceSource, endpoint string, expectedResolverID *string, ref db.FileEvidenceRef, projectUID string, historical bool, maxBytes int64) ([]byte, string) {
	if source.ResolverURL == "" {
		if expectedResolverID != nil && *expectedResolverID != "" {
			return nil, "unreachable"
		}
		if historical {
			return nil, "history-unavailable"
		}
		raw, status := readLocalFile(source.Root, ref.Path, maxBytes)
		return raw, status
	}
	if !slices.Contains(source.ProjectUIDs, projectUID) {
		return nil, "grant-denied"
	}
	if expectedResolverID != nil && !slices.ContainsFunc(source.ProjectUIDs, func(uid string) bool { return *expectedResolverID == resolverID(endpoint, uid) }) {
		return nil, "unreachable"
	}
	var digest string
	if historical {
		if ref.SHA256 == "" {
			return nil, "history-unavailable"
		}
		digest = ref.SHA256
	}
	raw, status := readRemoteFile(ctx, endpoint, source.TokenFile, ref.Source, ref.Path, digest, maxBytes)
	return raw, status
}

func readRemoteFile(ctx context.Context, endpoint, tokenFile, alias, path, digest string, maxBytes int64) ([]byte, string) {
	payload, err := json.Marshal(struct {
		Version int    `json:"version"`
		Source  string `json:"source"`
		Path    string `json:"path"`
		SHA256  string `json:"sha256,omitempty"`
	}{1, alias, path, digest})
	if err != nil {
		return nil, "invalid"
	}
	token, _, err := config.ResolveSecret("", tokenFile, "")
	if err != nil {
		return nil, "unreachable"
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: httpurl.TransportFor(endpoint), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	origin, err := httpurl.CanonicalHTTPOrigin(endpoint)
	if err != nil {
		return nil, "unreachable"
	}
	client.Transport = (config.BearerPolicy{}).Transport(client.Transport, token, origin)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, "unreachable"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "unreachable"
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("Kata-File-Evidence") != "1" {
		return nil, "unreachable"
	}
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, "missing"
	case http.StatusGone:
		return nil, "history-unavailable"
	case http.StatusConflict:
		return nil, "changed-during-read"
	case http.StatusRequestEntityTooLarge:
		return nil, "too-large"
	case http.StatusOK:
	default:
		return nil, "unreachable"
	}
	if resp.ContentLength < 0 || resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Range") != "" {
		return nil, "unreachable"
	}
	if resp.ContentLength > maxBytes {
		return nil, "too-large"
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || int64(len(raw)) != resp.ContentLength {
		return nil, "unreachable"
	}
	return raw, "ok"
}
