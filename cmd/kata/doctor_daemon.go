package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/diagnostics"
	"go.kenn.io/kata/internal/version"
	kataapi "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func (s *doctorState) daemonChecks(ctx context.Context) {
	var apiClient *kataapi.Client
	var completeProjectCatalog bool
	s.add("daemon.connection", "daemon", func() diagnostics.Check {
		var check diagnostics.Check
		apiClient, completeProjectCatalog, check = s.connectDoctorDaemon(ctx)
		return check
	})
	var health *generated.HealthResponse
	var healthOK bool
	s.add("daemon.health", "daemon", func() diagnostics.Check {
		if apiClient == nil {
			return skippedDoctorCheck("Daemon connection could not be verified")
		}
		response, err := apiClient.HealthWithResponse(ctx)
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		if err != nil || response == nil || status != http.StatusOK || response.JSON200 == nil || !response.JSON200.Ok || response.JSON200.SchemaVersion <= 0 {
			return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Selected daemon health could not be verified", Details: doctorHTTPStatus(status), Fix: "Check kata daemon logs on the daemon host and the target credentials; repair daemon/storage health before retrying."}
		}
		health = response.JSON200
		healthOK = true
		return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Selected daemon can read its storage schema", Details: []string{fmt.Sprintf("storage schema version: %d", health.SchemaVersion)}}
	})
	s.add("daemon.version", "daemon", func() diagnostics.Check {
		if !healthOK {
			return skippedDoctorCheck("Daemon health is unavailable")
		}
		if health.Version != version.Version || reportedAPIVersion(health) != daemon.APISchemaVersion {
			return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "CLI and daemon version or API contract differ", Fix: "Align the CLI and selected daemon versions; restart the daemon explicitly after upgrading it."}
		}
		return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "CLI and daemon version and API contract match"}
	})
	s.add("workspace.project", "workspace", func() diagnostics.Check {
		if apiClient == nil || s.project == "" {
			return skippedDoctorCheck("A verified daemon and a bound or explicit project are required")
		}
		catalog, err := apiClient.ListProjectsWithResponse(ctx, nil)
		status := 0
		if catalog != nil {
			status = catalog.StatusCode
		}
		if err != nil || catalog == nil || status != http.StatusOK || catalog.JSON200 == nil {
			return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Project catalog is unavailable or not visible to this principal", Details: doctorHTTPStatus(status), Fix: "Use a credential with project catalog visibility to verify the workspace binding."}
		}
		for _, p := range catalog.JSON200.Projects {
			if p.Name == s.project && p.DeletedAt == nil {
				return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Effective project name exists on the selected daemon"}
			}
		}
		if !completeProjectCatalog {
			return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Effective project is not visible in the selected daemon's catalog", Fix: "Use a credential with full project catalog visibility to verify the workspace binding."}
		}
		return diagnostics.Check{Status: diagnostics.StatusFail, Summary: "Effective project name does not match an active project on the selected daemon", Fix: "Check the selected daemon and --project; repair stale or renamed workspace bindings with kata init. Doctor does not resolve aliases or repair bindings."}
	})
	s.add("daemon.embeddings", "integration", func() diagnostics.Check {
		if !healthOK {
			return skippedDoctorCheck("Daemon health is unavailable")
		}
		return doctorEmbeddings(health)
	})
	s.add("daemon.docbank", "integration", func() diagnostics.Check {
		if !healthOK {
			return skippedDoctorCheck("Daemon health is unavailable")
		}
		return doctorDocbank(ctx, s.probeClient, health)
	})
	s.add("daemon.federation", "integration", func() diagnostics.Check {
		if !healthOK {
			return skippedDoctorCheck("Daemon health is unavailable")
		}
		check := doctorFederation(health.FederationConfig)
		if health.RootSigning != nil {
			signing := doctorRootSigning(health.RootSigning)
			if check.Status == diagnostics.StatusOK || check.Status == diagnostics.StatusInfo {
				return signing
			}
			check.Details = append(check.Details, signing.Summary)
			check.Details = append(check.Details, signing.Details...)
			check.Fix += " " + signing.Fix
		}
		return check
	})
	s.hookChecks(ctx, apiClient)
}

func skippedDoctorCheck(reason string) diagnostics.Check {
	return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Check skipped: " + reason}
}

const doctorResponseLimit = 8 << 20

var errDoctorResponseTooLarge = errors.New("diagnostic response exceeds size limit")

// The generated API client reads response bodies in full, so cap each body at
// the same limit used by doctor before passing it into the generated decoder.
type doctorResponseLimitTransport struct {
	next http.RoundTripper
}

func (t doctorResponseLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Ask the underlying transport not to decode responses invisibly. Doctor
	// must apply its size budget to the decoded bytes before the generated
	// client buffers them, regardless of transport implementation.
	boundedReq := req.Clone(req.Context())
	boundedReq.Header = req.Header.Clone()
	boundedReq.Header.Set("Accept-Encoding", "identity")
	response, err := t.next.RoundTrip(boundedReq)
	if err != nil || response == nil || response.Body == nil {
		return response, err
	}
	if strings.EqualFold(strings.TrimSpace(response.Header.Get("Content-Encoding")), "gzip") {
		compressedBody := response.Body
		decodedBody, decodeErr := gzip.NewReader(compressedBody)
		if decodeErr != nil {
			_ = compressedBody.Close()
			return nil, fmt.Errorf("decode gzip diagnostic response: %w", decodeErr)
		}
		response.Body = &doctorGzipResponseBody{Reader: decodedBody, compressed: compressedBody}
		response.Header.Del("Content-Encoding")
		response.Header.Del("Content-Length")
		response.ContentLength = -1
		response.Uncompressed = true
	}
	response.Body = &doctorResponseLimitBody{ReadCloser: response.Body}
	return response, nil
}

type doctorGzipResponseBody struct {
	*gzip.Reader
	compressed io.Closer
}

func (b *doctorGzipResponseBody) Close() error {
	return errors.Join(b.Reader.Close(), b.compressed.Close())
}

type doctorResponseLimitBody struct {
	io.ReadCloser
	read int64
}

func (b *doctorResponseLimitBody) Read(p []byte) (int, error) {
	remaining := int64(doctorResponseLimit+1) - b.read
	if remaining <= 0 {
		return 0, errDoctorResponseTooLarge
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if b.read > doctorResponseLimit {
		return n, errDoctorResponseTooLarge
	}
	return n, err
}

func newDoctorAPIClient(base string, hc *http.Client) (*kataapi.Client, error) {
	if hc == nil {
		return nil, errors.New("doctor HTTP client is nil")
	}
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = doctorResponseLimitTransport{next: next}
	return kataapi.NewWithHTTPClient(base, hc)
}

func doctorHTTPStatus(status int) []string {
	if status == 0 {
		return nil
	}
	return []string{fmt.Sprintf("HTTP status: %d", status)}
}

func doctorEmbeddings(health *generated.HealthResponse) diagnostics.Check {
	h := health.Embeddings
	if h == nil && health.DBPath == nil {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon did not provide embedding health details; configuration and provider state are unknown"}
	}
	if h == nil || !h.Configured {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon does not report configured embeddings; lexical search remains available"}
	}
	credential := ""
	if h.Credential != nil {
		credential = string(*h.Credential)
	}
	status := int64(0)
	if h.LastErrorStatus != nil {
		status = *h.LastErrorStatus
	}
	if (h.ErrorPresent != nil && *h.ErrorPresent) || status != 0 || credential == "missing" || credential == "rejected" {
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Embedding reconciler reports a provider error", Details: doctorHTTPStatus(int(status)), Fix: "Check embedding model, provider availability and credentials on the daemon host; inspect kata daemon logs."}
	}
	if h.Backlog > 0 {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Embedding reconciler has a pending backlog", Details: []string{fmt.Sprintf("pending: %d", h.Backlog)}}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Embedding reconciler reports no provider error or backlog"}
}

// reportedAPIVersion is the API version the daemon reports, or "" when it
// reports none.
func reportedAPIVersion(health *generated.HealthResponse) string {
	if health.APISchemaVersion == nil {
		return ""
	}
	return *health.APISchemaVersion
}

func doctorDocbank(ctx context.Context, apiClient *kataapi.Client, health *generated.HealthResponse) (check diagnostics.Check) {
	if cfg := health.DocbankConfig; cfg != nil {
		switch cfg.State {
		case generated.Local, generated.Remote, generated.Unconfigured:
		default:
			defer func() { check.Details = append(check.Details, "Docbank configuration mode is unknown") }()
		}
	}
	h := health.Docbank
	if cfg := health.DocbankConfig; h == nil && cfg != nil {
		switch cfg.State {
		case generated.Local:
			return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon uses the local Docbank. Its key comes from the runtime record"}
		case generated.Unconfigured:
			return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Docbank is not configured on the selected daemon"}
		}
	}
	if h == nil && (health.DocbankConfig != nil || health.DBPath == nil) {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon did not provide Docbank health details; its attachment key state is unknown"}
	}
	if h == nil {
		reported := reportedAPIVersion(health)
		if current, _ := apiVersionAtLeast(reported, apiVersionDocbankKeyHealth); !current {
			return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: daemonAPITooOldMessage("Docbank key health", apiVersionDocbankKeyHealth, reported)}
		}
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon has no Docbank key source to check: Docbank is not configured, or it uses the Docbank on this machine"}
	}
	if h.Credential == "ok" {
		return doctorDocbankProbe(ctx, apiClient, health)
	}
	var details []string
	if h.CredentialSource != nil {
		details = append(details, "source: "+*h.CredentialSource)
	}
	if h.CredentialReason != nil {
		details = append(details, "reason: "+*h.CredentialReason)
	}
	return diagnostics.Check{
		Status:  diagnostics.StatusWarn,
		Summary: "Daemon cannot resolve its Docbank API key; attachments fail without contacting Docbank",
		Details: details,
		Fix:     `Fix the [docbank] key source on the daemon host. A key file must be private to the daemon user: chmod 600 on Unix; on Windows, in PowerShell, icacls <file> /inheritance:r /grant:r "${env:USERNAME}:R". An api_key_env variable must be set in the daemon's environment.`,
	}
}

// doctorDocbankProbe asks the daemon to make its read-only request to Docbank
// once its key resolves. A daemon older than the probe route keeps the
// key-resolves result; a daemon that has the route but whose probe call fails
// gets a warning.
func doctorDocbankProbe(ctx context.Context, apiClient *kataapi.Client, health *generated.HealthResponse) diagnostics.Check {
	resolved := diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Daemon resolves its Docbank API key"}
	response, err := apiClient.ProbeDocbankWithResponse(ctx)
	if err != nil || response == nil || response.JSON200 == nil {
		reported := reportedAPIVersion(health)
		if current, _ := apiVersionAtLeast(reported, apiVersionDocbankProbe); !current {
			resolved.Details = []string{daemonAPITooOldMessage("Docbank probe", apiVersionDocbankProbe, reported)}
			return resolved
		}
		var details []string
		if response != nil {
			details = doctorHTTPStatus(response.StatusCode)
		}
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Daemon resolves its Docbank API key, but its Docbank probe did not return a result", Details: details, Fix: "Check kata daemon logs on the daemon host and that Docbank is responding; then rerun kata doctor."}
	}
	p := response.JSON200
	status := 0
	if p.HTTPStatus != nil {
		status = int(*p.HTTPStatus)
	}
	switch {
	case p.Reachable && p.KeyAccepted:
		return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Docbank answered and accepted the daemon's API key"}
	case !p.Reachable:
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Daemon cannot reach Docbank; attachments fail with docbank_unreachable", Fix: "Check the [docbank] url in the daemon's config, that Docbank is running, and the network path between them."}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Docbank rejected the daemon's API key; attachments fail with docbank_unauthorized", Details: doctorHTTPStatus(status), Fix: "Set the key Docbank issued for this daemon in the [docbank] key source, then restart the daemon."}
	case status == 0:
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Something answered at the [docbank] url, but not as Docbank; attachments may fail", Fix: "Check that the [docbank] url points at Docbank."}
	default:
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Docbank answered the daemon with an error; attachments may fail", Details: doctorHTTPStatus(status), Fix: "Check that the [docbank] url points at Docbank, and Docbank's own logs."}
	}
}

func doctorFederation(h *generated.FederationConfigHealth) diagnostics.Check {
	if h == nil || h.Configured == 0 {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "No declarative federation mapping health is reported; replication and hub connectivity are not probed"}
	}
	category := ""
	if h.LastErrorCategory != nil {
		category = *h.LastErrorCategory
	}
	status := int64(0)
	if h.LastErrorStatus != nil {
		status = *h.LastErrorStatus
	}
	if h.Reconciled != h.Configured || h.Conflicted > 0 || h.Pending > 0 || strings.TrimSpace(category) != "" || status != 0 {
		details := []string{fmt.Sprintf("configured: %d; reconciled: %d; pending: %d; conflicted: %d", h.Configured, h.Reconciled, h.Pending, h.Conflicted)}
		if trimmed := strings.TrimSpace(category); trimmed != "" {
			if status != 0 {
				details = append(details, fmt.Sprintf("last error: %s (HTTP %d)", trimmed, status))
			} else {
				details = append(details, "last error: "+trimmed)
			}
		}
		return diagnostics.Check{Status: diagnostics.StatusWarn, Summary: "Declarative federation mappings are pending, conflicted or report an error", Details: details, Fix: "Inspect federation configuration and kata daemon logs on the daemon host; verify mapping and credential origins."}
	}
	return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Declarative federation mappings report convergence; replication and hub connectivity are not probed"}
}

func doctorRootSigning(h *generated.RootSigningHealth) diagnostics.Check {
	if h == nil {
		return diagnostics.Check{Status: diagnostics.StatusInfo, Summary: "Selected daemon did not provide root signing diagnostics; signing status is unknown"}
	}
	if h.KeyLoaded && len(h.Projects) == 0 {
		return diagnostics.Check{Status: diagnostics.StatusOK, Summary: "Federation root signing key is available for all rooted projects"}
	}
	details := make([]string, 0, 2)
	if h.KeyFile != nil && *h.KeyFile != "" {
		details = append(details, "key file: "+*h.KeyFile)
	}
	if h.KeyProblem != nil && *h.KeyProblem != "" {
		details = append(details, "reason: "+*h.KeyProblem)
	}
	return diagnostics.Check{
		Status:  diagnostics.StatusWarn,
		Summary: "Federation root signing key is unavailable for one or more rooted projects",
		Details: details,
		Fix:     "Restore federation-root.key from an owner-only backup and restart the daemon, or run kata federation root-key repin --project <name>.",
	}
}
