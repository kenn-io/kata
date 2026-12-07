package gitlabsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/kit/consolewindow"

	"go.kenn.io/kata/internal/config"
)

// CredentialKind identifies the credential source selected for a binding.
type CredentialKind string

const (
	// CredentialKindEnv selects the explicit host-scoped environment token.
	CredentialKindEnv CredentialKind = "env"
	// CredentialKindGlab selects the token glab stored for the exact host.
	CredentialKindGlab CredentialKind = "glab"
)

// CommandRunner executes a command and returns stdout and the command error.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// glabEnvAllow is the only environment glab inherits: enough to locate its
// global config, reach the network through the operator's proxy, and refresh
// OAuth with a custom client ID. Token, endpoint, CI, and debug variables are
// dropped. GITLAB_TOKEN answers for every host and GITLAB_API_HOST redirects
// the credential-bearing OAuth probe, both verified against glab 1.87.
var glabEnvAllow = []string{
	"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "GLAB_CONFIG_DIR", "GITLAB_CLIENT_ID",
	"SYSTEMROOT", "TMPDIR", "TEMP", "TMP", "LANG", "LC_ALL",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

// glabEnvFixed disables prompts, update checks, and telemetry egress.
var glabEnvFixed = []string{"GLAB_NO_PROMPT=1", "GLAB_CHECK_UPDATE=false", "GLAB_SEND_TELEMETRY=false"}

func glabEnv() []string {
	env := make([]string, 0, len(glabEnvAllow)+len(glabEnvFixed))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(glabEnvAllow, func(allowed string) bool { return strings.EqualFold(allowed, name) }) {
			env = append(env, kv)
		}
	}
	return append(env, glabEnvFixed...)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "glab" {
		return nil, fmt.Errorf("unsupported command %q", name)
	}
	path, err := exec.LookPath("glab")
	if err != nil {
		return nil, err
	}
	// An empty working directory keeps repository-local glab configuration,
	// such as .git/glab-cli/config.yml, out of reach.
	dir, err := os.MkdirTemp("", "kata-glab-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// TMPDIR may sit inside a repository, and git searches parent
	// directories. A ceiling at the directory's parent stops that search.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- name is fixed to glab and path comes from exec.LookPath.
	cmd.Dir = resolved
	cmd.Env = append(glabEnv(), "GIT_CEILING_DIRECTORIES="+filepath.Dir(resolved))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil
	consolewindow.Hide(cmd)
	err = cmd.Run()
	return stdout.Bytes(), err
}

// CredentialResolver resolves daemon-owned GitLab credentials for one host.
// The explicit env token reaches only [gitlab_sync].token_host; otherwise glab
// acts as a local broker for the stored credential of the exact binding host.
type CredentialResolver struct {
	cfg    config.GitLabSyncConfig
	runner CommandRunner
	mu     sync.Mutex
}

// NewCredentialResolver returns a resolver. A nil runner uses the real glab.
func NewCredentialResolver(cfg config.GitLabSyncConfig, runner CommandRunner) *CredentialResolver {
	if normalized, err := config.NormalizeGitLabSyncConfig(cfg); err == nil {
		cfg = normalized
	} else {
		cfg = config.GitLabSyncConfig{TokenEnv: config.DefaultGitLabSyncTokenEnv, TokenHost: config.DefaultGitLabSyncTokenHost}
	}
	if runner == nil {
		runner = execCommandRunner{}
	}
	return &CredentialResolver{cfg: cfg, runner: runner}
}

type resolvedCredential struct {
	kind  CredentialKind
	token string
}

func (r *CredentialResolver) resolve(ctx context.Context, binding Binding) (resolvedCredential, error) {
	if binding.Host == r.cfg.TokenHost {
		if token := strings.TrimSpace(os.Getenv(r.cfg.TokenEnv)); token != "" {
			if !headerSafeToken(token) {
				return resolvedCredential{}, fmt.Errorf("%s holds an unusable token", r.cfg.TokenEnv)
			}
			return resolvedCredential{kind: CredentialKindEnv, token: token}, nil
		}
	}
	token, err := r.glabToken(ctx, binding.Host)
	if err != nil {
		return resolvedCredential{}, err
	}
	if token != "" {
		return resolvedCredential{kind: CredentialKindGlab, token: token}, nil
	}
	return resolvedCredential{}, fmt.Errorf(
		"no GitLab credentials for %s: set %s with [gitlab_sync].token_host = %q, or run `glab auth login --hostname %s`",
		binding.Host, r.cfg.TokenEnv, binding.Host, binding.Host)
}

func (r *CredentialResolver) glabToken(ctx context.Context, host string) (string, error) {
	// Serialize glab use so concurrent sessions cannot race an OAuth refresh.
	r.mu.Lock()
	defer r.mu.Unlock()
	oauth, err := r.runner.Run(ctx, "glab", "config", "get", "is_oauth2", "--host", host, "-g")
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if err == nil && glabValue(oauth) == "true" {
		// glab refreshes an expired OAuth token at https://<host>/oauth/token,
		// then calls its configured API endpoint with the token. Run that
		// probe only when the endpoint is https on the binding host itself.
		if err := r.glabEndpointPinned(ctx, host); err != nil {
			return "", err
		}
		_, _ = r.runner.Run(ctx, "glab", "auth", "status", "--hostname", host)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
	}
	stdout, err := r.runner.Run(ctx, "glab", "config", "get", "token", "--host", host, "-g")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", nil
	}
	return glabTokenLine(stdout)
}

// glabEndpointPinned refuses an OAuth probe whose API endpoint, from glab's
// global per-host api_host and api_protocol, is not https on host.
func (r *CredentialResolver) glabEndpointPinned(ctx context.Context, host string) error {
	read := func(key string) (string, error) {
		out, err := r.runner.Run(ctx, "glab", "config", "get", key, "--host", host, "-g")
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if err != nil {
			return "", fmt.Errorf("read glab %s for %s: %w", key, host, err)
		}
		return glabValue(out), nil
	}
	apiHost, err := read("api_host")
	if err != nil {
		return err
	}
	protocol, err := read("api_protocol")
	if err != nil {
		return err
	}
	if (apiHost == "" || strings.EqualFold(apiHost, host)) && (protocol == "" || protocol == "https") {
		return nil
	}
	if protocol == "" {
		protocol = "https"
	}
	return fmt.Errorf("glab sends %s API calls to %s://%s, so Kata will not run glab's OAuth refresh; "+
		"set glab's api_host for %s to the host itself, or use %s with [gitlab_sync].token_host",
		host, protocol, apiHost, host, r.cfg.TokenEnv)
}

// glabValue reads the last non-empty stdout line of a glab config value.
func glabValue(stdout []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// glabTokenLine takes the last non-empty stdout line, because glab can print
// notices before the value, and accepts only a header-safe token.
func glabTokenLine(stdout []byte) (string, error) {
	lines := strings.Split(strings.TrimSpace(string(stdout)), "\n")
	token := strings.TrimSpace(lines[len(lines)-1])
	if token == "" {
		return "", nil
	}
	if !headerSafeToken(token) {
		return "", fmt.Errorf("glab returned an unusable token; check `glab config get token` output")
	}
	return token, nil
}

// headerSafeToken reports whether a token is visible ASCII with no spaces, so
// it can travel in an Authorization header.
func headerSafeToken(token string) bool {
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] > '~' {
			return false
		}
	}
	return token != ""
}

// ResolveKind reports which credential source a binding would use.
func (r *CredentialResolver) ResolveKind(ctx context.Context, binding Binding) (CredentialKind, error) {
	binding, err := normalizeBinding(binding)
	if err != nil {
		return "", err
	}
	c, err := r.resolve(ctx, binding)
	return c.kind, err
}

// Transport returns a bearer transport guarded to the binding's API scope.
func (r *CredentialResolver) Transport(ctx context.Context, binding Binding, base http.RoundTripper) (http.RoundTripper, error) {
	binding, err := normalizeBinding(binding)
	if err != nil {
		return nil, err
	}
	c, err := r.resolve(ctx, binding)
	if err != nil {
		return nil, err
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &originGuardTransport{binding: binding, next: &bearerTransport{token: c.token, next: base}}, nil
}

type bearerTransport struct {
	token string
	next  http.RoundTripper
}

// redactSecret removes the exact credential, whatever its format. OAuth
// tokens carry no recognizable prefix, so patterns alone cannot catch them.
func (t *bearerTransport) redactSecret(s string) string {
	if t.token == "" {
		return s
	}
	return strings.ReplaceAll(s, t.token, "[redacted]")
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.next.RoundTrip(clone)
}

// originGuardTransport refuses any request outside the bound project's API
// scope before the bearer token is attached.
type originGuardTransport struct {
	binding Binding
	next    http.RoundTripper
}

func (t *originGuardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("GitLab credential egress blocked: nil request URL")
	}
	if !allowedRequest(t.binding, req) {
		return nil, fmt.Errorf("GitLab credential egress blocked: refusing %s %s for %s project %s",
			req.Method, redactURL(req.URL), t.binding.Host, t.binding.scopeLabel())
	}
	return t.next.RoundTrip(req)
}

func (t *originGuardTransport) redactSecret(s string) string {
	if r, ok := t.next.(secretRedactor); ok {
		return r.redactSecret(s)
	}
	return s
}

// secretRedactor is implemented by transports that attach a credential.
type secretRedactor interface {
	redactSecret(string) string
}

func (b Binding) scopeLabel() string {
	if b.ProjectID > 0 {
		return strconv.FormatInt(b.ProjectID, 10)
	}
	return b.ProjectPath
}

func redactURL(u *url.URL) string {
	c := *u
	c.User = nil
	c.RawQuery = ""
	return c.String()
}

// allowedRequest permits only:
//   - GET /api/v4/projects/<url-encoded path> while resolving a path (no ID yet);
//   - /api/v4/projects/<id>[/...] for the bound numeric project;
//   - POST /api/graphql after body checks in the GraphQL session.
func allowedRequest(b Binding, req *http.Request) bool {
	u := req.URL
	if u.Scheme != "https" || !strings.EqualFold(u.Host, b.Host) || u.User != nil || u.Fragment != "" {
		return false
	}
	raw := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(raw) == 2 && raw[0] == "api" && raw[1] == "graphql" {
		return req.Method == http.MethodPost && b.ProjectID > 0 && graphQLRequestScoped(req, b)
	}
	if len(raw) < 4 || raw[0] != "api" || raw[1] != "v4" || raw[2] != "projects" {
		return false
	}
	for _, segment := range raw[4:] {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." || strings.Contains(decoded, "/") {
			return false
		}
	}
	project, err := url.PathUnescape(raw[3])
	if err != nil {
		return false
	}
	if b.ProjectID > 0 && project == strconv.FormatInt(b.ProjectID, 10) {
		return true
	}
	return b.ProjectID == 0 && len(raw) == 4 && req.Method == http.MethodGet && strings.EqualFold(project, b.ProjectPath)
}

var tokenRedactions = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`gl[a-z]{2,6}-[A-Za-z0-9_.\-]+`),
		regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|token)\s+)\S+`),
		regexp.MustCompile(`(?i)((?:bearer|private-token:?)\s+)\S+`),
		regexp.MustCompile(`(?i)((?:access|refresh|private|oauth|id)[_-]?token["']?\s*[:=]\s*["']?)[^\s"'&,;}]+`),
	}
})

func redactTokenMaterial(s string) string {
	for _, pattern := range tokenRedactions() {
		s = pattern.ReplaceAllString(s, "${1}[redacted]")
	}
	return s
}
