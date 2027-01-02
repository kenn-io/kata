package cli

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/recurrence/recurrenceclient"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// ExternalCLITransportError returns the error for a generated client call that
// got no response.
func ExternalCLITransportError[T any](resp *T, callErr error) error {
	if resp != nil {
		return nil
	}
	if callErr != nil {
		return callErr
	}
	return &Error{
		Message: "external root request returned no response", Kind: KindInternal, ExitCode: ExitInternal,
	}
}

// ExternalCLIResponseError returns the error in a daemon response, or nil when
// the response is a success.
func ExternalCLIResponseError(status int, body []byte, callErr error) error {
	if status >= http.StatusBadRequest {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Code != "" && envelope.Error.Message != "" {
			return APIErrFromBody(status, body)
		}
		message := fmt.Sprintf("daemon request failed (HTTP %d)", status)
		if statusText := http.StatusText(status); statusText != "" {
			message = fmt.Sprintf("daemon request failed (HTTP %d %s)", status, statusText)
		}
		return &Error{
			HTTPStatus: status,
			Message:    message, Kind: KindForStatus(status), ExitCode: mapStatusToExit(status, ""),
		}
	}
	return callErr
}

// ExternalCLIValidation returns a validation error.
func ExternalCLIValidation(message string) error {
	return &Error{Message: message, Kind: KindValidation, ExitCode: ExitValidation}
}

// OptionalExternalString returns value, or "-" when it is nil or blank.
func OptionalExternalString(value *string) string {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "-"
	}
	return *value
}

// CronCLIResponse returns a cron response body, or the error in it.
func CronCLIResponse(status int, raw []byte, err error) ([]byte, error) {
	if responseErr := ExternalCLIResponseError(status, raw, err); responseErr != nil {
		return nil, responseErr
	}
	return raw, nil
}

// CallInitOpts is the parameter bag passed to callInit.
type CallInitOpts struct {
	Project         string
	Replace         bool
	Reassign        bool
	WithAgents      bool
	AgentMode       string
	WithHooks       bool
	WithCodexHooks  bool
	WithAgentHooks  []string
	AgentHooks      []string
	ContractOnly    bool
	OpenCodeAPI     string
	Actor           string
	SkipLocalWrites bool
}

// Error is a structured error that carries an exit code for main().
//
// Kind is the coarse classification used by the --json error envelope so
// scripts can branch on a stable taxonomy instead of grepping the
// human-readable message. Code is the stable per-error tag, usually supplied
// by the daemon (e.g. "issue_not_found") but occasionally added by a client
// path with command-specific recovery semantics.
// Message is the human-readable text. ExitCode is what main() exits with.
type Error struct {
	HTTPStatus int
	Hint       string
	Message    string
	Kind       ErrKind
	Code       string
	ExitCode   int
	Data       jsontext.Value
	Cause      error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) Unwrap() error { return e.Cause }

// ErrKind is the coarse classification surfaced in the --json error
// envelope. Maps roughly onto the spec §4.7 exit codes but is named
// for the kind of failure rather than the numeric exit, so JSON
// consumers can branch on a stable identifier.
type ErrKind string

// The kinds of errors in JSON output.
const (
	KindUsage             ErrKind = "usage"
	KindValidation        ErrKind = "validation"
	KindNotFound          ErrKind = "not_found"
	KindConflict          ErrKind = "conflict"
	KindConfirm           ErrKind = "confirm"
	KindDaemonUnavail     ErrKind = "daemon_unavailable"
	KindServerBusy        ErrKind = "server_busy"
	KindFederationOffline ErrKind = "federation_offline"
	KindClaimPending      ErrKind = "claim_pending"
	KindAuth              ErrKind = "auth"
	KindInternal          ErrKind = "internal"
	KindChecksFailed      ErrKind = "checks_failed"
)

// KindForExit maps an exit code to the conventional ErrKind. Used when
// a non-Error reaches main and we still want to emit a JSON
// envelope under --json.
func KindForExit(exit int) ErrKind {
	switch exit {
	case ExitUsage:
		return KindUsage
	case ExitValidation:
		return KindValidation
	case ExitNotFound:
		return KindNotFound
	case ExitConflict:
		return KindConflict
	case ExitConfirm:
		return KindConfirm
	case ExitDaemonUnavail:
		return KindDaemonUnavail
	case ExitAuth:
		return KindAuth
	}
	return KindInternal
}

// KindForStatus maps an HTTP status to the conventional ErrKind. The
// daemon-supplied error code is reserved for future per-code overrides.
func KindForStatus(status int) ErrKind {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return KindValidation
	case http.StatusUnauthorized, http.StatusForbidden:
		return KindAuth
	case http.StatusNotFound:
		return KindNotFound
	case http.StatusConflict:
		return KindConflict
	case http.StatusPreconditionFailed:
		return KindConfirm
	}
	return KindInternal
}

// LocalInit captures everything callInit needs to run the path-free
// flow: the chosen name, the discovered roots (so .kata.toml lands
// at the workspace/git root rather than the cwd), the existing
// .kata.toml binding (so we can skip a redundant write), the absolute
// start path used as a final fallback for the write location, and
// optional alias metadata so the daemon can attach an alias without
// stat'ing the client's filesystem.
type LocalInit struct {
	Choice       config.NameChoice
	Disc         config.DiscoveredPaths
	ExistingToml *config.ProjectConfig
	StartPath    string
	Alias        *config.AliasInfo
}

// LocalDerive runs the same name-selection logic the daemon uses
// in path-based init, but on the client's filesystem. Errors from
// PickInitName (conflict, no-source) are returned unwrapped so
// callInit can dispatch on them. Alias metadata is computed
// best-effort: when the workspace can't yield an alias, the daemon
// still gets name but no alias attach happens.
func LocalDerive(ctx context.Context, startPath string, opts CallInitOpts) (LocalInit, error) {
	disc, err := config.DiscoverPaths(startPath)
	if err != nil {
		return LocalInit{}, err
	}
	var tomlCfg *config.ProjectConfig
	if disc.WorkspaceRoot != "" {
		cfg, err := config.ReadProjectConfig(disc.WorkspaceRoot)
		switch {
		case err == nil:
			tomlCfg = cfg
		case errors.Is(err, config.ErrProjectConfigMissing):
			// Discovered workspace root, but file vanished between the
			// walk and the read; treat as no-toml so we fall through
			// to the next identity source.
		default:
			return LocalInit{}, err
		}
	}
	choice, err := config.PickInitName(ctx, disc, tomlCfg, opts.Project, opts.Replace)
	if err != nil {
		return LocalInit{}, err
	}
	alias, err := computeAliasInfo(ctx, disc, startPath)
	if err != nil {
		return LocalInit{}, err
	}
	return LocalInit{
		Choice:       choice,
		Disc:         disc,
		ExistingToml: tomlCfg,
		StartPath:    startPath,
		Alias:        alias,
	}, nil
}

// computeAliasInfo derives the alias metadata the daemon needs to
// attach an alias on the client's behalf. Mirrors the daemon-side
// path-based init: when the workspace has neither a git ancestor
// nor a .kata.toml ancestor, we synthesize a workspace root at the
// start path so ComputeAliasIdentity has something to anchor on
// (matching the path-based local:// fallback).
func computeAliasInfo(ctx context.Context, disc config.DiscoveredPaths, startPath string) (*config.AliasInfo, error) {
	if disc.GitRoot == "" && disc.WorkspaceRoot == "" {
		disc.WorkspaceRoot = startPath
	}
	info, err := config.ComputeAliasIdentity(ctx, disc)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// EmitHookWarnings surfaces non-fatal advisories from a hook installer (e.g. a
// pre-existing [hooks] table in .codex/config.toml) on stderr. Suppressed in
// machine-output modes, matching the other init warnings.
func EmitHookWarnings(warnings []string) {
	if CurrentOutputMode() != OutputHuman {
		return
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "kata: warning: %s\n", w)
	}
}

// PostProjects POSTs the request and returns the raw response body on
// success. Non-2xx responses are decoded into a *Error so callers
// can return them directly.
func PostProjects(ctx context.Context, baseURL string, reqBody any) ([]byte, error) {
	client, err := HTTPClientFor(ctx, baseURL)
	if err != nil {
		return nil, fmt.Errorf("client: %w", err)
	}
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	var body generated.InitProjectBody
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	response, callErr := apiClient.InitProjectWithResponse(ctx, &generated.InitProjectRequestOptions{Body: &body})
	if response == nil {
		return nil, fmt.Errorf("POST /api/v1/projects: %w", ExternalCLITransportError(response, callErr))
	}
	if response.StatusCode >= 300 {
		return nil, APIErrFromBody(response.StatusCode, response.Body)
	}
	return response.Body, nil
}

// ResolveStartPath returns the absolute path to use as the daemon's
// start_path. Relative paths are resolved against the CLI's current working
// directory so the daemon (which may have a different cwd) doesn't end up
// binding or writing .kata.toml in the wrong place.
func ResolveStartPath(workspace string) (string, error) {
	if workspace == "" {
		return os.Getwd()
	}
	return filepath.Abs(workspace)
}

// APIErrFromBody decodes a daemon ErrorEnvelope and returns a *Error with
// the appropriate exit code. Falls back to a raw-body error when the envelope
// can't be decoded so the caller still has debugging context.
func APIErrFromBody(status int, bs []byte) *Error {
	var env struct {
		Error struct {
			Hint    string         `json:"hint,omitempty"`
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Data    jsontext.Value `json:"data,omitempty"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bs, &env); err != nil {
		return &Error{
			HTTPStatus: status,
			Message:    errors.New(string(bs)).Error(),
			Code:       "",
			Kind:       KindForStatus(status),
			ExitCode:   mapStatusToExit(status, ""),
		}
	}
	kind := KindForStatus(status)
	switch env.Error.Code {
	case api.CodeServerBusy:
		kind = KindServerBusy
	case "federation_offline":
		kind = KindFederationOffline
	case api.CodeClaimPending:
		kind = KindClaimPending
	}
	return &Error{
		HTTPStatus: status,
		Hint:       env.Error.Hint,
		Message:    env.Error.Message,
		Code:       env.Error.Code,
		Kind:       kind,
		ExitCode:   mapStatusToExit(status, env.Error.Code),
		Data:       env.Error.Data,
	}
}

// mapStatusToExit maps an HTTP status and error code to a CLI exit code.
func mapStatusToExit(status int, code string) int {
	switch code {
	case api.CodeServerBusy, "federation_offline", api.CodeClaimPending:
		return ExitDaemonUnavail
	}
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return ExitValidation
	case http.StatusUnauthorized, http.StatusForbidden:
		return ExitAuth
	case http.StatusNotFound:
		return ExitNotFound
	case http.StatusConflict:
		return ExitConflict
	case http.StatusPreconditionFailed:
		return ExitConfirm
	default:
		return ExitInternal
	}
}

// ReadIfExists returns a file's content and whether it exists. A missing file
// is reported as (",", false, nil); other read errors propagate.
func ReadIfExists(path string) (string, bool, error) {
	bs, err := os.ReadFile(path) //nolint:gosec
	switch {
	case err == nil:
		return string(bs), true, nil
	case errors.Is(err, os.ErrNotExist):
		return "", false, nil
	default:
		return "", false, err
	}
}

// RecurrenceCLIError maps what the shared recurrence calls return to the
// errors the CLI prints for a daemon answer.
func RecurrenceCLIError(err error) error {
	if status, ok := errors.AsType[*recurrenceclient.StatusError](err); ok {
		return ExternalCLIResponseError(status.Status, status.Body, nil)
	}
	return err
}

// KindTimeout is the ErrKind carried by the timeout Error so the --agent
// and --json error surfaces classify a wait timeout as "timeout" rather than
// a generic internal failure.
const KindTimeout ErrKind = "timeout"

// KindCanceled marks a command that the user stopped.
const KindCanceled ErrKind = "canceled"
