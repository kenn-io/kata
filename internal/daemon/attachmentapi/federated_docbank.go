package attachmentapi

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/projectscope"
	katauid "go.kenn.io/kata/internal/uid"
)

const federatedDocbankPath = "/api/v1/projects/{project_id}/federation/docbank"

// rootDocbankOrigin uses the project's retained authority across instance restores.
func rootDocbankOrigin(ctx context.Context, cfg httpd.Config, projectID int64) (string, error) {
	project, err := cfg.DB.ProjectByID(ctx, projectID)
	if err != nil {
		return "", httpd.InternalAPIError(err)
	}
	pin, err := cfg.DB.RootAuthority(ctx, project.UID)
	if errors.Is(err, db.ErrNotFound) {
		return cfg.DB.InstanceUID(), nil
	}
	if err != nil {
		return "", httpd.InternalAPIError(err)
	}
	return pin.AuthorityUID, nil
}

func localAttachmentOrigin(ctx context.Context, cfg httpd.Config, projectID int64, origin string) (bool, error) {
	if origin == "" || origin == cfg.DB.InstanceUID() {
		return true, nil
	}
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return false, httpd.InternalAPIError(err)
	}
	hasBinding := err == nil
	// A replica reads named origins from its upstream, even one that matches a
	// former identity of this restored copy: the upstream now owns that vault.
	if hasBinding && binding.Role == db.FederationRoleSpoke {
		return false, nil
	}
	former, err := cfg.DB.FormerInstanceUIDs(ctx)
	if err != nil {
		return false, httpd.InternalAPIError(err)
	}
	if slices.Contains(former, origin) {
		return true, nil
	}
	if !hasBinding || binding.Role != db.FederationRoleHub {
		return false, nil
	}
	authority, err := rootDocbankOrigin(ctx, cfg, projectID)
	return origin == authority, err
}

// A disabled replica is still a replica. Never reinterpret it as a new local
// Docbank origin when an operator suspends its upstream transport.
func docbankUpstream(ctx context.Context, cfg httpd.Config, projectID int64) (*db.FederationBinding, error) {
	binding, err := cfg.DB.FederationBindingByProject(ctx, projectID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, httpd.InternalAPIError(err)
	}
	if binding.Role == db.FederationRoleSpoke && !binding.Enabled {
		return nil, httpd.AttachmentError(503, "federation_offline")
	}
	return &binding, nil
}

func docbankOriginCapabilities(ctx context.Context, cfg httpd.Config, project db.Project, binding *db.FederationBinding, origin string) (api.DocbankServiceCapabilities, error) {
	if binding == nil || binding.Role != db.FederationRoleSpoke {
		if cfg.Docbank == nil {
			return api.DocbankServiceCapabilities{}, httpd.AttachmentError(503, "docbank_not_configured")
		}
		if origin == "" {
			var err error
			origin, err = rootDocbankOrigin(ctx, cfg, project.ID)
			if err != nil {
				return api.DocbankServiceCapabilities{}, err
			}
		} else {
			local, err := localAttachmentOrigin(ctx, cfg, project.ID, origin)
			if err != nil {
				return api.DocbankServiceCapabilities{}, err
			}
			if !local {
				return api.DocbankServiceCapabilities{}, httpd.AttachmentError(409, "attachment_origin_mismatch")
			}
		}
		return api.DocbankServiceCapabilities{Version: 1, ProjectUID: project.UID, Origin: origin}, nil
	}
	query := url.Values{"project_uid": {project.UID}}
	if origin != "" {
		query.Set("origin", origin)
	}
	resp, err := docbankForwardRequest(ctx, cfg, *binding, http.MethodGet, "capabilities", query, nil)
	if err != nil {
		return api.DocbankServiceCapabilities{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var caps api.DocbankServiceCapabilities
	if json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), &caps) != nil || caps.Version != 1 || caps.ProjectUID != project.UID || !katauid.Valid(caps.Origin) {
		return caps, httpd.AttachmentError(503, "docbank_forward_unsupported")
	}
	if binding.RelayConfig != nil && caps.Origin != binding.RelayConfig.AuthorityUID {
		return caps, httpd.AttachmentError(409, "attachment_origin_mismatch")
	}
	return caps, nil
}

// docbankForwardRequest uses the same daemon-owned, origin-pinned credential
// route as synchronous leases. It never copies an incoming Authorization.
func docbankForwardRequest(ctx context.Context, cfg httpd.Config, binding db.FederationBinding, method, suffix string, query url.Values, body io.Reader) (*http.Response, error) {
	remote, credential, err := docbankForwardClient(ctx, cfg, binding)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(suffix, "/uploads") || strings.HasSuffix(suffix, "/content") || strings.HasSuffix(suffix, "/links") {
		remote.Client.Timeout = httpd.AttachmentProxyTimeout
	}
	endpoint := remote.BaseURL + "/api/v1/projects/" + strconv.FormatInt(credential.HubProjectID, 10) + "/federation/docbank/" + suffix
	if len(query) != 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, httpd.AttachmentError(503, "federation_offline")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		if strings.HasSuffix(suffix, "/uploads") {
			req.Header.Set("Content-Type", "application/octet-stream")
		}
	}
	req.Header.Set(db.EventFeaturesHeader, db.SupportedEventFeatures)
	if strings.HasSuffix(suffix, "/links") {
		if err := addDocbankLinkForwardProjectScope(ctx, req); err != nil {
			return nil, err
		}
	} else if err := claimapi.AddClaimForwardProjectScope(ctx, req); err != nil {
		return nil, err
	}
	resp, err := remote.Client.Do(req) //nolint:gosec // G704: destination and credential are pinned to the project's configured upstream origin.
	if err != nil {
		if busy := httpd.ForwardedHubBusy(err); busy != nil {
			return nil, busy
		}
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, httpd.AttachmentError(http.StatusRequestEntityTooLarge, "attachment_too_large")
		}
		return nil, httpd.AttachmentError(503, "federation_offline")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && suffix == "capabilities" {
		return nil, httpd.AttachmentError(503, "docbank_forward_unsupported")
	}
	var envelope api.ErrorEnvelope
	if json.UnmarshalRead(io.LimitReader(resp.Body, 4096), &envelope) != nil || envelope.Error.Code == "" {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, httpd.FederationBridgeHubRejection(resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, httpd.AttachmentError(503, "docbank_forward_unsupported")
		}
		return nil, httpd.AttachmentError(502, "docbank_upstream_failed")
	}
	// Codes are stable API vocabulary; upstream prose can contain private data.
	code := envelope.Error.Code
	if strings.ContainsFunc(code, func(r rune) bool { return r != '_' && r != '.' && (r < 'a' || r > 'z') }) {
		code = "docbank_upstream_failed"
	}
	switch code {
	case "docbank_not_configured", "docbank_hub_not_configured":
		return nil, api.NewError(resp.StatusCode, "docbank_hub_not_configured", "docbank not configured on the project's hub", "run `kata docbank setup` on the project's root hub", nil)
	case "docbank_outside_scope":
		return nil, api.NewError(resp.StatusCode, code, "file is outside the configured Docbank folder", "move the file into the configured folder", nil)
	case "docbank_link_forbidden":
		return nil, httpd.DocbankLinkForbiddenError()
	case "docbank_link_projects_changed":
		return nil, httpd.DocbankLinkProjectsChangedError()
	case "attachment_issue_not_synced":
		return nil, api.NewError(resp.StatusCode, code, "issue is not available at the upstream yet", "sync the project and retry", nil)
	case "claim_denied":
		return nil, api.NewError(resp.StatusCode, code, "lease denied for federated issue mutation", "run kata federation lease acquire <ref>", nil)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, httpd.FederationBridgeHubRejection(resp.StatusCode)
	}
	return nil, httpd.AttachmentError(resp.StatusCode, code)
}

// Resolve the route and its credential together, but release the gate before
// sending a potentially long-lived attachment body.
func docbankForwardClient(ctx context.Context, cfg httpd.Config, binding db.FederationBinding) (*claimapi.ClaimHubClient, config.FederationCredential, error) {
	finish, err := beginDocbankForward(ctx, cfg, binding)
	if err != nil {
		return nil, config.FederationCredential{}, err
	}
	defer finish()
	project, err := cfg.DB.ProjectByID(ctx, binding.ProjectID)
	if err != nil {
		return nil, config.FederationCredential{}, httpd.InternalAPIError(err)
	}
	credential, found, err := cfg.FederationCredentialStore().FederationCredential(ctx, project.UID)
	if err != nil {
		return nil, config.FederationCredential{}, httpd.InternalAPIError(err)
	}
	if !found || binding.HubProjectUID != project.UID || credential.LeavePending || credential.NativeLeave != nil {
		return nil, config.FederationCredential{}, httpd.AttachmentError(503, "federation_offline")
	}
	remote, credential, err := claimapi.NewClaimForwardClient(ctx, binding, credential)
	if err != nil {
		return nil, config.FederationCredential{}, httpd.AttachmentError(503, "federation_offline")
	}
	if remote.TransportErr != nil {
		return nil, config.FederationCredential{}, httpd.AttachmentError(503, "federation_offline")
	}
	return remote, credential, nil
}

// beginDocbankForward pairs the current route and credential under the same
// gate used by rebinds, before any request can carry the credential.
func beginDocbankForward(ctx context.Context, cfg httpd.Config, binding db.FederationBinding) (func(), error) {
	finish, err := claimapi.BeginClaimFederationTransport(ctx, cfg, binding.ProjectID)
	if err != nil {
		return nil, err
	}
	current, err := cfg.DB.FederationBindingByProject(ctx, binding.ProjectID)
	if err != nil || !claimapi.SameDocbankForwardRoute(current, binding) {
		finish()
		return nil, httpd.AttachmentError(http.StatusServiceUnavailable, "federation_offline")
	}
	return finish, nil
}

// ensureDocbankIssueUpstream sends pending issue events before a forwarded write
// only when the claim authority reports that it has not seen the issue yet.
func ensureDocbankIssueUpstream(ctx context.Context, cfg httpd.Config, project db.Project, binding db.FederationBinding, issue db.Issue, result *claimapi.ClaimRefreshResult) error {
	if result != nil && result.Known && !claimapi.SameDocbankForwardRoute(result.Binding, binding) {
		result = nil
	}
	if result != nil && result.Known && !result.Missing {
		return nil
	}
	credential, missing, err := func() (config.FederationCredential, bool, error) {
		finish, err := beginDocbankForward(ctx, cfg, binding)
		if err != nil {
			return config.FederationCredential{}, false, err
		}
		defer finish()
		remote, credential, err := claimapi.ClaimForwardClient(ctx, cfg, binding)
		if err != nil {
			return credential, false, err
		}
		if result != nil && result.Known {
			return credential, true, nil
		}
		_, err = remote.ClaimStatus(ctx, credential.HubProjectID, issue.UID)
		var status *claimapi.ClaimHubStatusError
		if !errors.As(err, &status) || status == nil || status.StatusCode != http.StatusNotFound {
			return credential, false, nil
		}
		code := claimapi.HubStatusErrorCode(status)
		return credential, code == "issue_not_found" || (binding.RelayConfig != nil && code == "hub_claim_failed"), nil
	}()
	if err != nil || !missing {
		return err
	}
	if cfg.FederationSyncOnce == nil {
		return httpd.AttachmentError(http.StatusServiceUnavailable, "federation_offline")
	}
	syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := cfg.FederationSyncOnce(syncCtx, binding, credential); err != nil {
		if busy := httpd.SyncHubBusy(err, binding.HubURL); busy != nil {
			return busy
		}
		return httpd.AttachmentError(http.StatusServiceUnavailable, "federation_offline")
	}
	currentBinding, err := cfg.DB.FederationBindingByProject(ctx, project.ID)
	if err != nil || !claimapi.SameDocbankForwardRoute(currentBinding, binding) {
		return httpd.AttachmentError(http.StatusServiceUnavailable, "federation_offline")
	}
	current, err := httpd.ActiveIssueByRef(ctx, cfg.DB, project.ID, issue.UID, db.IncludeDeletedNo)
	if err != nil {
		return err
	}
	if current.ProjectID != project.ID {
		return httpd.ProjectAccessDenied()
	}
	return nil
}

func forwardDocbankDescriptor(ctx context.Context, cfg httpd.Config, project db.Project, binding *db.FederationBinding, issue db.Issue, result *claimapi.ClaimRefreshResult, expectedOrigin, name string, input *api.LinkAttachmentInput, body io.Reader) (metadata.Attachment, error) {
	if !binding.PushEnabled {
		return metadata.Attachment{}, httpd.FederationReadOnlyError(db.ErrFederatedReadOnly)
	}
	origin := expectedOrigin
	if origin == "" {
		caps, err := docbankOriginCapabilities(ctx, cfg, project, binding, "")
		if err != nil {
			return metadata.Attachment{}, err
		}
		origin = caps.Origin
	}
	if err := ensureDocbankIssueUpstream(ctx, cfg, project, *binding, issue, result); err != nil {
		return metadata.Attachment{}, err
	}
	query := url.Values{"project_uid": {project.UID}, "origin": {origin}}
	suffix := "issues/" + url.PathEscape(issue.UID)
	if input == nil {
		suffix += "/uploads"
		query.Set("name", name)
	} else {
		suffix += "/links"
		forwardInput := *input
		forwardInput.Actor, forwardInput.ReuseExisting = "", false
		encoded, err := json.Marshal(forwardInput)
		if err != nil {
			return metadata.Attachment{}, httpd.InternalAPIError(err)
		}
		body = bytes.NewReader(encoded)
	}
	resp, err := docbankForwardRequest(ctx, cfg, *binding, http.MethodPost, suffix, query, body)
	if err != nil {
		return metadata.Attachment{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var descriptor struct {
		ProjectUID string         `json:"project_uid"`
		Attachment jsontext.Value `json:"attachment"`
	}
	if json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), &descriptor) != nil || descriptor.ProjectUID != project.UID {
		return metadata.Attachment{}, httpd.AttachmentError(502, "attachment_invalid")
	}
	attachment, valid := metadata.Valid(descriptor.Attachment)
	if !valid || attachment.Origin != origin {
		return metadata.Attachment{}, httpd.AttachmentError(502, "attachment_invalid")
	}
	// A rebind during the transfer must not attach a descriptor from a former
	// upstream to this project's newly selected route.
	current, err := docbankUpstream(ctx, cfg, project.ID)
	if err != nil {
		return metadata.Attachment{}, err
	}
	if current == nil || !claimapi.SameDocbankForwardRoute(*current, *binding) {
		return metadata.Attachment{}, httpd.AttachmentError(409, "attachment_origin_mismatch")
	}
	return attachment, nil
}

func addDocbankLinkForwardProjectScope(ctx context.Context, req *http.Request) error {
	// For attachment links, this hop already verified full-vault visibility for
	// the caller. Forward only an explicit X-Kata-Project-Scope limit, not the
	// hop's per-project federation or local-catalog projection, so multi-project
	// hubs do not mistake a relay or partial spoke for a narrowed caller.
	decision, _ := ctx.Value(httpd.ProjectAccessContextKey{}).(*httpd.ProjectAccessDecision)
	if decision == nil || decision.FixedUIDs == nil {
		return nil
	}
	if len(decision.FixedUIDs) == 0 {
		return httpd.ProjectAccessDenied()
	}
	limit, err := json.Marshal(decision.FixedUIDs)
	if err != nil {
		return err
	}
	req.Header.Add(projectscope.Header, string(limit))
	return nil
}

func exposedDocbankNode(cfg httpd.Config, node docbank.Node) error {
	if node.TrashedAt != "" {
		return httpd.AttachmentError(410, "attachment_content_missing")
	}
	folder := path.Clean("/" + strings.Trim(cfg.DocbankFolder, "/"))
	if node.Path == "" || !strings.HasPrefix(node.Path, "/") || path.Clean(node.Path) != node.Path || strings.ContainsAny(node.Path, "\\\x00") {
		return httpd.AttachmentError(502, "docbank_scope_unavailable")
	}
	if folder != "/" && node.Path != folder && !strings.HasPrefix(node.Path, folder+"/") {
		return api.NewError(http.StatusForbidden, "docbank_outside_scope", "file is outside the configured Docbank folder", "move the file into the configured folder", nil)
	}
	return nil
}
