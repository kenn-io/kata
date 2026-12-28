package httpd

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/lazyre"
)

// AttachmentProxyTimeout covers both sequential legs of a maximum-size transfer through the daemon switcher.
const AttachmentProxyTimeout = 75 * time.Minute

var (
	attachmentRoute     = lazyre.New(`^(?:/api/v1/ui/proxy)?/api/v1/projects/[^/]+/issues/[^/]+/attachments(/[^/]+/content)?$`)
	attachmentLinkRoute = lazyre.New(`^(?:/api/v1/ui/proxy)?/api/v1/projects/[^/]+/issues/[^/]+/attachments/links$`)
)

// IsAttachmentTransfer matches the upload and content routes, which stream file bytes.
func IsAttachmentTransfer(r *http.Request) bool {
	if federationsigning.IsAttachmentTransfer(r.Method, r.URL.Path) {
		return true
	}
	m := attachmentRoute.FindStringSubmatch(r.URL.Path)
	return m != nil && (r.Method == http.MethodPost && m[1] == "" || r.Method == http.MethodGet && m[1] != "")
}

// IsAttachmentLink matches attachment link routes, which keep small JSON body
// limits but may fall back to streaming Docbank content for checksum lookup.
func IsAttachmentLink(r *http.Request) bool {
	return r.Method == http.MethodPost && attachmentLinkRoute.MatchString(r.URL.Path)
}

func isAttachmentUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && IsAttachmentTransfer(r)
}

// AttachmentError builds the API error for a failed attachment request. The
// code doubles as the message.
func AttachmentError(status int, code string) error {
	hint := ""
	if code == "docbank_not_configured" {
		hint = "once Docbank is installed, run `kata docbank setup` on the Kata server if Kata can restart itself"
	}
	return api.NewError(status, code, strings.ReplaceAll(code, "_", " "), hint, nil)
}

// DocbankKeyUnavailable gives clients the reason but not the key source, which
// names a daemon-host path or environment variable; health and the daemon log carry it.
func DocbankKeyUnavailable(err error) error {
	message := "Docbank API key unavailable"
	if e, ok := errors.AsType[*config.CredentialSourceError](err); ok {
		message += ": " + e.Reason
	}
	return api.NewError(http.StatusServiceUnavailable, "docbank_key_unavailable", message, "Run kata doctor on the daemon host to see which [docbank] key source failed.", nil)
}
