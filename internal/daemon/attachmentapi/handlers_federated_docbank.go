package attachmentapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/metadata"
)

func authorizeDocbankService(ctx context.Context, cfg httpd.Config, in api.DocbankServiceRequest, capabilities, operation string) (context.Context, db.Project, httpd.FederationPrincipal, error) {
	ctx, principal, err := httpd.AuthorizeFederationRequestForCapabilities(ctx, cfg, in.Authorization, in.ProjectID, strings.Split(capabilities, ","), httpd.FederationTransportOperation(operation))
	if err != nil {
		return ctx, db.Project{}, principal, err
	}
	project, err := httpd.ActiveProjectByID(ctx, cfg.DB, in.ProjectID)
	if err != nil {
		return ctx, project, principal, err
	}
	if project.UID != in.ProjectUID {
		return ctx, project, principal, httpd.ProjectAccessDenied()
	}
	return ctx, project, principal, nil
}

func docbankServiceIssue(ctx context.Context, cfg httpd.Config, project db.Project, ref string, principal db.ClaimPrincipal) (db.Issue, error) {
	issue, err := httpd.ActiveIssueByRef(ctx, cfg.DB, project.ID, ref, db.IncludeDeletedNo)
	if err != nil {
		if apiErr, ok := err.(*api.APIError); ok && apiErr.Status == http.StatusNotFound {
			return issue, api.NewError(503, "attachment_issue_not_synced", "issue is not available at the upstream yet", "sync the project and retry", nil)
		}
		return issue, err
	}
	if issue.ProjectID != project.ID {
		return issue, httpd.ProjectAccessDenied()
	}
	return issue, claimapi.CheckFederatedIssueClaim(ctx, cfg, issue, principal, false, true, nil)
}

func registerFederatedDocbankHandlers(h huma.API, cfg httpd.Config) {
	huma.Register(h, huma.Operation{OperationID: "federatedDocbankCapabilities", Method: http.MethodGet, Path: federatedDocbankPath + "/capabilities"}, func(ctx context.Context, in *api.DocbankCapabilitiesRequest) (*api.DocbankServiceCapabilitiesResponse, error) {
		ctx, project, _, err := authorizeDocbankService(ctx, cfg, in.DocbankServiceRequest, "pull,push", "federatedDocbankCapabilities")
		if err != nil {
			return nil, err
		}
		binding, err := docbankUpstream(ctx, cfg, project.ID)
		if err != nil {
			return nil, err
		}
		caps, err := docbankOriginCapabilities(ctx, cfg, project, binding, in.Origin)
		if err != nil {
			return nil, err
		}
		return &api.DocbankServiceCapabilitiesResponse{Body: caps}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "uploadFederatedDocbank", Method: http.MethodPost, Path: federatedDocbankPath + "/issues/{ref}/uploads", RequestBody: &huma.RequestBody{Required: true, Content: binaryContent("application/octet-stream")}, BodyReadTimeout: -1, Middlewares: huma.Middlewares{attachmentRawBody}}, func(ctx context.Context, in *api.DocbankUploadRequest) (*api.DocbankDescriptorResponse, error) {
		ctx, project, fed, err := authorizeDocbankService(ctx, cfg, in.DocbankServiceRequest, "push", "uploadFederatedDocbank")
		if err != nil {
			return nil, err
		}
		principal := db.ClaimPrincipal{HolderInstanceUID: fed.SpokeInstanceUID, Holder: fed.Actor}
		issue, err := docbankServiceIssue(ctx, cfg, project, in.Ref, principal)
		if err != nil {
			return nil, err
		}
		if !metadata.ValidAttachmentName(in.Name) {
			return nil, httpd.AttachmentError(400, "attachment_invalid")
		}
		recheck := func() error {
			// Force a live enrollment decision after a lengthy body transfer;
			// the middleware's cached request authorization is not enough here.
			authorization, err := httpd.EvaluateFederationRequest(ctx, cfg, in.Authorization, project.ID, "push", httpd.FederationTransportOperation("uploadFederatedDocbank"))
			if err != nil {
				return err
			}
			_, err = docbankServiceIssue(db.WithAdditionalTransactionFence(ctx, authorization.TransactionFence), cfg, project, issue.UID, principal)
			return err
		}
		binding, err := docbankUpstream(ctx, cfg, project.ID)
		if err != nil {
			return nil, err
		}
		if err := checkDocbankOrigin(ctx, cfg, project.ID, binding, in.Origin); err != nil {
			return nil, err
		}
		var descriptor metadata.Attachment
		if binding != nil && binding.Role == db.FederationRoleSpoke {
			descriptor, err = forwardDocbankDescriptor(ctx, cfg, project, binding, issue, nil, in.Origin, in.Name, nil, ctx.Value(attachmentUploadContextKey{}).(io.Reader))
		} else {
			descriptor, err = uploadDocbankAttachment(ctx, cfg, issue, in.Name, ctx.Value(attachmentUploadContextKey{}).(io.Reader), recheck)
			if err == nil {
				descriptor.Origin, err = rootDocbankOrigin(ctx, cfg, project.ID)
			}
		}
		if err != nil {
			return nil, err
		}
		if err := recheck(); err != nil {
			return nil, err
		}
		return &api.DocbankDescriptorResponse{Body: api.DocbankDescriptor{ProjectUID: project.UID, Attachment: descriptor}}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "linkFederatedDocbank", Method: http.MethodPost, Path: federatedDocbankPath + "/issues/{ref}/links"}, func(ctx context.Context, in *api.DocbankLinkRequest) (*api.DocbankDescriptorResponse, error) {
		ctx, project, fed, err := authorizeDocbankService(ctx, cfg, in.DocbankServiceRequest, "push", "linkFederatedDocbank")
		if err != nil {
			return nil, err
		}
		if err := httpd.AuthorizeFederatedDocbankLink(ctx, cfg.DB, fed.Actor); err != nil {
			return nil, err
		}
		principal := db.ClaimPrincipal{HolderInstanceUID: fed.SpokeInstanceUID, Holder: fed.Actor}
		issue, err := docbankServiceIssue(ctx, cfg, project, in.Ref, principal)
		if err != nil {
			return nil, err
		}
		binding, err := docbankUpstream(ctx, cfg, project.ID)
		if err != nil {
			return nil, err
		}
		if err := checkDocbankOrigin(ctx, cfg, project.ID, binding, in.Origin); err != nil {
			return nil, err
		}
		var descriptor metadata.Attachment
		if binding != nil && binding.Role == db.FederationRoleSpoke {
			descriptor, err = forwardDocbankDescriptor(ctx, cfg, project, binding, issue, nil, in.Origin, "", &in.Body, nil)
		} else {
			descriptor, err = resolveDocbankAttachment(ctx, cfg, in.Body, true)
			if err == nil {
				descriptor.Origin, err = rootDocbankOrigin(ctx, cfg, project.ID)
			}
		}
		if err != nil {
			return nil, err
		}
		authorization, err := httpd.EvaluateFederationRequest(ctx, cfg, in.Authorization, project.ID, "push", httpd.FederationTransportOperation("linkFederatedDocbank"))
		if err != nil {
			return nil, err
		}
		if err := httpd.AuthorizeFederatedDocbankLink(ctx, cfg.DB, fed.Actor); err != nil {
			return nil, err
		}
		fencedCtx := db.WithAdditionalTransactionFence(ctx, authorization.TransactionFence)
		if fence := httpd.FederatedDocbankLinkTransactionFence(cfg.DB, fed.Actor); fence != nil {
			fencedCtx = db.WithAdditionalTransactionFence(fencedCtx, fence)
		}
		if _, err := docbankServiceIssue(fencedCtx, cfg, project, issue.UID, principal); err != nil {
			return nil, err
		}
		return &api.DocbankDescriptorResponse{Body: api.DocbankDescriptor{ProjectUID: project.UID, Attachment: descriptor}}, nil
	})
	huma.Register(h, huma.Operation{OperationID: "federatedDocbankContent", Method: http.MethodGet, Path: federatedDocbankPath + "/versions/{version_id}/content", Responses: map[string]*huma.Response{"200": {Description: "Origin Docbank content.", Content: binaryContent("*/*")}}}, func(ctx context.Context, in *api.DocbankContentRequest) (*huma.StreamResponse, error) {
		ctx, project, _, err := authorizeDocbankService(ctx, cfg, in.DocbankServiceRequest, "pull", "federatedDocbankContent")
		if err != nil {
			return nil, err
		}
		if in.SHA256 != "" && !metadata.ValidAttachmentSHA256(in.SHA256) {
			return nil, httpd.AttachmentError(400, "attachment_invalid")
		}
		e := metadata.Attachment{Origin: in.Origin, DocbankVersion: in.VersionID, SHA256: in.SHA256}
		binding, err := docbankUpstream(ctx, cfg, project.ID)
		if err != nil {
			return nil, err
		}
		resp, err := originDocbankContent(ctx, cfg, project, binding, e)
		if err != nil {
			return nil, err
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			defer func() { _ = resp.Body.Close() }()
			// Forward blob integrity headers when present so downstream hops
			// can verify the stream; omit empty headers for older upstreams.
			for _, name := range []string{"X-Docbank-Blob-Hash", "X-Docbank-Blob-Size"} {
				if val := resp.Header.Get(name); val != "" {
					hctx.SetHeader(name, val)
				}
			}
			hctx.SetHeader("Content-Type", "application/octet-stream")
			hctx.SetHeader("X-Content-Type-Options", "nosniff")
			if _, err := io.Copy(hctx.BodyWriter(), resp.Body); err != nil {
				panic(http.ErrAbortHandler)
			}
		}}, nil
	})
}

func originDocbankContent(ctx context.Context, cfg httpd.Config, project db.Project, binding *db.FederationBinding, attachment metadata.Attachment) (*http.Response, error) {
	if binding == nil || binding.Role != db.FederationRoleSpoke {
		// Only projects without an upstream may use this daemon's Docbank origin.
		local, err := localAttachmentOrigin(ctx, cfg, project.ID, attachment.Origin)
		if err != nil {
			return nil, err
		}
		if !local {
			return nil, httpd.AttachmentError(410, "attachment_origin_unavailable")
		}
		if cfg.Docbank == nil {
			return nil, httpd.AttachmentError(503, "docbank_not_configured")
		}
		version, err := cfg.Docbank.Version(ctx, attachment.DocbankVersion)
		if err != nil {
			return nil, docbankError(err, docbankContentErrors)
		}
		node, err := cfg.Docbank.Node(ctx, version.NodeID)
		if err != nil {
			return nil, docbankError(err, docbankContentErrors)
		}
		if err := exposedDocbankNode(cfg, node); err != nil {
			return nil, err
		}
		return localOriginContent(ctx, cfg, version, attachment.DocbankVersion, attachment.SHA256)
	}
	if err := checkDocbankOrigin(ctx, cfg, project.ID, binding, attachment.Origin); err != nil {
		return nil, err
	}
	query := url.Values{"project_uid": {project.UID}, "origin": {attachment.Origin}}
	if attachment.SHA256 != "" {
		query.Set("sha256", attachment.SHA256)
	}
	resp, err := docbankForwardRequest(ctx, cfg, *binding, http.MethodGet, "versions/"+attachment.DocbankVersion.String()+"/content", query, nil)
	if err != nil {
		return nil, err
	}
	// Older upstream hubs/relays omit X-Docbank-Blob-* headers. Verify
	// whenever either header is present so mixed-version upgrades keep
	// streaming instead of returning 502.
	if resp.Header.Get("X-Docbank-Blob-Hash") != "" || resp.Header.Get("X-Docbank-Blob-Size") != "" {
		verified, err := docbank.VerifyContentResponse(resp, attachment.SHA256, -1)
		if err != nil {
			return nil, httpd.AttachmentError(502, "attachment_content_invalid")
		}
		return verified, nil
	}
	return resp, nil
}

// localOriginContent reads an origin-marked version from this daemon's Docbank
// and requires the response to prove the version catalog's size and checksum
// (as well as any saved checksum pinned on the attachment reference).
func localOriginContent(ctx context.Context, cfg httpd.Config, version docbank.Version, id uuid.UUID, expectedHash string) (*http.Response, error) {
	wantHash := strings.ToLower(expectedHash)
	if version.BlobHash != "" {
		catalogHash := strings.ToLower(version.BlobHash)
		if !metadata.ValidAttachmentSHA256(catalogHash) {
			return nil, httpd.AttachmentError(502, "attachment_content_invalid")
		}
		if wantHash != "" && catalogHash != wantHash {
			return nil, httpd.AttachmentError(502, "attachment_content_invalid")
		}
		wantHash = catalogHash
	}
	resp, err := cfg.Docbank.OriginContent(ctx, id, wantHash, version.Size)
	if err != nil {
		if errors.Is(err, docbank.ErrContentIntegrity) {
			return nil, httpd.AttachmentError(502, "attachment_content_invalid")
		}
		return nil, docbankError(err, docbankContentErrors)
	}
	return resp, nil
}

func checkDocbankOrigin(ctx context.Context, cfg httpd.Config, projectID int64, binding *db.FederationBinding, origin string) error {
	if binding == nil || binding.Role != db.FederationRoleSpoke {
		local, err := localAttachmentOrigin(ctx, cfg, projectID, origin)
		if err != nil {
			return err
		}
		if !local {
			return httpd.AttachmentError(409, "attachment_origin_mismatch")
		}
	} else if binding.RelayConfig != nil && origin != binding.RelayConfig.AuthorityUID {
		return httpd.AttachmentError(409, "attachment_origin_mismatch")
	}
	return nil
}
