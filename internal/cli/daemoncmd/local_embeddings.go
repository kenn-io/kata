package daemoncmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pelletier/go-toml/v2/unstable"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/daemon/httpd"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/storeopen"
	"go.kenn.io/kata/internal/embedding"
	kataclient "go.kenn.io/kata/pkg/client"
)

var localEmbeddingsEndpoint = embedlocal.Endpoint
var localEmbeddingsInstall = embedlocal.Install
var localEmbeddingsInspect = embedlocal.Inspect
var utf8BOM = []byte{0xef, 0xbb, 0xbf}

func resolveLocalEmbeddings(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error)) (string, error) {
	return embedding.ResolveLocal(ctx, model, localEmbeddingsEndpoint, localEmbeddingsInstall, confirm)
}

func installLocalEmbeddings(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error), progress func(int64, int64)) (embedlocal.Installation, error) {
	return embedding.InstallLocal(ctx, model, localEmbeddingsInstall, confirm, progress)
}

func daemonLocalEmbeddingsCmd() *cobra.Command {
	var yes bool
	var server, model string
	var dimension int
	cmd := &cobra.Command{Use: "local-embeddings", Short: "enable search by meaning with a local server", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if err := requireCurrentHomeDaemonCommand(); err != nil {
			return err
		}
		confirm := func(context.Context, int64) (bool, error) {
			if !yes {
				prompt := "Enable built-in embeddings? [y/N] "
				if cmd.Flags().Changed("server") {
					prompt = fmt.Sprintf("Switch search by meaning to %s at %s? [y/N] ", model, server)
				}
				if err := cli.ResolveYesNo(cmd, prompt); err != nil {
					if cli, ok := errors.AsType[*cli.Error](err); ok && cli.Code == "confirm_mismatch" {
						cli.Message = "local embeddings setup cancelled"
					}
					return false, err
				}
			}
			return true, nil
		}
		dsn, err := config.KataDSN(cmd.Context())
		if err != nil {
			return err
		}
		var named *embedlocal.Server
		if cmd.Flags().Changed("server") {
			named = &embedlocal.Server{URL: server, Model: model, Dimensions: dimension}
		}
		run := localEmbeddingsRun{
			server:  named,
			dsn:     dsn,
			confirm: confirm,
			notice:  func(message string) error { _, err := fmt.Fprintln(cmd.ErrOrStderr(), message); return err },
			restart: func(ctx context.Context, apply func() error) error {
				ns, err := daemonruntime.NewNamespace()
				if err != nil {
					return err
				}
				running, release, err := lockLiveDaemons(ctx, ns, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				defer release()
				if err := requireRestartable(running); err != nil {
					return err
				}
				if err := apply(); err != nil {
					return err
				}
				_, _, err = restartRunningDaemons(ctx, ns, running, nil)
				return err
			},
		}
		var index string
		if named == nil && config.BuiltInAvailable() && strings.TrimSpace(os.Getenv("KATA_SEARCH_EMBEDDINGS_BASE_URL")) == "" {
			index, err = enableRunningSearch(cmd.Context(), run)
		}
		if err == nil && index == "" {
			index, err = enableLocalEmbeddings(cmd.Context(), run)
		}
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Service environment settings can override this configuration."); err != nil {
			return err
		}

		switch cli.CurrentOutputMode() {
		case cli.OutputJSON:
			return cli.EmitJSON(cmd.OutOrStdout(), struct {
				Index    string `json:"index"`
				Progress string `json:"progress"`
				Model    string `json:"model,omitempty"`
			}{index, "kata health --json", model})
		case cli.OutputAgent:
			if named != nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK index=%s progress=%s model=%s\n", index, cli.AgentValue("kata health --json"), cli.AgentValue(named.Model))
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK index=%s progress=%s\n", index, cli.AgentValue("kata health --json"))
			}
		case cli.OutputHuman:
			if named != nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Embeddings configured for %s in config.toml, index %s. Check indexing progress with kata health --json.\n", named.Model, index)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Embeddings configured in config.toml, index %s. Check indexing progress with kata health --json.\n", index)
			}
		}
		return err
	}}
	cmd.Flags().BoolVar(&yes, "yes", false, "approve switching search providers")
	cmd.Flags().StringVar(&server, "server", "", "named embedding server URL")
	cmd.Flags().StringVar(&model, "model", "", "embedding model name")
	cmd.Flags().IntVar(&dimension, "dimension", 0, "embedding vector dimensions")
	cmd.MarkFlagsRequiredTogether("server", "model", "dimension")
	return cmd
}

// An empty index leaves offline setup, provider switches, and pending restarts to the file-based path.
func enableRunningSearch(ctx context.Context, run localEmbeddingsRun) (string, error) {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return "", err
	}
	target, found, err := client.DiscoverResolved(ctx, ns.DataDir)
	if err != nil || !found {
		return "", err
	}
	hc, err := client.NewHTTPClientForResolved(ctx, target, client.Opts{})
	if err != nil {
		return "", err
	}
	apiClient, err := kataclient.NewWithHTTPClient(target.BaseURL, hc)
	if err != nil {
		return "", err
	}
	waiting := false
	index := "new"
	for {
		res, err := apiClient.GetLocalEmbeddingsWithResponse(ctx)
		if err != nil {
			return "", err
		}
		status := res.JSON200
		if status == nil {
			return "", fmt.Errorf("read local search status: HTTP %d: %s", res.StatusCode, res.Body)
		}
		if !waiting && (status.Job == nil || status.Job.State == "failed") {
			if status.Provider != "none" {
				return "", nil
			}
			index, err = run.runningSearchIndex(ctx, status.DownloadBytes)
			if err != nil || index == "" {
				return "", err
			}
			started, err := apiClient.TurnOnLocalEmbeddingsWithResponse(ctx)
			if code := kataclient.StatusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			status = started.JSON202
		}
		if status.Job == nil {
			return index, nil
		}
		switch status.Job.State {
		case "failed":
			if status.Job.ErrorData != nil {
				return "", errors.New(*status.Job.ErrorData)
			}
			return "", errors.New("search setup failed")
		case "restart":
			return "", nil
		default:
			waiting = true
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
}

type localEmbeddingsRun struct {
	server   *embedlocal.Server
	dsn      string
	confirm  func(context.Context, int64) (bool, error)
	progress func(int64, int64)
	notice   func(string) error
	restart  func(context.Context, func() error) error
	// keepProvider leaves an already configured external provider in place
	// rather than switching it to the built-in server.
	keepProvider bool
	// bindings lists federation bindings; a direct spoke restores hub search.
	bindings func(context.Context) ([]db.FederationBinding, error)
}

// Read the saved choice before Turn on clears off and starts the job.
func (run localEmbeddingsRun) runningSearchIndex(ctx context.Context, downloadBytes int64) (string, error) {
	saved, err := config.ReadSearchConfig()
	if err != nil || (saved.Embeddings.Enabled() && !saved.Embeddings.UsesLocal()) {
		return "", err
	}
	if saved.Embeddings.Off {
		restore, err := localEmbeddingsRestore(ctx, saved.Embeddings, run.bindings, run.dsn)
		if err != nil {
			return "", err
		}
		if restore {
			return "kept", nil
		}
	}
	if downloadBytes > 0 {
		return "new", run.notice(fmt.Sprintf("Download about %.0f MB, shared by all Kenn apps.", float64(downloadBytes)/1_000_000))
	}
	return "new", nil
}

// localEmbeddingsRestore reports whether turning search on again restores a
// saved, environment, or shared provider, or a direct spoke's hub search,
// instead of installing the built-in model.
func localEmbeddingsRestore(ctx context.Context, saved config.EmbeddingsConfig, bindings func(context.Context) ([]db.FederationBinding, error), dsn string) (bool, error) {
	if saved.HasProvider() || strings.TrimSpace(os.Getenv("KATA_SEARCH_EMBEDDINGS_BASE_URL")) != "" {
		return true, nil
	}
	if spoke, err := hasDirectSpoke(ctx, bindings); err != nil || spoke {
		return spoke, err
	}
	shared, err := ApplySharedEmbeddingChoice(ctx, config.EmbeddingsConfig{}, dsn)
	return shared.Enabled(), err
}

func hasDirectSpoke(ctx context.Context, list func(context.Context) ([]db.FederationBinding, error)) (bool, error) {
	if list == nil {
		return false, nil
	}
	bindings, err := list(ctx)
	if err != nil {
		return false, err
	}
	for _, binding := range bindings {
		if binding.IsDirectSpoke() {
			return true, nil
		}
	}
	return false, nil
}

type searchConfigError struct{ error }

func (e searchConfigError) Unwrap() error { return e.error }

var errSearchProviderOverride = errors.New("unset KATA_SEARCH_EMBEDDINGS_BASE_URL, then rerun to enable built-in embeddings")
var errDanglingConfigLink = errors.New("is a symlink to a missing file; create its target or remove the link, then rerun")

func enableLocalEmbeddings(ctx context.Context, run localEmbeddingsRun) (string, error) {
	path, err := config.DaemonConfigPath()
	if err != nil {
		return "", err
	}
	data, exists, err := readLocalEmbeddingsConfig(path)
	if err != nil {
		return "", err
	}
	saved, err := config.ParseSearchFile(bytes.TrimPrefix(data, utf8BOM))
	if err != nil {
		return "", err
	}
	if run.server != nil {
		return switchNamedEmbeddings(ctx, run, path, data, exists)
	}
	if saved.Embeddings.Off {
		restore, err := localEmbeddingsRestore(ctx, saved.Embeddings, run.bindings, run.dsn)
		if err != nil {
			return "", err
		}
		if restore {
			return restoreEmbeddings(ctx, run, path, data, exists)
		}
	}
	if strings.TrimSpace(os.Getenv("KATA_SEARCH_EMBEDDINGS_BASE_URL")) != "" {
		return "", errSearchProviderOverride
	}
	current, err := config.ReadSearchConfig()
	if err != nil {
		return "", searchConfigError{fmt.Errorf("read search configuration, including KATA_SEARCH_EMBEDDINGS_* environment overrides: %w", err)}
	}
	if run.keepProvider && current.Embeddings.Enabled() && !current.Embeddings.UsesLocal() {
		// A provider saved since the caller last looked takes effect on restart.
		if err := run.restart(ctx, func() error { return nil }); err != nil {
			return "", err
		}
		return "kept", nil
	}
	prepared, err := prepareLocalEmbeddingsConfig(ctx, current.Embeddings)
	if err != nil {
		return "", err
	}
	path, original, originalExists := prepared.path, prepared.original, prepared.originalExists
	proposed, next, index := prepared.proposed, prepared.next, prepared.index
	if err := noticeEmbeddingsIndex(run, index); err != nil {
		return "", err
	}
	switchProvider := current.Embeddings.Enabled() && !current.Embeddings.UsesLocal()
	confirmed := false
	confirm := func(ctx context.Context, size int64) (bool, error) {
		if size > 0 {
			if err := run.notice(fmt.Sprintf("Download about %.0f MB, shared by all Kenn apps.", float64(size)/1_000_000)); err != nil {
				return false, err
			}
		}
		if !switchProvider {
			return true, nil
		}
		yes, err := run.confirm(ctx, size)
		confirmed = yes && err == nil
		return yes, err
	}
	if next.Embeddings.UsesLocal() {
		installed, err := installLocalEmbeddings(ctx, next.Embeddings.Model, confirm, run.progress)
		if err != nil {
			return "", err
		}
		if switchProvider && !confirmed {
			if _, err := confirm(ctx, 0); err != nil {
				return "", err
			}
		}
		if _, err := localEmbeddingsEndpoint(ctx, embedlocal.Options{SkipOllama: true, Executable: installed.Executable}); err != nil {
			return "", err
		}
	}
	if err := applyLocalEmbeddingsConfig(ctx, run, path, original, originalExists, proposed); err != nil {
		return "", err
	}
	if next.Embeddings.UsesLocal() {
		if err := embedlocal.RecordChoice(); err != nil {
			slog.Warn("could not confirm that the shared search by meaning choice was saved", "err", err)
		}
	}
	return index, nil
}

func noticeEmbeddingsIndex(run localEmbeddingsRun, index string) error {
	if index == "new" {
		return nil
	}
	if err := run.notice(fmt.Sprintf("Search index will be %s.", index)); err != nil {
		return err
	}
	if index == "rebuilt" {
		return run.notice("Daemons sharing embeddings need the same model and settings before reusing them.")
	}
	return nil
}

func switchNamedEmbeddings(ctx context.Context, run localEmbeddingsRun, path string, data []byte, exists bool) (string, error) {
	for _, key := range config.SearchEmbeddingsEnvNames {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return "", fmt.Errorf("unset %s, then rerun to switch embedding servers", key)
		}
	}
	current, err := config.ReadSearchConfig()
	if err != nil {
		return "", searchConfigError{err}
	}
	if current.Embeddings.Off {
		return "", errors.New("search embeddings are disabled; enable them before switching servers")
	}
	kept := config.EmbeddingsConfig{
		BatchSize: current.Embeddings.BatchSize, ModelContextTokens: current.Embeddings.ModelContextTokens,
		MaxBatchTokens: current.Embeddings.MaxBatchTokens, TimeoutSeconds: current.Embeddings.TimeoutSeconds,
		TrustPrivateNetwork: current.Embeddings.TrustPrivateNetwork,
	}
	resolved, err := ApplySharedEmbeddingChoice(ctx, kept, run.dsn)
	if err != nil {
		return "", err
	}
	if resolved.API != embedconfig.APIKit {
		return "", errors.New("no shared embedding server is recorded for Kata on this database")
	}
	endpoint, err := embedconfig.CanonicalEndpoint(run.server.URL, false)
	if err != nil {
		return "", fmt.Errorf("invalid requested embedding server: %w", err)
	}
	if endpoint != resolved.BaseURL || run.server.Model != resolved.Model || run.server.Dimensions != resolved.Dims {
		return "", errors.New("requested server, model, or dimension does not match the shared embedding server recorded for Kata")
	}
	active, err := ApplySharedEmbeddingChoice(ctx, current.Embeddings, run.dsn)
	if err != nil {
		return "", err
	}
	proposed, err := namedServerConfig(data)
	if err != nil {
		return "", err
	}
	index, err := localEmbeddingsIndex(active, resolved)
	if err != nil {
		return "", err
	}
	client, err := embedding.New(embedding.ClientConfig(resolved))
	if err != nil {
		return "", fmt.Errorf("configure shared embedding server: %w", err)
	}
	_, err = client.Embed(ctx, []string{"probe"})
	if err != nil {
		return "", fmt.Errorf("probe shared embedding server: %w", err)
	}
	if err := noticeEmbeddingsIndex(run, index); err != nil {
		return "", err
	}
	confirmed, err := run.confirm(ctx, 0)
	if err != nil {
		return "", err
	}
	if !confirmed {
		return "", errors.New("embedding server switch cancelled")
	}
	latest, err := ApplySharedEmbeddingChoice(ctx, kept, run.dsn)
	if err != nil {
		return "", err
	}
	if latest.API != embedconfig.APIKit || latest.BaseURL != resolved.BaseURL || latest.Model != resolved.Model || latest.Dims != resolved.Dims {
		return "", errors.New("shared embedding server changed during confirmation; rerun to switch servers")
	}
	if err := applyLocalEmbeddingsConfig(ctx, run, path, data, exists, proposed); err != nil {
		return "", err
	}
	return index, nil
}

func namedServerConfig(data []byte) ([]byte, error) {
	parsed, err := parseEmbeddingsFields(data)
	if err != nil {
		return nil, err
	}
	fields := parsed.fields
	previous := maps.Clone(fields)
	for _, key := range []string{"api", "base_url", "model", "dims", "local", "api_key", "api_key_file", "api_key_env", "fingerprint_salt", "request_dimensions", "document_prefix", "document_suffix", "query_prefix", "query_suffix"} {
		delete(fields, key)
	}
	return writeEmbeddingsFields(parsed.data, parsed.document, parsed.search, fields, previous, parsed.hasBOM)
}

func restoreEmbeddings(ctx context.Context, run localEmbeddingsRun, path string, data []byte, exists bool) (string, error) {
	proposed, err := embeddingsOffConfig(data, false)
	if err != nil {
		return "", err
	}
	parsed, err := config.ParseSearchConfig(proposed)
	if err == nil {
		_, _, err = PreflightEmbeddingStartup(parsed.Embeddings, run.dsn)
	}
	if err != nil {
		return "", searchConfigError{fmt.Errorf("read search configuration, including KATA_SEARCH_EMBEDDINGS_* environment overrides: %w", err)}
	}
	if err := applyLocalEmbeddingsConfig(ctx, run, path, data, exists, proposed); err != nil {
		return "", err
	}
	return "kept", nil
}

// applyLocalEmbeddingsConfig writes proposed and puts original back if applying it fails.
func applyLocalEmbeddingsConfig(ctx context.Context, run localEmbeddingsRun, path string, original []byte, originalExists bool, proposed []byte) error {
	applied := false
	err := run.restart(ctx, func() error {
		if err := writeConfigSnapshot(path, original, originalExists, proposed); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err == nil || !applied {
		return err
	}
	restored, restoreErr := restoreConfigSnapshot(path, original, originalExists, proposed)
	if restoreErr != nil {
		return errors.Join(err, restoreErr)
	}
	if restored {
		return fmt.Errorf("%w; configuration restored", err)
	}
	return err
}

// sharedServerApp is the name a shared embedding server lists to let Kata use it.
const sharedServerApp = "kata"

// ApplySharedEmbeddingChoice derives the active provider without changing the config file.
func ApplySharedEmbeddingChoice(ctx context.Context, current config.EmbeddingsConfig, dsn string) (config.EmbeddingsConfig, error) {
	if current.Off {
		return current, nil
	}
	if current.Enabled() {
		return current, nil
	}
	backend, err := storeopen.BackendForDSN(dsn)
	if err != nil {
		return current, err
	}
	if backend != storeopen.BackendSQLite {
		return current, nil
	}
	if err := ctx.Err(); err != nil {
		return current, err
	}
	server, listed, serverErr := embedlocal.ServerFor(sharedServerApp)
	if listed {
		next := config.EmbeddingsConfig{Comments: current.Comments, API: embedconfig.APIKit, BaseURL: server.URL, Model: server.Model, Dims: server.Dimensions, BatchSize: current.BatchSize, ModelContextTokens: current.ModelContextTokens, MaxBatchTokens: current.MaxBatchTokens, TimeoutSeconds: current.TimeoutSeconds, TrustPrivateNetwork: current.TrustPrivateNetwork}
		if info, ok := embedlocal.TextInfoFor(server.Model); ok && (info.QueryPrefix != "" || info.DocumentPrefix != "") {
			next.QueryPrefix = cmp.Or(current.QueryPrefix, info.QueryPrefix)
			next.DocumentPrefix = cmp.Or(current.DocumentPrefix, info.DocumentPrefix)
		}
		if server.Model == embedlocal.Nemotron35Embed8BModel {
			info, _ := embedlocal.TextInfoFor(server.Model)
			if server.Dimensions != info.Dimensions {
				return current, fmt.Errorf("shared embedding server: %s requires %d dimensions, got %d", server.Model, info.Dimensions, server.Dimensions)
			}
			next.FingerprintSalt = current.FingerprintSalt
			next.BatchSize = cmp.Or(current.BatchSize, embedlocal.BatchItems)
			next.TimeoutSeconds = cmp.Or(current.TimeoutSeconds, int(embedlocal.RequestTimeout/time.Second))
		}
		return next, nil
	}
	chosen, err := embedlocal.ChoiceRecorded()
	if err != nil || !chosen {
		return current, errors.Join(serverErr, err)
	}
	next := current
	next.Local = true
	granite, _ := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	next.Model, next.Dims, next.BuiltInDefault = embedlocal.Granite30MModel, granite.Dimensions, true
	if localEmbeddingRecipeNeedsReset(current, current) {
		next.DocumentPrefix, next.DocumentSuffix = "", ""
		next.QueryPrefix, next.QuerySuffix = "", ""
		next.FingerprintSalt = ""
		next.RequestDimensions = false
	}
	return next, serverErr
}

func localEmbeddingRecipeNeedsReset(written, current config.EmbeddingsConfig) bool {
	return !written.LocalRecipeCompatible() || current.FingerprintSalt != "" && !current.UsesLocal()
}

type preparedLocalEmbeddingsConfig struct {
	path           string
	original       []byte
	originalExists bool
	proposed       []byte
	next           config.SearchConfig
	index          string
}

func prepareLocalEmbeddingsConfig(ctx context.Context, current config.EmbeddingsConfig) (preparedLocalEmbeddingsConfig, error) {
	var prepared preparedLocalEmbeddingsConfig
	var err error
	prepared.path, err = config.DaemonConfigPath()
	if err != nil {
		return prepared, err
	}
	prepared.original, prepared.originalExists, err = readLocalEmbeddingsConfig(prepared.path)
	if err != nil {
		return prepared, err
	}
	baseURL := ""
	if !current.Enabled() && !config.BuiltInAvailable() {
		endpoint, err := localEmbeddingsEndpoint(ctx, embedlocal.Options{})
		if err != nil && !errors.Is(err, embedlocal.ErrNotFound) {
			return prepared, err
		}
		if err == nil {
			builtIn, _ := localEmbeddingsEndpoint(ctx, embedlocal.Options{SkipOllama: true})
			if endpoint != builtIn {
				baseURL = endpoint
			}
		}
	}
	prepared.proposed, err = localEmbeddingsConfig(prepared.original, current, baseURL)
	if err != nil {
		return prepared, err
	}
	prepared.next, err = config.ParseSearchConfig(prepared.proposed)
	if err != nil {
		return prepared, searchConfigError{fmt.Errorf("cannot enable built-in embeddings; check KATA_SEARCH_EMBEDDINGS_* environment overrides: %w", err)}
	}
	prepared.index, err = localEmbeddingsIndex(current, prepared.next.Embeddings)
	return prepared, err
}

// A dangling symlink reads as absent, but writing through it would create its target.
func readLocalEmbeddingsConfig(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 G703 -- read the operator-selected KATA_HOME configuration
	if !errors.Is(err, os.ErrNotExist) {
		return data, err == nil, err
	}
	if _, err := os.Lstat(path); err == nil { // #nosec G703 -- inspect the same operator-selected configuration path
		return nil, false, fmt.Errorf("configuration %q %w", path, errDanglingConfigLink)
	}
	return []byte{}, false, nil
}

// Rewrite only the embeddings table, preserving surrounding bytes and its full-line comments.
func localEmbeddingsConfig(data []byte, current config.EmbeddingsConfig, baseURL string) ([]byte, error) {
	parsed, err := parseEmbeddingsFields(data)
	if err != nil {
		return nil, err
	}
	fields := parsed.fields
	previous := maps.Clone(fields)
	delete(fields, "off")
	delete(previous, "off")
	delete(fields, "base_url")
	delete(fields, "api")
	// Environment overrides don't persist, so the written recipe must suit the selected server.
	if localEmbeddingRecipeNeedsReset(parsed.written.Embeddings, current) {
		for _, key := range []string{"model", "dims", "document_prefix", "document_suffix", "query_prefix", "query_suffix", "fingerprint_salt", "request_dimensions"} {
			delete(fields, key)
		}
		model := embedlocal.Granite30MModel
		if baseURL != "" {
			model = embedlocal.TextModel
		}
		info, _ := embedlocal.TextInfoFor(model)
		fields["model"] = model
		fields["dims"] = info.Dimensions
	}
	fields["local"] = true
	if baseURL != "" {
		if _, ok := fields["model"]; !ok {
			fields["model"] = embedlocal.TextModel
		}
		delete(fields, "local")
		fields["base_url"] = baseURL
	}
	return writeEmbeddingsFields(parsed.data, parsed.document, parsed.search, fields, previous, parsed.hasBOM)
}

func embeddingsOffConfig(data []byte, off bool) ([]byte, error) {
	parsed, err := parseEmbeddingsFields(data)
	if err != nil {
		return nil, err
	}
	fields := parsed.fields
	previous := maps.Clone(fields)
	delete(previous, "off")
	if off {
		fields["off"] = true
	} else {
		delete(fields, "off")
	}
	return writeEmbeddingsFields(parsed.data, parsed.document, parsed.search, fields, previous, parsed.hasBOM)
}

type embeddingsFields struct {
	data                     []byte
	hasBOM                   bool
	written                  config.SearchConfig
	document, search, fields map[string]any
}

func parseEmbeddingsFields(data []byte) (embeddingsFields, error) {
	hasBOM := bytes.HasPrefix(data, utf8BOM)
	if hasBOM {
		data = data[len(utf8BOM):]
	}
	written, err := config.ParseSearchFile(data)
	if err != nil {
		return embeddingsFields{}, err
	}
	var document map[string]any
	_, _ = toml.Decode(string(data), &document)
	search, _ := document["search"].(map[string]any)
	fields, ok := search["embeddings"].(map[string]any)
	if !ok {
		fields = map[string]any{}
	}
	return embeddingsFields{data, hasBOM, written, document, search, fields}, nil
}

func writeEmbeddingsFields(data []byte, document, search, fields, previous map[string]any, hasBOM bool) ([]byte, error) {
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(fields); err != nil {
		return nil, err
	}
	for key, value := range previous {
		next, retained := fields[key]
		if key == "local" || retained && fmt.Sprint(value) == fmt.Sprint(next) {
			delete(previous, key)
		}
	}
	if len(previous) > 0 {
		var saved bytes.Buffer
		if err := toml.NewEncoder(&saved).Encode(previous); err != nil {
			return nil, err
		}
		encoded.WriteString("# " + strings.ReplaceAll(strings.TrimSuffix(saved.String(), "\n"), "\n", "\n# ") + "\n")
	}
	rootSearch := false
	rewrittenText, inserted, err := cli.RewriteTOMLKeys(data, []string{"search", "embeddings"}, encoded.Bytes(), func(path []string, node *unstable.Node) bool {
		isRoot := slices.Equal(path, []string{"search"}) && node.Value().Kind == unstable.InlineTable
		rootSearch = rootSearch || isRoot
		return isRoot || len(path) >= 2 && path[0] == "search" && path[1] == "embeddings"
	})
	if err != nil {
		return nil, err
	}
	var result bytes.Buffer
	result.Write(rewrittenText)
	if !inserted {
		if result.Len() > 0 && result.Bytes()[result.Len()-1] != '\n' {
			result.WriteByte('\n')
		}
		if rootSearch {
			other := make(map[string]any)
			for key, value := range search {
				if key != "embeddings" {
					other[key] = value
				}
			}
			if len(other) > 0 {
				if err := toml.NewEncoder(&result).Encode(map[string]any{"search": other}); err != nil {
					return nil, err
				}
			}
		}
		result.WriteString("[search.embeddings]\n")
		result.Write(encoded.Bytes())
	}
	var rewritten map[string]any
	if _, err := toml.Decode(result.String(), &rewritten); err != nil {
		return nil, fmt.Errorf("rewrite config text: %w", err)
	}
	for _, doc := range []map[string]any{document, rewritten} {
		if search, ok := doc["search"].(map[string]any); ok {
			delete(search, "embeddings")
			if len(search) == 0 {
				delete(doc, "search")
			}
		}
	}
	if !reflect.DeepEqual(document, rewritten) {
		return nil, errors.New("cannot rewrite config text without changing other settings")
	}
	if hasBOM {
		return append(bytes.Clone(utf8BOM), result.Bytes()...), nil
	}
	return result.Bytes(), nil
}

// localEmbeddingsSetup owns one setup job for the daemon's lifetime. start
// registers work with the daemon worker group using its shutdown context.
type localEmbeddingsSetup struct {
	dataDir     string // holds the daemon.log a failed restart names
	dsn         string
	embeddings  config.EmbeddingsConfig
	bindings    func(context.Context) ([]db.FederationBinding, error)
	embedder    *embedding.Client
	idle        httpd.IdleForegroundAdmission
	start       func(func(context.Context)) bool
	vectorReady func(context.Context) error
	activate    func(config.EmbeddingsConfig, *embedding.Client, string) (config.EmbeddingsConfig, *embedding.Client, error)
	restart     func() error
	mu          sync.Mutex
	job         *api.LocalEmbeddingsJob
	restarting  bool
}

type daemonSearch struct {
	httpd.SearchState
	settings config.EmbeddingsConfig
}

func (s *localEmbeddingsSetup) searchState(current *atomic.Pointer[daemonSearch]) httpd.SearchState {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := current.Load().SearchState
	state.Downloading = state.Embedder == nil && s.job != nil && s.job.State == "downloading"
	return state
}

func (s *localEmbeddingsSetup) canTurnOff(ctx context.Context, ec config.EmbeddingsConfig) (bool, error) {
	if ec.Off {
		return false, nil
	}
	if ec.Enabled() {
		return true, nil
	}
	return hasDirectSpoke(ctx, s.bindings)
}

func (s *localEmbeddingsSetup) Status(ctx context.Context) (api.LocalEmbeddingsStatus, error) {
	status := api.LocalEmbeddingsStatus{Provider: "none"}
	s.mu.Lock()
	ec, emb := s.embeddings, s.embedder
	if s.job != nil {
		job := *s.job
		status.Job = &job
	}
	status.CanRestart, status.RestartInProgress = s.restart != nil && s.job != nil && s.job.State == "restart" && !s.restarting, s.restarting
	s.mu.Unlock()
	canTurnOff, err := s.canTurnOff(ctx, ec)
	if err != nil {
		return status, err
	}
	if ec.UsesLocal() {
		status.Provider = "built_in"
		if endpoint, err := localEmbeddingsEndpoint(ctx, embedlocal.Options{SkipOllama: true}); err == nil {
			status.Endpoint = endpoint
		}
	} else if ec.Enabled() {
		status.Provider = "other"
		// Kit probes local availability; it doesn't classify configured endpoints.
		endpoint, err := url.Parse(ec.BaseURL)
		if err == nil && endpoint.Port() == "11434" && (endpoint.Hostname() == "localhost" || net.ParseIP(endpoint.Hostname()).IsLoopback()) {
			status.Provider = "ollama"
		}
		if emb != nil {
			status.Endpoint = emb.Space().Deployment.BaseURL
		}
	}
	if emb != nil {
		status.Model, status.Dimensions = emb.Space().Model.Name, emb.Dims()
	}
	// Only an unconfigured daemon depends on the shared installation files.
	if status.Provider == "none" {
		inspected, err := localEmbeddingsInspect(ctx, embedlocal.Options{Model: embedlocal.Granite30MModel, SkipOllama: config.BuiltInAvailable()})
		if err != nil {
			return status, err
		}
		status.DownloadBytes, status.OllamaAvailable = inspected.DownloadBytes, inspected.OllamaAvailable
	}
	status.CanChange = status.Provider == "none" && !canTurnOff && (status.Job == nil || status.Job.State == "failed")
	status.CanTurnOff = canTurnOff && status.Job == nil
	return status, nil
}

func (s *localEmbeddingsSetup) Restart(_ context.Context) error {
	s.mu.Lock()
	if s.restarting {
		s.mu.Unlock()
		return nil
	}
	if s.restart == nil || s.job == nil || s.job.State != "restart" {
		s.mu.Unlock()
		return httpd.ErrLocalEmbeddingsBusy
	}
	s.restarting, s.job.Error = true, ""
	s.mu.Unlock()
	if err := s.restart(); err != nil {
		slog.Warn("search restart helper failed", "err", err)
		s.mu.Lock()
		s.restarting, s.job.Error = false, webRestartFailure(s.dataDir, err)
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *localEmbeddingsSetup) restartExited(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != nil && s.restarting {
		slog.Warn("search restart helper failed", "err", err)
		s.restarting, s.job.Error = false, webRestartFailure(s.dataDir, err)
	}
}

func (s *localEmbeddingsSetup) TurnOff(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != nil {
		return httpd.ErrLocalEmbeddingsBusy
	}
	canTurnOff, err := s.canTurnOff(ctx, s.embeddings)
	if err != nil {
		return err
	}
	if !canTurnOff {
		return httpd.ErrLocalEmbeddingsOff
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return err
	}
	original, exists, err := readLocalEmbeddingsConfig(path)
	if err != nil {
		return err
	}
	proposed, err := embeddingsOffConfig(original, true)
	if err != nil {
		return err
	}
	if err := writeConfigSnapshot(path, original, exists, proposed); err != nil {
		return err
	}
	s.job = &api.LocalEmbeddingsJob{State: "restart", TurningOff: true}
	return nil
}

func (s *localEmbeddingsSetup) TurnOn(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job != nil && s.job.State != "failed" {
		return httpd.ErrLocalEmbeddingsBusy
	}
	if s.embeddings.Enabled() {
		return daemon.ErrLocalEmbeddingsConfigured
	}
	var release func()
	if s.idle != nil {
		lease, ok := s.idle.TryForeground()
		if !ok {
			return errors.New("daemon is shutting down")
		}
		release = lease.Release
	}
	s.job = &api.LocalEmbeddingsJob{State: "downloading"}
	if !s.start(func(ctx context.Context) {
		if release != nil {
			defer release()
		}
		databaseFailed, err := s.checkVector(ctx)
		if err == nil {
			_, err = enableLocalEmbeddings(ctx, localEmbeddingsRun{
				dsn:          s.dsn,
				confirm:      func(context.Context, int64) (bool, error) { return true, nil },
				notice:       func(string) error { return nil },
				keepProvider: true,
				bindings:     s.bindings,
				progress: func(downloaded, total int64) {
					s.mu.Lock()
					s.job.Downloaded, s.job.Total = downloaded, total
					s.mu.Unlock()
				},
				restart: func(_ context.Context, apply func() error) error {
					if err := apply(); err != nil {
						return err
					}
					cfg, err := config.ReadSearchConfig()
					if err != nil {
						return err
					}
					ec, err := ApplySharedEmbeddingChoice(ctx, cfg.Embeddings, s.dsn)
					if err != nil {
						return err
					}
					emb, path, err := PreflightEmbeddingStartup(ec, s.dsn)
					if err != nil {
						return err
					}
					ec, emb, err = s.activate(ec, emb, path)
					if err != nil {
						return err
					}
					s.mu.Lock()
					s.embeddings, s.embedder, s.job = ec, emb, nil
					s.mu.Unlock()
					return nil
				},
			})
		}
		if err != nil {
			slog.Warn("search setup failed", "err", err)
			s.mu.Lock()
			s.job.State, s.job.Error = "failed", localEmbeddingsFailureMessage(err, databaseFailed)
			s.mu.Unlock()
		}
	}) {
		if release != nil {
			release()
		}
		s.job = nil
		return errors.New("daemon is shutting down")
	}
	return nil
}

// checkVector verifies the local pgvector install. Restoring hub-only search on
// a direct spoke skips it, since that daemon keeps no local vectors. databaseFailed
// marks a pgvector failure.
func (s *localEmbeddingsSetup) checkVector(ctx context.Context) (databaseFailed bool, err error) {
	if s.vectorReady == nil {
		return false, nil
	}
	if s.embeddings.Off {
		if !s.embeddings.HasProvider() && strings.TrimSpace(os.Getenv("KATA_SEARCH_EMBEDDINGS_BASE_URL")) == "" {
			spoke, err := hasDirectSpoke(ctx, s.bindings)
			if err != nil || spoke {
				return false, err
			}
		}
	}
	err = s.vectorReady(ctx)
	return err != nil, err
}

func localEmbeddingsFailureMessage(err error, databaseFailed bool) string {
	if databaseFailed {
		if dbErr, ok := errors.AsType[*pgconn.PgError](err); ok && dbErr.Code == "42501" {
			return "Couldn't prepare the database for search. Check database permissions."
		}
		return "Couldn't prepare the database for search. Check database access and pgvector."
	}
	failure := "Search setup stopped. Check the server logs for details."
	if embedding.DiskFull(err) {
		failure = "Not enough disk space to turn on search. Free space, then try again."
	} else if errors.Is(err, errSearchProviderOverride) {
		failure = "An administrator must unset KATA_SEARCH_EMBEDDINGS_BASE_URL before turning on built-in search."
	} else if errors.Is(err, errDanglingConfigLink) {
		failure = "The config.toml link points to a missing file. Create its target or remove the link, then try again."
	} else if _, ok := errors.AsType[searchConfigError](err); ok {
		failure = "Couldn't turn on search by meaning because the search settings are invalid. An administrator must fix them first."
	} else if connErr, ok := errors.AsType[*net.OpError](err); ok && connErr.Op == "dial" {
		failure = "Couldn't download search files. Check the server's network connection, then try again."
	} else if _, ok := errors.AsType[configWriteError](err); ok {
		failure = "Couldn't save search settings. Check the configuration directory, then try again."
		if errors.Is(err, os.ErrPermission) {
			failure = "Couldn't save search settings. Check the configuration directory permissions, then try again."
		}
	} else if errors.Is(err, os.ErrPermission) {
		failure = "The server couldn't access a file or directory. Check its permissions."
	}
	return failure
}

func localEmbeddingsIndex(current, next config.EmbeddingsConfig) (string, error) {
	before, _, err := PreflightEmbeddingStartup(current, "")
	if err != nil {
		return "", err
	}
	after, _, err := PreflightEmbeddingStartup(next, "")
	if err != nil {
		return "", err
	}
	if before == nil || after == nil {
		return "new", nil
	}
	oldRecipe, err := before.ArtifactIdentity("", "", "")
	if err != nil {
		return "", err
	}
	newRecipe, err := after.ArtifactIdentity("", "", "")
	if err != nil {
		return "", err
	}
	if before.Generation().Fingerprint() == after.Generation().Fingerprint() && oldRecipe == newRecipe {
		return "kept", nil
	}
	return "rebuilt", nil
}

// sharedNomicFallback keeps receivers compatible with a root that has not moved yet.
func sharedNomicFallback(ctx context.Context, store db.Storage, current config.EmbeddingsConfig, dsn string) (config.EmbeddingsConfig, *embedding.Client, string, bool, error) {
	if !current.BuiltInDefault {
		return current, nil, "", false, nil
	}
	var client *embedding.Client
	var path string
	nomic := current
	projects, err := store.ListProjects(ctx)
	if err != nil {
		return current, nil, "", false, err
	}
	for _, project := range projects {
		pin, pinErr := store.RootAuthority(ctx, project.UID)
		if pinErr != nil && !errors.Is(pinErr, db.ErrNotFound) {
			return current, nil, "", false, pinErr
		}
		producer, err := db.ProjectEmbeddingProducerFromMetadata(project.Metadata)
		if err != nil {
			slog.Warn("could not read project embedding producer", "project_uid", project.UID, "err", err)
			continue
		}
		localRoot := pin.AuthorityUID == store.InstanceUID()
		if errors.Is(pinErr, db.ErrNotFound) {
			binding, bindingErr := store.FederationBindingByProject(ctx, project.ID)
			if bindingErr != nil && !errors.Is(bindingErr, db.ErrNotFound) {
				return current, nil, "", false, bindingErr
			}
			localRoot = errors.Is(bindingErr, db.ErrNotFound) || binding.Role != db.FederationRoleSpoke
		}
		if localRoot && (producer == nil || producer.ProducerInstanceUID == store.InstanceUID()) {
			return current, nil, "", false, nil
		}
		if client != nil || producer == nil || producer.Recipe.Model == "" {
			continue
		}
		info, ok := embedlocal.TextInfoFor(producer.Recipe.Model)
		if !ok || info.Name != embedlocal.TextModel {
			continue
		}
		nomic.Model, nomic.Dims = producer.Recipe.Model, info.Dimensions
		client, path, err = matchingNomicClient(nomic, dsn, producer.Recipe)
		if err != nil {
			return current, nil, "", false, err
		}
	}
	if client != nil {
		return nomic, client, path, true, nil
	}
	return current, nil, "", false, nil
}

func matchingNomicClient(nomic config.EmbeddingsConfig, dsn string, pinned embedding.ArtifactIdentity) (*embedding.Client, string, error) {
	client, path, err := PreflightEmbeddingStartup(nomic, dsn)
	if err != nil || client == nil {
		return nil, "", err
	}
	recipe, err := client.ArtifactIdentity("", "", "")
	if err != nil || recipe != pinned {
		return nil, "", err
	}
	return client, path, nil
}
