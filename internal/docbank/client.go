// Package docbank implements the folder, upload, and immutable-content API used by Kata.
package docbank

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"hash"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/kata/internal/config"
)

// Error exposes only the upstream status, keeping credentials and response details private.
type Error struct {
	Status int
	// Malformed marks a 2xx answer whose body did not decode.
	Malformed bool
}

func (e *Error) Error() string { return "docbank: HTTP " + strconv.Itoa(e.Status) }

// KeyError reports that the daemon could not resolve its own Docbank key, so
// no request was sent. Err may name the key source; keep it out of responses.
type KeyError struct{ Err error }

func (e *KeyError) Error() string {
	if e.Err == nil {
		return "docbank: API key is empty"
	}
	return e.Err.Error()
}

func (e *KeyError) Unwrap() error { return e.Err }

// Client resolves its endpoint and key on every request.
type Client struct {
	target func(context.Context) (base, key string, hc *http.Client, err error)
	// key resolves the configured API key; nil for the local Docbank, whose
	// key comes from its runtime record.
	key func() (string, error)
	// localHome resolves the local Docbank vault path for diagnostics; nil for
	// remote clients.
	localHome func() (string, error)
}

// New returns the client for cfg, or nil when Docbank is not configured.
// cfg must already be normalized.
func New(cfg config.DocbankConfig) *Client {
	switch {
	case !cfg.Enabled():
		return nil
	case cfg.UsesLocal():
		return NewLocalClient(Local{Home: cfg.Home})
	default:
		return NewClient(cfg.URL, cfg.ResolveKey)
	}
}

// NewClient uses the normalized endpoint and resolves credentials on each request.
func NewClient(base string, key func() (string, error)) *Client {
	hc := noRedirectClient(nil)
	c := &Client{key: key}
	c.target = func(ctx context.Context) (string, string, *http.Client, error) {
		k, err := c.resolveKey()
		if err != nil {
			slog.WarnContext(ctx, "docbank request not sent", "err", err)
			return "", "", nil, err
		}
		return base, k, hc, nil
	}
	return c
}

// CheckKey resolves the configured key as a request would, without contacting
// Docbank. A client for the local Docbank has no key source of its own, so
// checked is false.
func (c *Client) CheckKey() (checked bool, err error) {
	if c.key == nil {
		return false, nil
	}
	_, err = c.resolveKey()
	return true, err
}

// LocalHome returns the resolved vault directory for a local Docbank client
// without starting or contacting Docbank. Remote clients return "", false.
func (c *Client) LocalHome() (string, bool) {
	if c == nil || c.localHome == nil {
		return "", false
	}
	home, err := c.localHome()
	if err != nil {
		return "", false
	}
	return home, true
}

func (c *Client) resolveKey() (string, error) {
	key, err := c.key()
	if err != nil || key == "" {
		return "", &KeyError{Err: err}
	}
	return key, nil
}

func noRedirectClient(rt http.RoundTripper) *http.Client {
	return &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *Client) request(ctx context.Context, method, endpoint string, body io.Reader, headers http.Header) (*http.Response, error) {
	base, key, hc, err := c.target(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return nil, &Error{}
	}

	req.Header = headers.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("X-Api-Key", key)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &Error{}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode}
	}
	return resp, nil
}
func (c *Client) json(ctx context.Context, method, endpoint string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return &Error{}
		}
		body = bytes.NewReader(b)
	}
	resp, err := c.request(ctx, method, endpoint, body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Docbank node and version responses can embed up to 8 MiB of source metadata.
	if json.UnmarshalRead(io.LimitReader(resp.Body, 9<<20), out) != nil {
		return &Error{Malformed: true}
	}
	return nil
}

// EnsureFolder creates missing ancestors and returns the final folder ID.
func (c *Client) EnsureFolder(ctx context.Context, folder string) (int64, error) {
	var node Node
	var current strings.Builder
	for segment := range strings.SplitSeq(strings.Trim(folder, "/"), "/") {
		if segment != "" {
			current.WriteString("/" + segment)
		}
		var err error
		node, err = c.ResolvePath(ctx, current.String())
		if e, ok := errors.AsType[*Error](err); ok && e.Status == 404 {
			err = c.json(ctx, "POST", "/api/v1/path/mkdir", map[string]string{"path": current.String()}, &node)
			if e, ok := errors.AsType[*Error](err); ok && e.Status == 409 {
				node, err = c.ResolvePath(ctx, current.String())
			}
		}
		if err != nil {
			return 0, err
		}
	}
	return node.ID, nil
}

// Upload sends Docbank the size and hash it validates and returns its immutable version ID.
func (c *Client) Upload(ctx context.Context, parent int64, name string, body io.Reader, size int64, sha string) (uuid.UUID, error) {
	var envelope bytes.Buffer
	mw := multipart.NewWriter(&envelope)
	if _, err := mw.CreateFormFile("file", name); err != nil {
		return uuid.Nil(), err
	}
	split := envelope.Len()
	if err := mw.Close(); err != nil {
		return uuid.Nil(), err
	}
	stream := io.MultiReader(bytes.NewReader(envelope.Bytes()[:split]), body, bytes.NewReader(envelope.Bytes()[split:]))
	endpoint := "/api/v1/uploads?" + url.Values{"parent_id": {strconv.FormatInt(parent, 10)}, "name": {name}}.Encode()
	resp, err := c.request(ctx, "POST", endpoint, stream, http.Header{"Content-Type": {mw.FormDataContentType()}, "X-Docbank-Blob-Hash": {sha}, "X-Docbank-Blob-Size": {strconv.FormatInt(size, 10)}})
	if err != nil {
		return uuid.Nil(), err
	}
	defer func() { _ = resp.Body.Close() }()
	var receipt struct {
		Node struct {
			VersionID uuid.UUID `json:"current_version_id"`
		} `json:"node"`
	}
	if json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), &receipt) != nil || receipt.Node.VersionID == uuid.Nil() {
		return uuid.Nil(), &Error{}
	}
	return receipt.Node.VersionID, nil
}

// Content verifies immutable bytes against Docbank's blob hash and retains its reported length.
func (c *Client) Content(ctx context.Context, version uuid.UUID) (*http.Response, error) {
	return verifiedContent(c.request(ctx, "GET", "/api/v1/versions/"+version.String()+"/content", nil, nil))
}

func verifiedContent(resp *http.Response, err error) (*http.Response, error) {
	if err != nil {
		return nil, err
	}
	resp.Body = newContentStream(resp.Body, resp.Header.Get("X-Docbank-Blob-Hash"), -1)
	if size, err := strconv.ParseInt(resp.Header.Get("X-Docbank-Blob-Size"), 10, 64); err == nil {
		resp.ContentLength = size
	}
	return resp, nil
}

type contentStream struct {
	io.ReadCloser
	reader   *bufio.Reader
	hash     hash.Hash
	expected string
	size     int64
	count    int64
}

func newContentStream(body io.ReadCloser, expected string, size int64) *contentStream {
	h := sha256.New()
	return &contentStream{ReadCloser: body, reader: bufio.NewReader(io.TeeReader(body, h)), hash: h, expected: expected, size: size}
}

func (s *contentStream) Read(p []byte) (int, error) {
	n, err := s.reader.Read(p)
	s.count += int64(n)
	if err == nil {
		_, err = s.reader.Peek(1)
	}
	if err != nil && err != io.EOF {
		return 0, err
	}
	// Withhold the declared final chunk if lookahead proves there are more
	// bytes. A downstream HTTP reader may stop at Content-Length without ever
	// requesting another chunk, so an EOF-only count check would be too late.
	if s.size >= 0 && (s.count > s.size || s.count == s.size && err == nil || err == io.EOF && s.count != s.size) {
		return 0, ErrContentIntegrity
	}
	// Withhold the last chunk until the complete stream matches Docbank's blob hash.
	if err == io.EOF && s.expected != hex.EncodeToString(s.hash.Sum(nil)) {
		return 0, errors.New("docbank: content digest mismatch")
	}
	return n, err
}
