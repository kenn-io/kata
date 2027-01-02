package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/httpurl"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
)

// DaemonConfig is the parsed contents of <KATA_HOME>/config.toml. The
// file is optional; an absent file yields a zero-value DaemonConfig and
// no error so callers can use this unconditionally at daemon start.
//
// This file holds daemon-side settings plus user-level client defaults such as
// TUI preferences and the named daemon catalog. Workspace-local remote
// overrides (KATA_SERVER, .kata.local.toml) live in their own resolution path.
type DaemonConfig struct {
	FileEvidence FileEvidenceConfig `toml:"file_evidence"`
	// Sources contains safe provenance labels, never secret contents.
	Sources map[string]string `toml:"-"`
	// Timezone is the IANA timezone used for civil issue schedules that do not
	// set their own timezone. Empty preserves the UTC default.
	Timezone string `toml:"timezone"`
	// Listen is the bind address used by `kata daemon start` when no
	// --listen flag is supplied. Same syntax as the flag (host:port).
	// An empty value (or a missing file) means the platform default:
	// Unix socket on Unix platforms, loopback TCP on Windows.
	Listen string `toml:"listen"`
	// SocketActivation delegates the API listener and process lifecycle to
	// systemd ("systemd"). Empty means the daemon binds its own listener.
	SocketActivation string `toml:"socket_activation"`
	// AutostartIdleTimeout stops implicitly auto-started local daemons after
	// foreground inactivity. Empty or zero disables idle shutdown.
	AutostartIdleTimeout string `toml:"autostart_idle_timeout"`
	// Autostart permits implicit client starts; absent means enabled.
	Autostart *bool `toml:"autostart"`
	// DisablePromo turns off the one-time notice about the Kenn app.
	DisablePromo bool `toml:"disable_promo"`
	// ActiveDaemon names the daemon catalog entry selected by default.
	// Empty preserves the legacy implicit endpoint resolution.
	ActiveDaemon string `toml:"active_daemon"`
	// Daemons is the named daemon catalog. The TUI resolves its default
	// target here; other clients may also read this shared catalog, so it is
	// top-level rather than nested under [tui].
	Daemons []CatalogDaemonConfig `toml:"daemon"`
	// Federation declares project mappings managed by daemon startup.
	Federation FederationConfig `toml:"federation"`
	// Cron controls local adapter execution on replicated projects.
	Cron CronConfig `toml:"cron"`
	// TUI carries client-side interactive UI defaults. Unlike remote
	// daemon overrides, these are user preferences and belong in
	// <KATA_HOME>/config.toml.
	TUI TUIConfig `toml:"tui"`
	// Close carries daemon-wide close-flow policy knobs.
	Close CloseConfig `toml:"close"`
	// Auth carries the daemon's bearer-auth token, if any.
	Auth AuthConfig `toml:"auth"`
	// AgentsView configures the optional daemon-owned usage source.
	AgentsView AgentsViewConfig `toml:"agentsview"`
	// MCP configures the optional daemon-mounted MCP listener.
	MCP MCPConfig `toml:"mcp"`
	// Web carries browser-listener and externally published origin settings.
	Web    WebConfig    `toml:"web"`
	Backup BackupConfig `toml:"backup"`
	// MCPEvents enables daemon-owned MCP Events delivery.
	MCPEvents MCPEventsConfig `toml:"mcp_events"`
	// Storage carries DB selection plus backend-specific startup policy; see
	// config.KataDSN for DSN precedence (env > file > default).
	Storage StorageConfig `toml:"storage"`
	// Search carries opt-in semantic-search settings. An empty
	// [search.embeddings] section leaves kata on lexical-only FTS.
	Search  SearchConfig  `toml:"search"`
	Docbank DocbankConfig `toml:"docbank"`
	// GitHubSync carries daemon-owned GitHub API credential settings for
	// background synchronization.
	GitHubSync   GitHubSyncConfig   `toml:"github_sync"`
	NotionSync   NotionSyncConfig   `toml:"notion_sync"`
	PlaneSync    PlaneSyncConfig    `toml:"plane_sync"`
	LinearSync   LinearSyncConfig   `toml:"linear_sync"`
	TwentySync   TwentySyncConfig   `toml:"twenty_sync"`
	TodoistSync  TodoistSyncConfig  `toml:"todoist_sync"`
	TickTickSync TickTickSyncConfig `toml:"ticktick_sync"`
	// GitLabSync names the daemon-owned GitLab token variable and its host.
	GitLabSync GitLabSyncConfig `toml:"gitlab_sync"`
	// Connectors declares operator-controlled external root connector processes.
	Connectors []ConnectorConfig `toml:"connector"`
}

// MCPConfig configures the daemon's /mcp endpoint. Secrets resolve at startup.
type MCPConfig struct {
	Enabled         bool     `toml:"enabled"`
	Actor           string   `toml:"actor"`
	Projects        []string `toml:"projects"`
	AllProjects     bool     `toml:"all_projects"` // required when Projects is empty
	StartupSections []string `toml:"startup_sections"`
	TokenFile       string   `toml:"token_file"`
	TokenEnv        string   `toml:"token_env"`
}

// AutostartEnabled reports whether clients may start this home's daemon.
func (c DaemonConfig) AutostartEnabled() bool {
	return c.Autostart == nil || *c.Autostart
}

// ReadAutostartEnabled reads only the home startup policy, without resolving
// daemon credentials or applying the caller's deployment environment.
func ReadAutostartEnabled() (bool, string, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return false, "", err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	if errors.Is(err, os.ErrNotExist) {
		return true, path, nil
	}
	if err != nil {
		return false, path, fmt.Errorf("read %s: %w", path, err)
	}
	if parsed := parseDaemonConfigCached(data); parsed.err == nil {
		if err := checkUndecodedSection(parsed.undecoded, "autostart"); err != nil {
			return false, path, fmt.Errorf("parse %s: %w", path, err)
		}
		return (DaemonConfig{Autostart: parsed.cfg.Autostart}).AutostartEnabled(), path, nil
	}
	var file struct {
		Autostart *bool `toml:"autostart"`
	}
	if err := decodeSectionData(data, "autostart", &file); err != nil {
		return false, path, fmt.Errorf("parse %s: %w", path, err)
	}
	return (DaemonConfig{Autostart: file.Autostart}).AutostartEnabled(), path, nil
}

// MinAutostartIdleTimeout leaves enough time for detached startup discovery
// and avoids impractically tight keepalive loops.
const MinAutostartIdleTimeout = 10 * time.Second

// AutostartIdleTimeoutDuration parses the configured auto-start daemon idle
// timeout. Empty and zero values disable idle shutdown.
func (c DaemonConfig) AutostartIdleTimeoutDuration() (time.Duration, error) {
	raw := strings.TrimSpace(c.AutostartIdleTimeout)
	if raw == "" {
		return 0, nil
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < 0 {
		return 0, fmt.Errorf(
			"autostart_idle_timeout must be a non-negative duration: %q",
			c.AutostartIdleTimeout,
		)
	}
	if duration > 0 && duration < MinAutostartIdleTimeout {
		return 0, fmt.Errorf(
			"autostart_idle_timeout must be 0 or at least %s: %q",
			MinAutostartIdleTimeout,
			c.AutostartIdleTimeout,
		)
	}
	return duration, nil
}

// SearchConfig is the [search.embeddings] block of <KATA_HOME>/config.toml;
// lexical FTS needs no configuration. [search].default_status is a client-only
// key read by ReadSearchDefaultStatus and skipped by daemon decoding.
type SearchConfig struct {
	Embeddings EmbeddingsConfig `toml:"embeddings"`
}

// EmbeddingsConfig opts into semantic search with Local or a BaseURL and Model.
// Credentials use inline > file > environment precedence.
type EmbeddingsConfig struct {
	// Off keeps search by meaning off even when a provider is configured or shared.
	Off bool `toml:"off"`
	// API selects the embedding protocol. Empty selects OpenAI-compatible.
	API embedconfig.API `toml:"api"`
	// Local uses the shared built-in embeddings server.
	Local          bool `toml:"local"`
	BuiltInDefault bool `toml:"-"`
	// BaseURL is the OpenAI-compatible endpoint base, e.g.
	// "http://localhost:11434/v1". The client appends "/embeddings".
	BaseURL string `toml:"base_url"`
	// Model is the embedding model name sent in each request.
	Model string `toml:"model"`
	// APIKey is the inline bearer token, taking precedence over file and env.
	APIKey string `toml:"api_key"`
	// APIKeyFile names an owner-only credential file, read at startup/reload.
	APIKeyFile string `toml:"api_key_file"`
	// APIKeyEnv names an environment variable holding the bearer token, so
	// the secret stays out of the config file.
	APIKeyEnv string `toml:"api_key_env"`
	// FingerprintSalt is the operator's lever for "same model name,
	// different weights"; changing it invalidates every stored vector.
	FingerprintSalt string `toml:"fingerprint_salt"`
	// Affixes are literal text applied once by the embedding client.
	DocumentPrefix string `toml:"document_prefix"`
	DocumentSuffix string `toml:"document_suffix"`
	QueryPrefix    string `toml:"query_prefix"`
	QuerySuffix    string `toml:"query_suffix"`
	// Comments permits sending live comment bodies to the embedding provider.
	Comments bool `toml:"comments"`
	// RequestDimensions sends dims to a provider supporting explicit widths.
	RequestDimensions bool `toml:"request_dimensions"`
	// Dims is the expected vector dimensionality. 0 means use the client
	// default. Negative values are rejected.
	Dims int `toml:"dims"`
	// BatchSize caps inputs per embedding request. 0 means the client
	// default; negative values are rejected.
	BatchSize int `toml:"batch_size"`
	// ModelContextTokens is the maximum tokens accepted for one input.
	// MaxBatchTokens is the provider's aggregate input-token cap per request.
	// Leaving both at zero preserves count-only batching.
	ModelContextTokens int `toml:"model_context_tokens"`
	MaxBatchTokens     int `toml:"max_batch_tokens"`
	// TimeoutSeconds is the per-request HTTP timeout. 0 means the client
	// default; negative values are rejected.
	TimeoutSeconds int `toml:"timeout_seconds"`
	// TrustPrivateNetwork allows a plaintext bearer token to a private-network
	// endpoint, mirroring [auth].trust_private_network.
	TrustPrivateNetwork bool `toml:"trust_private_network"`
}

// Enabled reports whether semantic search uses a local or configured server.
func (e EmbeddingsConfig) Enabled() bool {
	return !e.Off && e.HasProvider()
}

// HasProvider reports whether a provider is configured, even while switched off.
func (e EmbeddingsConfig) HasProvider() bool {
	return e.Local || strings.TrimSpace(e.BaseURL) != "" && strings.TrimSpace(e.Model) != ""
}

// UsesLocal reports whether the built-in server is selected without a configured endpoint.
func (e EmbeddingsConfig) UsesLocal() bool {
	return !e.Off && e.Local && strings.TrimSpace(e.BaseURL) == ""
}

// LocalRecipeCompatible reports whether the built-in server supports this model and width.
func (e EmbeddingsConfig) LocalRecipeCompatible() bool {
	info, ok := embedlocal.TextInfoFor(e.Model)
	return ok && (e.Dims == 0 || e.Dims == info.Dimensions || info.Name == embedlocal.TextModel && e.Dims > 0 && e.Dims < info.Dimensions && e.RequestDimensions)
}

// BuiltInAvailable reports whether this platform has a built-in search server.
var BuiltInAvailable = func() bool {
	_, err := embedassets.CurrentBundle()
	return err == nil
}

func stockOllama(e EmbeddingsConfig) bool {
	if (e.API != "" && e.API != embedconfig.APIOpenAI) || e.APIKey != "" || e.APIKeyFile != "" || e.APIKeyEnv != "" {
		return false
	}
	endpoint, err := embedconfig.CanonicalEndpoint(e.BaseURL, false)
	return err == nil && (endpoint == "http://127.0.0.1:11434/v1" || endpoint == "http://localhost:11434/v1") && BuiltInAvailable()
}

func resolveBuiltInDefault(cfg *DaemonConfig) {
	e := &cfg.Search.Embeddings
	selectedLocal := e.Local && strings.TrimSpace(e.BaseURL) == ""
	info, known := embedlocal.TextInfoFor(e.Model)
	ollama := strings.TrimSpace(e.Model) != "" && cfg.Sources["search_embeddings_base_url"] != "KATA_SEARCH_EMBEDDINGS_BASE_URL" && stockOllama(*e)
	stock := (selectedLocal || ollama) && known && info.Name == embedlocal.TextModel && (e.Dims == 0 || e.Dims == 768) && !e.RequestDimensions && e.DocumentPrefix == "" && e.DocumentSuffix == "" && e.QueryPrefix == "" && e.QuerySuffix == "" && e.FingerprintSalt == "" && e.ModelContextTokens == 0 && e.MaxBatchTokens == 0 && e.BatchSize == 0 && e.TimeoutSeconds == 0
	if stock && cfg.Sources["search_embeddings_model"] != "KATA_SEARCH_EMBEDDINGS_MODEL" && cfg.Sources["search_embeddings_dims"] != "KATA_SEARCH_EMBEDDINGS_DIMS" {
		e.Local, e.BaseURL = true, ""
		granite, _ := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
		e.Model, e.Dims, e.BuiltInDefault = embedlocal.Granite30MModel, granite.Dimensions, true
	} else if e.Model == "" && (selectedLocal || e.Local && cfg.Sources["search_embeddings_base_url"] == "KATA_SEARCH_EMBEDDINGS_BASE_URL") {
		e.Model = embedlocal.TextModel
	}
}

// StorageConfig is the [storage] block of <KATA_HOME>/config.toml. An empty
// DSN means "no override from the file" — env (KATA_DSN, KATA_DB) or the
// default <KATA_HOME>/kata.db wins. See config.KataDSN.
type StorageConfig struct {
	DSN      string                `toml:"dsn"`
	SQLite   SQLiteStorageConfig   `toml:"sqlite"`
	Postgres PostgresStorageConfig `toml:"postgres"`
}

// PostgresStorageConfig controls the schema selected by Postgres connections
// and whether a serving process may prepare it. Empty fields select pgstore's
// standalone defaults: schema "kata" and mode "bootstrap".
type PostgresStorageConfig struct {
	Schema        string `toml:"schema"`
	Mode          string `toml:"mode"`
	SchemaOwner   string `toml:"schema_owner"`
	AllowInsecure bool   `toml:"allow_insecure"`
}

// IsValidateMode reports whether the configured PostgreSQL schema mode is
// validate, which performs no DDL or startup migrations.
func (c PostgresStorageConfig) IsValidateMode() bool {
	return strings.TrimSpace(c.Mode) == "validate"
}

// DefaultGitHubSyncTokenEnv is the environment variable name used for
// daemon GitHub sync tokens when [github_sync].token_env is omitted.
const DefaultGitHubSyncTokenEnv = "KATA_GITHUB_TOKEN" // #nosec G101 -- environment variable name, not a credential value.

// DefaultGitHubSyncTokenHost is the GitHub host that may receive the default
// daemon GitHub sync token.
const DefaultGitHubSyncTokenHost = "github.com"

// GitHubSyncConfig is the [github_sync] block of <KATA_HOME>/config.toml.
type GitHubSyncConfig struct {
	TokenEnv  string            `toml:"token_env"`
	TokenHost string            `toml:"token_host"`
	Apps      []GitHubAppConfig `toml:"app"`
}

// TokenEnvName returns the configured GitHub sync token environment variable,
// defaulting to KATA_GITHUB_TOKEN when unset.
func (c GitHubSyncConfig) TokenEnvName() string {
	if v := strings.TrimSpace(c.TokenEnv); v != "" {
		return v
	}
	return DefaultGitHubSyncTokenEnv
}

// TokenHostName returns the GitHub host allowed to receive the configured env
// token, defaulting to github.com when unset.
func (c GitHubSyncConfig) TokenHostName() string {
	if v := strings.ToLower(strings.TrimSpace(c.TokenHost)); v != "" {
		return v
	}
	return DefaultGitHubSyncTokenHost
}

// GitHubAppConfig is one [[github_sync.app]] credential entry.
type GitHubAppConfig struct {
	Host           string `toml:"host"`
	Owner          string `toml:"owner"`
	AppID          int64  `toml:"app_id"`
	InstallationID int64  `toml:"installation_id"`
	PrivateKeyPath string `toml:"private_key_path"`
}

// NormalizeGitHubSyncConfig applies the same defaults and validation used by
// daemon configuration loading to a programmatically supplied configuration.
func NormalizeGitHubSyncConfig(cfg GitHubSyncConfig) (GitHubSyncConfig, error) {
	daemonCfg := DaemonConfig{GitHubSync: cfg}
	trimGitHubSync(&daemonCfg)
	if err := validateGitHubSync(daemonCfg.GitHubSync); err != nil {
		return GitHubSyncConfig{}, err
	}
	return daemonCfg.GitHubSync, nil
}

// AuthConfig is the [auth] block of <KATA_HOME>/config.toml. An empty
// Token disables bearer auth — appropriate for Unix-socket and loopback-TCP
// deployments; non-loopback TCP requires either --insecure-readonly with no
// token, a token plus TrustPrivateNetwork, or the explicit
// AllowUnauthenticatedPrivateNetworkWrites opt-in on a literal private IP bind.
//
// KATA_AUTH_TOKEN, when set, overrides the TOML value. Use it for
// ephemeral or CI-only tokens that should never be persisted to disk.
// KATA_TRUST_PRIVATE_NETWORK=1 is equivalent to trust_private_network = true.
// KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES=1 is equivalent to
// allow_unauthenticated_private_network_writes = true.
// KATA_ALLOW_IDENTITY_CONNECTOR_ADMINISTRATION=1 is equivalent to
// allow_identity_connector_administration = true.
type AuthConfig struct {
	Token                                    string      `toml:"token"`
	TokenFile                                string      `toml:"token_file"`
	TokenEnv                                 string      `toml:"token_env"`
	AutoToken                                *bool       `toml:"auto_token"`
	Source                                   string      `toml:"-"`
	CredentialError                          error       `toml:"-"`
	TrustPrivateNetwork                      bool        `toml:"trust_private_network"`
	AllowUnauthenticatedPrivateNetworkWrites bool        `toml:"allow_unauthenticated_private_network_writes"`
	RequireTokenIdentity                     bool        `toml:"require_token_identity"`
	AllowIdentityConnectorAdministration     bool        `toml:"allow_identity_connector_administration"`
	Proxy                                    ProxyConfig `toml:"proxy"`
}

// WebConfig is the [web] block of <KATA_HOME>/config.toml. Listen overrides
// the default ephemeral loopback browser address; port zero asks the OS to
// assign an available port. PublicOrigin declares the exact browser authority
// when Kata is served through an HTTPS terminator or development proxy; it is
// never inferred from request headers. LocalHostnames declares that the public
// origin's hostname reaches this daemon only from this computer.
type WebConfig struct {
	Listen         string   `toml:"listen"`
	PublicOrigin   string   `toml:"public_origin"`
	AllowedHosts   []string `toml:"allowed_hosts"`
	LocalHostnames []string `toml:"local_hostnames"`
}

// HasLocalPublicOrigin reports whether the operator declared the public
// origin's hostname local to this computer. It says nothing about the listener
// or the peer, which callers must still check.
func (c WebConfig) HasLocalPublicOrigin() bool {
	origin, err := url.Parse(c.PublicOrigin)
	return err == nil && origin.Hostname() != "" && slices.Contains(c.LocalHostnames, origin.Hostname())
}

// ProxyConfig is the [auth.proxy] sub-table. Both keys empty/absent means
// trusted-proxy actor mode is off; this is the default.
type ProxyConfig struct {
	TrustedActorHeader    string   `toml:"trusted_actor_header"`
	TrustedProxyListeners []string `toml:"trusted_proxy_listeners"`
}

// TUIConfig holds TUI user preferences from <KATA_HOME>/config.toml.
type TUIConfig struct {
	// Mouse enables Bubble Tea mouse cell-motion capture and additive
	// click/wheel navigation. Default false preserves native selection.
	Mouse       bool  `toml:"mouse"`
	ConfirmQuit *bool `toml:"confirm_quit"`
	// Limit caps the issues loaded into the TUI queue working set.
	// Nil uses the default (2000); 0 disables the limit.
	Limit *int `toml:"limit"`
}

// ValidateTUILimit checks that limit is non-negative and leaves room for the
// TUI and daemon one-row truncation probes.
func ValidateTUILimit(limit int) error {
	if limit < 0 {
		return errors.New("must be non-negative")
	}
	if limit > math.MaxInt-2 {
		return errors.New("must allow truncation probing")
	}
	return nil
}

// AgentOutputConfig holds client-only --agent output settings from the
// [agent_output] section of <KATA_HOME>/config.toml. A nil field is unset.
type AgentOutputConfig struct {
	LineWidth      *int `toml:"line_width"`
	IndexThreshold *int `toml:"index_threshold"`
}

// DisplayConfig holds client-only display preferences from <KATA_HOME>/config.toml.
type DisplayConfig struct {
	MarkdownRenderer []string `toml:"markdown_renderer"`
}

// CatalogDaemonConfig is a single named entry in the daemon catalog
// (top-level [[daemon]] in <KATA_HOME>/config.toml).
type CatalogDaemonConfig struct {
	Name  string `toml:"name"`
	Local bool   `toml:"local"`
	URL   string `toml:"url"`
	// Home and InstanceUID bind a local entry to an existing spoke database.
	Home        string `toml:"home"`
	InstanceUID string `toml:"instance_uid"`
	// Token is the inline bearer token; it wins over TokenFile and TokenEnv.
	Token string `toml:"token"`
	// TokenFile names an owner-only credential file.
	TokenFile string `toml:"token_file"`
	// TokenEnv names an environment variable holding the bearer token, so
	// the secret stays out of the config file. Resolved by clients only when
	// they select this daemon target.
	TokenEnv           string           `toml:"token_env"`
	Certificate        *string          `toml:"certificate"`
	CredentialProvider []string         `toml:"credential_provider"`
	Transport          CatalogTransport `toml:"-"`
	AllowInsecure      bool             `toml:"allow_insecure"`
}

// CloseConfig is the [close] block of <KATA_HOME>/config.toml.
type CloseConfig struct {
	Throttle   CloseThrottleConfig `toml:"throttle"`
	Transcript closeTranscriptFile `toml:"transcript"`
}

const defaultCloseThrottleWindow = 60 * time.Second

// CloseThrottleConfig toggles the opt-in sibling-burst and repeated-message
// guards. Enabled is a *bool so an absent key defaults to disabled; operators
// who want burst throttling can set `enabled = true`.
//
// The on/off behavior is daemon-wide: every project served by this
// daemon picks up the same policy. Per-project knobs would need a
// project_settings table and are out of scope for v1.
type CloseThrottleConfig struct {
	Enabled *bool  `toml:"enabled"`
	Window  string `toml:"window"`
}

// ThrottleEnabled returns the resolved sibling-burst policy. Burst throttling
// is off unless explicitly enabled.
func (c CloseThrottleConfig) ThrottleEnabled() bool {
	if c.Enabled == nil {
		return false
	}
	return *c.Enabled
}

// ThrottleWindow returns the resolved sibling-burst look-back window. The
// default is 60 seconds; configured values use Go duration syntax, such as
// "30s", "2m", or "1h".
func (c CloseThrottleConfig) ThrottleWindow() (time.Duration, error) {
	if strings.TrimSpace(c.Window) == "" {
		return defaultCloseThrottleWindow, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(c.Window))
	if err != nil {
		return 0, fmt.Errorf("close.throttle.window: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("close.throttle.window must be positive")
	}
	return d, nil
}

// SafeDiagnosticError marks a configuration error whose text contains no
// credentials, file contents, or parser output. It may name a validated
// address or field and is suitable for display in diagnostic reports.
type SafeDiagnosticError struct {
	err error
}

func (e *SafeDiagnosticError) Error() string { return e.err.Error() }
func (e *SafeDiagnosticError) Unwrap() error { return e.err }

// ReadDaemonConfig parses <KATA_HOME>/config.toml. Returns a zero-value
// DaemonConfig and nil error when the file is absent — daemon startup
// should not fail just because the file isn't there. Other I/O or parse
// errors are returned so a typo doesn't silently fall back to defaults.
func ReadDaemonConfig() (*DaemonConfig, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return nil, err
	}
	return readDaemonConfig(path, true, false)
}

// ReadDaemonConfigForHome reads a selected home's configuration without
// applying the calling client's daemon environment overrides.
func ReadDaemonConfigForHome(home string) (*DaemonConfig, error) {
	return readDaemonConfig(filepath.Join(home, "config.toml"), false, false)
}

// ReadDaemonCatalogAndAuthPolicy reads the selected daemon, catalog, and
// private-network trust policy. It ignores local bearer credentials and
// unrelated daemon settings because callers may use an origin-scoped
// credential from the selected catalog entry.
func ReadDaemonCatalogAndAuthPolicy() (*DaemonConfig, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	if errors.Is(err, os.ErrNotExist) {
		return &DaemonConfig{Auth: AuthConfig{TrustPrivateNetwork: EnvTruthy("KATA_TRUST_PRIVATE_NETWORK")}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return ParseDaemonCatalog(path, data)
}

// ParseDaemonCatalogEdit checks a proposed catalog against dependent project
// mappings. Ordinary catalog reads must still work to repair a broken mapping.
func ParseDaemonCatalogEdit(path string, data []byte) (*DaemonConfig, error) {
	cfg, err := ParseDaemonCatalog(path, data)
	if err != nil {
		return nil, err
	}
	var file struct {
		Federation FederationConfig `toml:"federation"`
	}
	if _, err := toml.Decode(string(data), &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.Federation = file.Federation
	trimFederationConfig(cfg)
	if err := validateFederationConfig(cfg); err != nil {
		return nil, fmt.Errorf("%w. Update the project mapping before changing its hub", err)
	}
	return cfg, nil
}

// ParseDaemonCatalog validates a config snapshot without reading any credentials.
// Callers editing the catalog can check the proposed file before replacing it.
func ParseDaemonCatalog(path string, data []byte) (*DaemonConfig, error) {
	var (
		activeDaemon        string
		trustPrivateNetwork bool
		daemons             []CatalogDaemonConfig
		undecoded           []toml.Key
	)
	if parsed := parseDaemonConfigCached(data); parsed.err == nil {
		activeDaemon = parsed.cfg.ActiveDaemon
		trustPrivateNetwork = parsed.cfg.Auth.TrustPrivateNetwork
		daemons = slices.Clone(parsed.cfg.Daemons)
		for i := range daemons {
			d := &daemons[i]
			d.CredentialProvider = slices.Clone(d.CredentialProvider)
			if d.Certificate != nil {
				d.Certificate = new(*d.Certificate)
			}
		}
		undecoded = parsed.undecoded
	} else {
		var file struct {
			ActiveDaemon string                `toml:"active_daemon"`
			Auth         AuthConfig            `toml:"auth"`
			Daemons      []CatalogDaemonConfig `toml:"daemon"`
		}
		meta, err := toml.Decode(string(data), &file)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		activeDaemon = file.ActiveDaemon
		trustPrivateNetwork = file.Auth.TrustPrivateNetwork
		daemons = file.Daemons
		undecoded = meta.Undecoded()
	}
	var unknown []string
	for _, key := range undecoded {
		name := key.String()
		if strings.HasPrefix(name, "auth.") || strings.HasPrefix(name, "daemon.") {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("parse %s: unknown key(s): %s", path, strings.Join(unknown, ", "))
	}
	cfg := &DaemonConfig{
		ActiveDaemon: activeDaemon,
		Auth:         AuthConfig{TrustPrivateNetwork: trustPrivateNetwork || EnvTruthy("KATA_TRUST_PRIVATE_NETWORK")},
		Daemons:      daemons,
	}
	trimDaemonCatalog(cfg)
	if err := normalizeDaemonCatalog(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readDaemonConfig(path string, mergeEnv, skipSupervisedAuth bool) (*DaemonConfig, error) {
	var cfg DaemonConfig
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	switch {
	case err == nil:
		meta, err := toml.Decode(string(data), &cfg)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if u := meta.Undecoded(); len(u) > 0 {
			keys := make([]string, 0, len(u))
			for _, k := range u {
				if !isClientConfigKey(k) {
					keys = append(keys, k.String())
				}
			}
			if len(keys) > 0 {
				return nil, fmt.Errorf("parse %s: unknown key(s): %s", path, strings.Join(keys, ", "))
			}
		}
		cfg.Timezone = strings.TrimSpace(cfg.Timezone)
		cfg.Listen = strings.TrimSpace(cfg.Listen)
		cfg.AutostartIdleTimeout = strings.TrimSpace(cfg.AutostartIdleTimeout)
		cfg.Auth.Token = strings.TrimSpace(cfg.Auth.Token)
		cfg.Auth.Proxy.TrustedActorHeader = strings.TrimSpace(cfg.Auth.Proxy.TrustedActorHeader)
		cfg.Web.Listen = strings.TrimSpace(cfg.Web.Listen)
		cfg.Web.PublicOrigin = strings.TrimSpace(cfg.Web.PublicOrigin)
		cfg.Storage.DSN = strings.TrimSpace(cfg.Storage.DSN)
		cfg.Storage.Postgres.Schema = strings.TrimSpace(cfg.Storage.Postgres.Schema)
		cfg.Storage.Postgres.Mode = strings.TrimSpace(cfg.Storage.Postgres.Mode)
		cfg.Close.Throttle.Window = strings.TrimSpace(cfg.Close.Throttle.Window)
		trimSearchEmbeddings(&cfg)
		trimDaemonCatalog(&cfg)
		trimFederationConfig(&cfg)
		trimCronConfig(&cfg.Cron)
		trimGitHubSync(&cfg)
	case errors.Is(err, os.ErrNotExist):
		// Absent file: fall through with zero-value cfg. Env merge and
		// validation below still apply so an env-only misconfig is
		// caught the same way a TOML-only one is.
	default:
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := ValidateSocketActivation(cfg.SocketActivation); err != nil {
		return nil, err
	}
	initializeDeploymentSources(&cfg)
	if mergeEnv {
		applyDaemonConfigEnv(&cfg, true)
		if err := applyDeploymentEnv(&cfg); err != nil {
			return nil, err
		}
	}
	if !skipSupervisedAuth || cfg.AutostartEnabled() {
		if err := resolveAuthCredential(&cfg.Auth); err != nil {
			return nil, err
		}
	}
	if cfg.Sources["auth"] != "KATA_AUTH_TOKEN" {
		cfg.Sources["auth"], _, _ = strings.Cut(cfg.Auth.Source, ":")
	}
	if _, err := cfg.Storage.SQLite.BusyTimeoutDuration(); err != nil {
		return nil, err
	}
	if _, err := cfg.AutostartIdleTimeoutDuration(); err != nil {
		return nil, err
	}
	cfg.Backup.Dir = strings.TrimSpace(cfg.Backup.Dir)
	if cfg.Backup.Dir != "" {
		dir := cfg.Backup.Dir
		if dir != "~" { // expandHome accepts a bare ~; backups need a named folder.
			dir, err = expandHome(dir)
			if err != nil {
				return nil, fmt.Errorf("backup.dir: resolve user home: %w", err)
			}
		}
		if !filepath.IsAbs(dir) {
			return nil, &SafeDiagnosticError{err: fmt.Errorf("backup.dir (KATA_BACKUP_DIR) must be an absolute path or start with ~/")}
		}
		cfg.Backup.Dir = filepath.Clean(dir)
	}
	if _, _, _, err := cfg.Backup.Durations(); err != nil {
		return nil, err
	}
	if _, err := cfg.MCPEvents.MaxTTLDuration(); err != nil {
		return nil, err
	}
	if cfg.Timezone != "" {
		if _, err := time.LoadLocation(cfg.Timezone); err != nil {
			return nil, fmt.Errorf("timezone %q is not a valid IANA timezone: %w", cfg.Timezone, err)
		}
	}
	if err := normalizeWebConfig(&cfg.Web, cfg.Auth); err != nil {
		return nil, err
	}
	if err := validateAuthProxy(cfg.Auth.Proxy); err != nil {
		return nil, err
	}
	if err := cfg.FileEvidence.Validate(); err != nil {
		return nil, err
	}
	if _, err := cfg.Close.Throttle.ThrottleWindow(); err != nil {
		return nil, err
	}
	if err := normalizeDocbank(&cfg.Docbank); err != nil {
		return nil, err
	}
	resolveBuiltInDefault(&cfg)
	if err := ValidateEmbeddings(cfg.Search.Embeddings); err != nil {
		return nil, err
	}
	if err := validateGitHubSync(cfg.GitHubSync); err != nil {
		return nil, err
	}
	notionSync, err := NormalizeNotionSyncConfig(cfg.NotionSync)
	if err != nil {
		return nil, err
	}
	cfg.NotionSync = notionSync
	planeSync, err := NormalizePlaneSyncConfig(cfg.PlaneSync)
	if err != nil {
		return nil, err
	}
	cfg.PlaneSync = planeSync
	linearSync, err := NormalizeLinearSyncConfig(cfg.LinearSync)
	if err != nil {
		return nil, err
	}
	cfg.LinearSync = linearSync
	twentySync, err := NormalizeTwentySyncConfig(cfg.TwentySync)
	if err != nil {
		return nil, err
	}
	cfg.TwentySync = twentySync
	todoistSync, err := NormalizeTodoistSyncConfig(cfg.TodoistSync)
	if err != nil {
		return nil, err
	}
	cfg.TodoistSync = todoistSync
	tickTickSync, err := NormalizeTickTickSyncConfig(cfg.TickTickSync)
	if err != nil {
		return nil, err
	}
	cfg.TickTickSync = tickTickSync
	gitLabSync, err := NormalizeGitLabSyncConfig(cfg.GitLabSync)
	if err != nil {
		return nil, err
	}
	cfg.GitLabSync = gitLabSync
	connectors, err := NormalizeConnectorConfigs(cfg.Connectors)
	if err != nil {
		return nil, err
	}
	cfg.Connectors = connectors
	if err := normalizeDaemonCatalog(&cfg); err != nil {
		return nil, err
	}
	// SafeDiagnosticError shows these errors in kata doctor, so errors added to
	// normalizeFederationSigning must not contain credentials, file contents, or parser output.
	if err := normalizeFederationSigning(&cfg, filepath.Dir(path)); err != nil {
		return nil, &SafeDiagnosticError{err: err}
	}
	if err := cfg.Cron.Validate(); err != nil {
		return nil, err
	}
	if err := validateFederationConfig(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ReadAgentOutputConfig parses the [agent_output] section of
// <KATA_HOME>/config.toml. Range checks belong to the caller, which falls back
// to its defaults instead of failing a read.
func ReadAgentOutputConfig() (AgentOutputConfig, error) {
	var file struct {
		AgentOutput AgentOutputConfig `toml:"agent_output"`
	}
	if _, err := decodeConfigSection("agent_output", &file); err != nil {
		return AgentOutputConfig{}, err
	}
	return file.AgentOutput, nil
}

// ReadDisplayConfig parses client-only display preferences from
// <KATA_HOME>/config.toml. It validates only the [display] section so
// unrelated daemon and client settings do not affect renderer selection.
func ReadDisplayConfig() (DisplayConfig, error) {
	var file struct {
		Display DisplayConfig `toml:"display"`
	}
	if _, err := decodeConfigSection("display", &file); err != nil {
		return DisplayConfig{}, err
	}
	if len(file.Display.MarkdownRenderer) > 0 && file.Display.MarkdownRenderer[0] == "" {
		return DisplayConfig{}, fmt.Errorf("display.markdown_renderer executable must not be empty")
	}
	return file.Display, nil
}

// ReadTUIConfig reads only the client preferences in [tui].
func ReadTUIConfig() (TUIConfig, error) {
	var file struct {
		TUI TUIConfig `toml:"tui"`
	}
	if _, err := decodeConfigSection("tui", &file); err != nil {
		return TUIConfig{}, err
	}
	if file.TUI.Limit != nil {
		if err := ValidateTUILimit(*file.TUI.Limit); err != nil {
			return TUIConfig{}, fmt.Errorf("tui.limit %w", err)
		}
	}
	return file.TUI, nil
}

// ReadSearchConfig reads [search] with the daemon's embedding environment
// overrides and validation. Unrelated sections remain opaque.
func ReadSearchConfig() (SearchConfig, error) {
	var file struct {
		Search SearchConfig `toml:"search"`
	}
	if _, err := decodeConfigSection("search", &file); err != nil {
		return SearchConfig{}, err
	}
	return resolveSearchConfig(file.Search)
}

// ParseSearchConfig applies the same environment overrides and validation as daemon startup.
func ParseSearchConfig(data []byte) (SearchConfig, error) {
	search, err := ParseSearchFile(data)
	if err != nil {
		return SearchConfig{}, err
	}
	return resolveSearchConfig(search)
}

// ParseSearchFile reads [search] as written, without environment overrides or validation.
func ParseSearchFile(data []byte) (SearchConfig, error) {
	var file struct {
		Search SearchConfig `toml:"search"`
	}
	if err := decodeSectionData(data, "search", &file); err != nil {
		return SearchConfig{}, err
	}
	cfg := DaemonConfig{Search: file.Search}
	trimSearchEmbeddings(&cfg)
	return cfg.Search, nil
}

func resolveSearchConfig(search SearchConfig) (SearchConfig, error) {
	// Reuse the daemon's deployment overlay so search environment overrides stay consistent.
	cfg := DaemonConfig{Search: search}
	trimSearchEmbeddings(&cfg)
	initializeDeploymentSources(&cfg)
	if err := applyDeploymentEnv(&cfg); err != nil {
		return SearchConfig{}, err
	}
	resolveBuiltInDefault(&cfg)
	if err := ValidateEmbeddings(cfg.Search.Embeddings); err != nil {
		return SearchConfig{}, err
	}
	return cfg.Search, nil
}

func decodeConfigSection(name string, dst any) (string, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return path, err
	}
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return path, fmt.Errorf("read %s: %w", path, err)
	}
	if err := decodeSectionData(data, name, dst); err != nil {
		return path, fmt.Errorf("parse %s: %w", path, err)
	}
	return path, nil
}

func decodeSectionData(data []byte, name string, dst any) error {
	meta, err := toml.Decode(string(data), dst)
	if err != nil {
		return err
	}
	return checkUndecodedSection(meta.Undecoded(), name)
}

func checkUndecodedSection(undecoded []toml.Key, name string) error {
	var unknown []string
	for _, key := range undecoded {
		if len(key) > 0 && key[0] == name && !isSearchClientKey(key) {
			unknown = append(unknown, key.String())
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("unknown %s key(s): %s", name, strings.Join(unknown, ", "))
	}
	return nil
}

func isSearchClientKey(key toml.Key) bool {
	return len(key) >= 2 && key[0] == "search" && key[1] == "default_status"
}

func isClientConfigKey(key toml.Key) bool {
	if isSearchClientKey(key) {
		return true
	}
	return len(key) > 0 && (key[0] == "display" || key[0] == "create" || key[0] == "agent_hooks" || key[0] == "agent_output")
}

func normalizeWebConfig(cfg *WebConfig, auth AuthConfig) error {
	for i, raw := range cfg.AllowedHosts {
		authority, err := NormalizeWebHostAuthority(raw)
		if err != nil {
			return fmt.Errorf("web.allowed_hosts: invalid authority %q", raw)
		}
		cfg.AllowedHosts[i] = authority
	}
	if err := normalizeLocalHostnames(cfg, auth); err != nil {
		return err
	}
	if cfg.PublicOrigin == "" {
		return nil
	}
	u, err := url.Parse(cfg.PublicOrigin)
	if err != nil {
		return fmt.Errorf("web.public_origin: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return errors.New("web.public_origin must be an HTTP or HTTPS origin without credentials, path, query, or fragment")
	}
	u.Path = ""
	localHostname := slices.Contains(cfg.LocalHostnames, u.Hostname())
	if len(cfg.LocalHostnames) != 0 && !localHostname {
		return errors.New("web.local_hostnames must include the hostname in web.public_origin")
	}
	// Token identity has no local sign-in, so its login token still needs a
	// protected connection.
	plaintextAllowed := isLoopbackWebOrigin(u) || (localHostname && !auth.RequireTokenIdentity)
	if u.Scheme == "http" && !plaintextAllowed && !auth.TrustPrivateNetwork {
		return errors.New("web.public_origin: non-loopback HTTP requires auth.trust_private_network = true")
	}
	canonical, err := httpurl.CanonicalHTTPOrigin(u.String())
	if err != nil {
		return fmt.Errorf("web.public_origin: %w", err)
	}
	cfg.PublicOrigin = canonical
	return nil
}

// normalizeLocalHostnames canonicalizes web.local_hostnames and refuses settings
// that serve the browser to other computers or name another trust boundary.
func normalizeLocalHostnames(cfg *WebConfig, auth AuthConfig) error {
	if len(cfg.LocalHostnames) == 0 {
		return nil
	}
	for i, raw := range cfg.LocalHostnames {
		host, err := NormalizeWebHostAuthority(raw)
		if err != nil || strings.ContainsAny(host, "*:") || strings.HasPrefix(host, ".") || net.ParseIP(host) != nil {
			return fmt.Errorf("web.local_hostnames: %q must be one exact hostname without a scheme, port, or wildcard", raw)
		}
		cfg.LocalHostnames[i] = host
	}
	switch {
	case cfg.PublicOrigin == "":
		return errors.New("web.local_hostnames requires web.public_origin")
	case len(cfg.AllowedHosts) != 0:
		return errors.New("web.local_hostnames cannot be combined with web.allowed_hosts")
	case strings.TrimSpace(auth.Proxy.TrustedActorHeader) != "" || len(auth.Proxy.TrustedProxyListeners) != 0:
		return errors.New("web.local_hostnames cannot be combined with auth.proxy")
	case auth.AllowUnauthenticatedPrivateNetworkWrites:
		return errors.New("web.local_hostnames cannot be combined with auth.allow_unauthenticated_private_network_writes")
	}
	return nil
}

// NormalizeWebHostAuthority validates and canonicalizes one exact HTTP Host
// authority. It is shared by config loading and listener construction so a
// programmatic policy cannot admit shapes config.toml would reject.
func NormalizeWebHostAuthority(raw string) (string, error) {
	authority := strings.ToLower(strings.TrimSpace(raw))
	u, err := url.Parse("http://" + authority)
	if err != nil || authority == "" || u.Host != authority || u.Hostname() == "" ||
		u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || strings.HasSuffix(authority, ":") {
		return "", errors.New("invalid HTTP Host authority")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("invalid HTTP Host port")
		}
	}
	return authority, nil
}

func isLoopbackWebOrigin(origin *url.URL) bool {
	host := origin.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ReadAuthConfig parses only the daemon auth settings from <KATA_HOME>/config.toml.
// It intentionally skips daemon-catalog normalization so auth-only clients do not
// lose [auth] settings because an unrelated catalog entry is unavailable.
func ReadAuthConfig() (AuthConfig, error) {
	return readAuthConfig(true)
}

// ReadAuthConfigForPolicy parses daemon auth policy without resolving or
// returning the local bearer credential.
func ReadAuthConfigForPolicy() (AuthConfig, error) {
	return readAuthConfig(false)
}

func readAuthConfig(resolveCredential bool) (AuthConfig, error) {
	path, err := DaemonConfigPath()
	if err != nil {
		return AuthConfig{}, err
	}
	var cfg DaemonConfig
	data, err := os.ReadFile(path) // #nosec G304 -- path is derived from KATA_HOME, not user input
	switch {
	case err == nil:
		parsed := parseDaemonConfigCached(data)
		if parsed.err != nil {
			return AuthConfig{}, fmt.Errorf("parse %s: %w", path, parsed.err)
		}
		if len(parsed.undecoded) > 0 {
			keys := make([]string, 0, len(parsed.undecoded))
			for _, k := range parsed.undecoded {
				if !isClientConfigKey(k) {
					keys = append(keys, k.String())
				}
			}
			if len(keys) > 0 {
				return AuthConfig{}, fmt.Errorf("parse %s: unknown key(s): %s", path, strings.Join(keys, ", "))
			}
		}
		cfg.Auth = cloneAuthConfig(parsed.cfg.Auth)
		cfg.Auth.Token = strings.TrimSpace(cfg.Auth.Token)
		cfg.Auth.Proxy.TrustedActorHeader = strings.TrimSpace(cfg.Auth.Proxy.TrustedActorHeader)
	case errors.Is(err, os.ErrNotExist):
		// Absent file: env overlays below still apply.
	default:
		return AuthConfig{}, fmt.Errorf("read %s: %w", path, err)
	}
	applyDaemonConfigEnv(&cfg, resolveCredential)
	if resolveCredential {
		if err := resolveAuthCredential(&cfg.Auth); err != nil {
			return cfg.Auth, err
		}
	} else {
		clearAuthCredential(&cfg.Auth)
	}
	if err := validateAuthProxy(cfg.Auth.Proxy); err != nil {
		return AuthConfig{}, err
	}
	return cfg.Auth, nil
}

func clearAuthCredential(auth *AuthConfig) {
	auth.Token = ""
	auth.TokenFile = ""
	auth.TokenEnv = ""
	auth.Source = ""
	auth.CredentialError = nil
}

func trimSearchEmbeddings(cfg *DaemonConfig) {
	e := &cfg.Search.Embeddings
	e.API = embedconfig.API(strings.TrimSpace(string(e.API)))
	e.BaseURL = strings.TrimSpace(e.BaseURL)
	e.Model = strings.TrimSpace(e.Model)
	e.APIKey = strings.TrimSpace(e.APIKey)
	e.APIKeyEnv = strings.TrimSpace(e.APIKeyEnv)
	e.APIKeyFile = strings.TrimSpace(e.APIKeyFile)
	e.FingerprintSalt = strings.TrimSpace(e.FingerprintSalt)
}

func trimDaemonCatalog(cfg *DaemonConfig) {
	cfg.ActiveDaemon = strings.TrimSpace(cfg.ActiveDaemon)
	for i := range cfg.Daemons {
		cfg.Daemons[i].Name = strings.TrimSpace(cfg.Daemons[i].Name)
		cfg.Daemons[i].URL = strings.TrimSpace(cfg.Daemons[i].URL)
		cfg.Daemons[i].Token = strings.TrimSpace(cfg.Daemons[i].Token)
		cfg.Daemons[i].TokenFile = strings.TrimSpace(cfg.Daemons[i].TokenFile)
		cfg.Daemons[i].TokenEnv = strings.TrimSpace(cfg.Daemons[i].TokenEnv)
	}
}

func trimGitHubSync(cfg *DaemonConfig) {
	cfg.GitHubSync.TokenEnv = strings.TrimSpace(cfg.GitHubSync.TokenEnv)
	cfg.GitHubSync.TokenHost = strings.ToLower(strings.TrimSpace(cfg.GitHubSync.TokenHost))
	for i := range cfg.GitHubSync.Apps {
		app := &cfg.GitHubSync.Apps[i]
		app.Host = strings.ToLower(strings.TrimSpace(app.Host))
		if app.Host == "" {
			app.Host = "github.com"
		}
		app.Owner = strings.TrimSpace(app.Owner)
		app.PrivateKeyPath = strings.TrimSpace(app.PrivateKeyPath)
	}
}

func validateGitHubSync(cfg GitHubSyncConfig) error {
	seen := make(map[string]struct{}, len(cfg.Apps))
	for i := range cfg.Apps {
		app := cfg.Apps[i]
		if app.Owner == "" {
			return errors.New("github_sync.app: owner is required")
		}
		if app.AppID <= 0 {
			return errors.New("github_sync.app: app_id is required")
		}
		if app.InstallationID <= 0 {
			return errors.New("github_sync.app: installation_id is required")
		}
		if app.PrivateKeyPath == "" {
			return errors.New("github_sync.app: private_key_path is required")
		}
		key := app.Host + "/" + strings.ToLower(app.Owner)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("github_sync.app: duplicate app for %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func normalizeDaemonCatalog(cfg *DaemonConfig) error {
	names := make(map[string]struct{}, len(cfg.Daemons))
	for i := range cfg.Daemons {
		d := &cfg.Daemons[i]
		if d.Name == "" {
			return errors.New("daemon: name is required")
		}
		if _, ok := names[d.Name]; ok {
			return fmt.Errorf("daemon: duplicate daemon name %q", d.Name)
		}
		names[d.Name] = struct{}{}
		if d.Local == (d.URL != "") {
			return fmt.Errorf("daemon %q: exactly one of local or url is required", d.Name)
		}
		if err := d.prepareTransport(); err != nil {
			return fmt.Errorf("daemon %q: %w", d.Name, err)
		}
		if err := normalizeLocalProfileEntry(d); err != nil {
			return err
		}
	}
	if cfg.ActiveDaemon != "" {
		if _, ok := names[cfg.ActiveDaemon]; !ok {
			return fmt.Errorf("active_daemon %q is not in daemon catalog", cfg.ActiveDaemon)
		}
	}
	return nil
}

// validateAuthProxy rejects the dangerous partial-config case where the
// operator names a trusted-proxy header but forgets to enumerate any trusted
// listeners. A silent no-op there would look like proxy attribution is enabled
// while the daemon still trusts whatever body actor a client supplied.
//
// The inverse (listeners without a header) is dead config — the mode stays off
// because the header name is empty — and is accepted silently.
func validateAuthProxy(p ProxyConfig) error {
	if p.TrustedActorHeader != "" && len(p.TrustedProxyListeners) == 0 {
		return errors.New(
			"auth.proxy: trusted_actor_header is set but trusted_proxy_listeners is empty. " +
				"Set both to enable proxy attribution, or unset the header to disable")
	}
	return nil
}

// ValidateEmbeddings rejects partial or contradictory [search.embeddings]
// config. base_url and model must both be set or both omitted (a half-set
// section is an operator mistake, not a usable default). Credential precedence
// is documented; multiple credential sources are allowed.
// The numeric knobs are sizes/durations, so negatives are invalid.
func ValidateEmbeddings(e EmbeddingsConfig) error {
	if e.API != "" && e.API != embedconfig.APIOpenAI && e.API != embedconfig.APIVertex {
		return errors.New("search.embeddings: api must be openai or vertex")
	}
	if e.API == embedconfig.APIVertex && (e.Local || e.APIKey != "" || e.APIKeyFile != "" || e.APIKeyEnv != "") {
		return errors.New("search.embeddings: vertex cannot use local or an API key")
	}
	if e.API == embedconfig.APIVertex && e.RequestDimensions {
		return errors.New("search.embeddings: vertex cannot use request_dimensions")
	}
	hasBase := strings.TrimSpace(e.BaseURL) != ""
	hasModel := strings.TrimSpace(e.Model) != ""
	if e.API == embedconfig.APIVertex && (!hasBase || !hasModel) {
		return errors.New("search.embeddings: vertex requires base_url and model")
	}
	if e.Local && !hasBase {
		// Kit provides the built-in model aliases and widths.
		if !e.LocalRecipeCompatible() {
			return errors.New("search.embeddings: local requires a supported built-in model and its width (Nomic also supports smaller requested widths)")
		}
	} else if hasBase != hasModel {
		return errors.New(
			"search.embeddings: base_url and model must both be set or both omitted")
	}
	if e.Dims < 0 || e.BatchSize < 0 || e.TimeoutSeconds < 0 {
		return errors.New(
			"search.embeddings: dims, batch_size, and timeout_seconds must be non-negative")
	}
	return nil
}

func applyDaemonConfigEnv(cfg *DaemonConfig, includeAuthCredentials bool) {
	if includeAuthCredentials {
		if value := strings.TrimSpace(os.Getenv("KATA_AUTH_TOKEN_FILE")); value != "" &&
			(!cfg.Auth.RequireTokenIdentity || !EnvTruthy("KATA_AUTOSTART")) {
			cfg.Auth.TokenFile = value
		}
	}
	if raw, ok := os.LookupEnv("KATA_AUTOSTART_IDLE_TIMEOUT"); ok {
		cfg.AutostartIdleTimeout = strings.TrimSpace(raw)
	}
	if includeAuthCredentials {
		if v := strings.TrimSpace(os.Getenv("KATA_AUTH_TOKEN")); v != "" &&
			(!cfg.Auth.RequireTokenIdentity || !EnvTruthy("KATA_AUTOSTART")) {
			cfg.Auth.Token = v
			if cfg.Sources != nil {
				cfg.Sources["auth"] = "KATA_AUTH_TOKEN"
			}
		}
	}
	if EnvTruthy("KATA_TRUST_PRIVATE_NETWORK") {
		cfg.Auth.TrustPrivateNetwork = true
	}
	if EnvTruthy("KATA_ALLOW_UNAUTHENTICATED_PRIVATE_NETWORK_WRITES") {
		cfg.Auth.AllowUnauthenticatedPrivateNetworkWrites = true
	}
	if EnvTruthy("KATA_ALLOW_IDENTITY_CONNECTOR_ADMINISTRATION") {
		cfg.Auth.AllowIdentityConnectorAdministration = true
	}
	if v := strings.TrimSpace(os.Getenv("KATA_TRUSTED_ACTOR_HEADER")); v != "" {
		cfg.Auth.Proxy.TrustedActorHeader = v
	}
	if raw := os.Getenv("KATA_TRUSTED_PROXY_LISTENERS"); raw != "" {
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		cfg.Auth.Proxy.TrustedProxyListeners = out
	}
	if raw := os.Getenv("KATA_WEB_ALLOWED_HOSTS"); raw != "" {
		parts := strings.Split(raw, ",")
		cfg.Web.AllowedHosts = cfg.Web.AllowedHosts[:0]
		for _, part := range parts {
			if authority := strings.TrimSpace(part); authority != "" {
				cfg.Web.AllowedHosts = append(cfg.Web.AllowedHosts, authority)
			}
		}
	}
	applyPostgresStorageEnv(&cfg.Storage.Postgres)
	applySQLiteStorageEnv(&cfg.Storage.SQLite)
}

func applyPostgresStorageEnv(cfg *PostgresStorageConfig) {
	if v := strings.TrimSpace(os.Getenv("KATA_POSTGRES_SCHEMA")); v != "" {
		cfg.Schema = v
	}
	if v := strings.TrimSpace(os.Getenv("KATA_POSTGRES_SCHEMA_MODE")); v != "" {
		cfg.Mode = v
	}
	if v := os.Getenv("KATA_POSTGRES_SCHEMA_OWNER"); v != "" {
		cfg.SchemaOwner = v
	}
	if EnvTruthy("KATA_POSTGRES_ALLOW_INSECURE") {
		cfg.AllowInsecure = true
	}
}

// EnvTruthy reports whether an environment variable is set to a recognized
// true value for kata config overlays.
func EnvTruthy(name string) bool {
	v := strings.TrimSpace(os.Getenv(name))
	return v == "1" || strings.EqualFold(v, "true")
}
