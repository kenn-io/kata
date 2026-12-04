package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/pkg/client/generated"
	"go.kenn.io/kit/atomicfile"
)

// attachmentTransferTimeout bounds one upload or download. The daemon's own
// upload proxy allows 75 minutes, so the TUI's 5s request budget would cut off
// any file that is not tiny.
const attachmentTransferTimeout = 75 * time.Minute

// attachmentAPI is the optional client surface behind the Attachments section.
// Paths are local filesystem paths: the transfer streams between the file and
// the daemon without holding the content in memory.
type attachmentAPI interface {
	// UploadAttachment sends the file at path as an attachment named after its
	// base name.
	UploadAttachment(ctx context.Context, projectID int64, ref, actor, path string) (*MutationResp, error)
	// SaveAttachment writes the attachment's content to dest, which must not
	// exist. size is the byte count the issue's reference records.
	SaveAttachment(ctx context.Context, projectID int64, ref, attachmentID string, size int64, dest string) error
	// UnlinkAttachment clears the issue's reference to the attachment, guarded
	// by If-Match on the revision the caller read.
	UnlinkAttachment(ctx context.Context, projectID int64, ref, attachmentID, actor string, ifMatchRevision int64) (*MutationResp, error)
}

// transferClient is the daemon client without its overall request timeout: a
// large body outlives the TUI's 5s default. It shares the transport, so the
// target and credential are the ones the TUI already uses.
func (c *Client) transferClient() (*http.Client, error) {
	hc := c.httpClient()
	if hc == nil {
		return nil, errors.New("daemon client is not initialized")
	}
	long := *hc
	long.Timeout = 0
	return &long, nil
}

// doTransfer sends a transfer request with the local-daemon recovery and error
// wrapping sendRequest gives every other request. Only the save GET is replayed
// after a restart: retryLocalTransportFailure never replays an upload body.
// Errors name the path alone, because the upload's query carries the actor and
// the file name.
func (c *Client) doTransfer(ctx context.Context, hc *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := hc.Do(req) //nolint:gosec // G704: the request targets the daemon selected by the local TUI.
	if err == nil {
		return resp, nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	if _, profileTransport := hc.Transport.(localProfileTransport); profileTransport {
		return nil, fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
	}
	bare := req.Clone(ctx)
	bare.URL.RawQuery = ""
	return c.retryLocalTransportFailure(ctx, bare, err, true)
}

func (c *Client) attachmentsURL(projectID int64, ref string) string {
	return fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/attachments", c.base, projectID, url.PathEscape(ref))
}

// UploadAttachment streams the file to the daemon with its Content-Length set.
func (c *Client) UploadAttachment(ctx context.Context, projectID int64, ref, actor, path string) (*MutationResp, error) {
	// Every check before the request goes out is a mutationPreflightError: a
	// local failure sends nothing, so the undo history stays.
	// Stat before opening: opening a FIFO blocks until a writer appears.
	if info, err := os.Stat(path); err != nil {
		return nil, &mutationPreflightError{err}
	} else if !info.Mode().IsRegular() {
		return nil, &mutationPreflightError{fmt.Errorf("%s is not a regular file", path)}
	}
	file, err := os.Open(path) //nolint:gosec // The operator selects the source file.
	if err != nil {
		return nil, &mutationPreflightError{err}
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, &mutationPreflightError{err}
	}
	if !info.Mode().IsRegular() {
		return nil, &mutationPreflightError{fmt.Errorf("%s is not a regular file", path)}
	}
	hc, err := c.transferClient()
	if err != nil {
		return nil, &mutationPreflightError{err}
	}
	ctx, cancel := context.WithTimeout(ctx, attachmentTransferTimeout)
	defer cancel()
	query := url.Values{"name": {filepath.Base(path)}, "actor": {actor}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.attachmentsURL(projectID, ref)+"?"+query.Encode(), file)
	if err != nil {
		return nil, &mutationPreflightError{err}
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.doTransfer(ctx, hc, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, decodeError(raw, resp.StatusCode, req.Method, req.URL.Path)
	}
	var out struct {
		ID string `json:"attachment_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode upload response: %w", err)
	}
	if out.ID == "" {
		return nil, errors.New("upload response named no attachment")
	}
	return &MutationResp{Changed: true}, nil
}

// SaveAttachment streams the attachment to a temp file beside dest, checks its
// size against the reference, and publishes it without replacing anything.
func (c *Client) SaveAttachment(ctx context.Context, projectID int64, ref, attachmentID string, size int64, dest string) error {
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("%s already exists", dest)
	} else if !os.IsNotExist(err) {
		return err
	}
	hc, err := c.transferClient()
	if err != nil {
		return err
	}
	// Created before the request so an unwritable destination fails before any
	// download, and every later error or cancel removes it.
	temp, err := os.CreateTemp(filepath.Dir(dest), ".kata-attachment-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()
	ctx, cancel := context.WithTimeout(ctx, attachmentTransferTimeout)
	defer cancel()
	endpoint := c.attachmentsURL(projectID, ref) + "/" + url.PathEscape(attachmentID) + "/content"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.doTransfer(ctx, hc, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return decodeError(raw, resp.StatusCode, req.Method, req.URL.Path)
	}
	n, err := io.Copy(temp, io.LimitReader(resp.Body, size+1))
	if err != nil {
		return err
	}
	if n != size {
		return errors.New("attachment integrity failure")
	}
	if err = temp.Close(); err != nil {
		return err
	}
	return atomicfile.PublishNoReplace(temp.Name(), dest)
}

// UnlinkAttachment sets the attachment's reference key to null in one metadata
// request guarded by If-Match. A stale revision comes back as a 412 *APIError
// and changes nothing.
func (c *Client) UnlinkAttachment(ctx context.Context, projectID int64, ref, attachmentID, actor string, ifMatchRevision int64) (*MutationResp, error) {
	apiClient, err := c.generatedClient()
	if err != nil {
		return nil, err
	}
	etag := fmt.Sprintf(`"rev-%d"`, ifMatchRevision)
	wire, callErr := apiClient.PatchIssueMetadataWithResponse(ctx, &generated.PatchIssueMetadataRequestOptions{
		PathParams: &generated.PatchIssueMetadataPath{ProjectID: projectID, Ref: ref},
		Header:     &generated.PatchIssueMetadataHeaders{IfMatch: &etag},
		Body:       &generated.PatchIssueMetadataBody{Actor: &actor, Patch: map[string]any{metadata.AttachmentPrefix + attachmentID: nil}},
	})
	if wire == nil {
		return nil, callErr
	}
	var resp MutationResp
	if err := decodeGeneratedResponse(wire.HTTPResponse, wire.Body, callErr, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
