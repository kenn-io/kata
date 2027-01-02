package attachmentapi

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/daemon/claimapi"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/shellquote"
)

var docbankLinkErrors = map[int]error{
	401: httpd.AttachmentError(502, "docbank_unauthorized"),
	403: httpd.AttachmentError(502, "docbank_unauthorized"),
	404: api.NewError(404, "docbank_not_found", "Docbank file or version not found", "", nil),
}

func linkAttachment(ctx context.Context, cfg httpd.Config, in *api.LinkAttachmentRequest) (*api.AddAttachmentResponse, error) {
	actor, err := httpd.AttributedActor(ctx, in.Body.Actor)
	if err != nil {
		return nil, err
	}
	ctx, err = httpd.AuthorizeDocbankVaultReference(ctx, cfg.DB)
	if err != nil {
		return nil, err
	}
	iss, err := httpd.ActiveIssueByRef(ctx, cfg.DB, in.ProjectID, in.Ref, db.IncludeDeletedNo)
	if err != nil {
		return nil, err
	}
	var claimResult claimapi.ClaimRefreshResult
	if err := claimapi.RequireFederatedIssueClaimWithResult(ctx, cfg, iss, actor, true, &claimResult); err != nil {
		return nil, err
	}
	input := in.Body
	binding, err := docbankUpstream(ctx, cfg, iss.ProjectID)
	if err != nil {
		return nil, err
	}
	var attachment metadata.Attachment
	if binding != nil && binding.Role == db.FederationRoleSpoke {
		project, err := httpd.ActiveProjectByID(ctx, cfg.DB, iss.ProjectID)
		if err != nil {
			return nil, err
		}
		attachment, err = forwardDocbankDescriptor(ctx, cfg, project, binding, iss, &claimResult, "", "", &input, nil)
		if err != nil {
			return nil, err
		}
	} else {
		scoped := binding != nil && binding.Role == db.FederationRoleHub
		attachment, err = resolveDocbankAttachment(ctx, cfg, input, scoped)
		if err != nil {
			return nil, err
		}
		if scoped {
			attachment.Origin, err = rootDocbankOrigin(ctx, cfg, iss.ProjectID)
			if err != nil {
				return nil, err
			}
		}
	}
	if input.ReuseExisting {
		return saveAttachment(ctx, cfg, in.ProjectID, iss, actor, attachment, &attachment.DocbankVersion)
	}
	return saveAttachment(ctx, cfg, in.ProjectID, iss, actor, attachment, nil)
}

func attachmentForVersion(iss db.Issue, version docbank.Version, origin string, localOrigins []string) (string, metadata.Attachment, error) {
	var values map[string]jsontext.Value
	if err := json.Unmarshal([]byte(iss.Metadata), &values); err != nil {
		return "", metadata.Attachment{}, err
	}
	var bestID string
	var best metadata.Attachment
	for key, raw := range values {
		id, ok := strings.CutPrefix(key, metadata.AttachmentPrefix)
		if !ok || id == "" {
			continue
		}
		attachment, valid := metadata.Valid(raw)
		if !valid {
			message := fmt.Sprintf("cannot read %q; remove it with kata docbank attachments rm %s %s", key, shellquote.Quote(iss.ShortID), shellquote.Quote(id))
			return "", metadata.Attachment{}, api.NewError(400, "attachment_invalid", message, "", nil)
		}
		if attachment.DocbankVersion != version.ID {
			continue
		}
		// A shared reference must name exactly the origin its readers expect.
		// Only an unmarked local link may reuse a reference this instance made
		// under a former identity.
		sameOrigin := attachment.Origin == origin || (origin == "" && slices.Contains(localOrigins, attachment.Origin))
		if !sameOrigin {
			continue
		}
		if bestID == "" || id < bestID {
			bestID, best = id, attachment
		}
	}
	return bestID, best, nil
}

func attachmentMediaType(name string) string {
	if typ := attachmentTypes[strings.ToLower(path.Ext(name))]; typ != "" {
		return typ
	}
	return "application/octet-stream"
}

func resolveDocbankAttachment(ctx context.Context, cfg httpd.Config, input api.LinkAttachmentInput, scoped bool) (metadata.Attachment, error) {
	if cfg.Docbank == nil {
		return metadata.Attachment{}, httpd.AttachmentError(503, "docbank_not_configured")
	}
	var err error
	if (input.NodeID == nil) == (input.Path == nil) || (input.NodeID != nil && *input.NodeID <= 0) {
		return metadata.Attachment{}, httpd.AttachmentError(400, "attachment_invalid")
	}
	var node docbank.Node
	if input.Path != nil {
		node, err = cfg.Docbank.ResolvePath(ctx, *input.Path)
	} else {
		node, err = cfg.Docbank.Node(ctx, *input.NodeID)
	}
	if err != nil {
		return metadata.Attachment{}, docbankError(err, docbankLinkErrors)
	}
	if scoped {
		if err := exposedDocbankNode(cfg, node); err != nil {
			return metadata.Attachment{}, err
		}
	} else if node.TrashedAt != "" {
		return metadata.Attachment{}, httpd.AttachmentError(410, "attachment_content_missing")
	}
	if node.Kind != "file" {
		return metadata.Attachment{}, httpd.AttachmentError(400, "attachment_not_file")
	}
	version := docbank.Version{ID: node.CurrentVersionID, NodeID: node.ID, Size: node.Size, BlobHash: node.BlobHash}
	if input.VersionID != nil {
		version, err = cfg.Docbank.Version(ctx, *input.VersionID)
		if err != nil {
			return metadata.Attachment{}, docbankError(err, docbankLinkErrors)
		}
	} else if version.BlobHash == "" {
		// Node lookups may omit blob_hash; consult the immutable version
		// record before falling back to verified content.
		version, err = cfg.Docbank.Version(ctx, version.ID)
		if err != nil {
			return metadata.Attachment{}, docbankError(err, docbankLinkErrors)
		}
	}
	if version.NodeID != node.ID {
		return metadata.Attachment{}, httpd.AttachmentError(400, "attachment_version_mismatch")
	}
	if !metadata.ValidAttachmentName(node.Name) {
		return metadata.Attachment{}, httpd.AttachmentError(400, "attachment_invalid")
	}
	sha, err := resolveDocbankVersionSHA256(ctx, cfg, version)
	if err != nil {
		return metadata.Attachment{}, err
	}
	return metadata.Attachment{Name: node.Name, MediaType: attachmentMediaType(node.Name), Size: version.Size, DocbankVersion: version.ID, SHA256: sha}, nil
}

func resolveDocbankVersionSHA256(ctx context.Context, cfg httpd.Config, version docbank.Version) (string, error) {
	if version.BlobHash != "" {
		sha := strings.ToLower(version.BlobHash)
		if !metadata.ValidAttachmentSHA256(sha) {
			return "", httpd.AttachmentError(502, "attachment_content_invalid")
		}
		return sha, nil
	}
	resp, err := cfg.Docbank.OriginContent(ctx, version.ID, "", version.Size)
	if err != nil {
		if errors.Is(err, docbank.ErrContentIntegrity) {
			return "", httpd.AttachmentError(502, "attachment_content_invalid")
		}
		return "", docbankError(err, docbankLinkErrors)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return "", httpd.AttachmentError(502, "attachment_content_invalid")
	}
	sha := strings.ToLower(resp.Header.Get("X-Docbank-Blob-Hash"))
	if !metadata.ValidAttachmentSHA256(sha) {
		return "", httpd.AttachmentError(502, "attachment_content_invalid")
	}
	return sha, nil
}
