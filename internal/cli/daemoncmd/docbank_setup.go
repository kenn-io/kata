package daemoncmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kata/internal/docbank"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

// localDocbank finds the Docbank on this machine; tests replace it to stub starting Docbank.
var localDocbank = docbank.Local{}

// docbankSection is the [docbank] table setup appends; credentials stay in the key file.
type docbankSection struct {
	Local      bool   `toml:"local,omitempty"`
	Home       string `toml:"home,omitempty"`
	URL        string `toml:"url,omitempty"`
	APIKeyFile string `toml:"api_key_file,omitempty"`
	Folder     string `toml:"folder"`

	TrustPrivateNetwork bool `toml:"trust_private_network,omitempty"`
}

// NewDocbankSetupCmd builds the `kata attachments setup` command.
func NewDocbankSetupCmd() *cobra.Command {
	var docbankURL, keyFile, folder string
	var yes, trustPrivateNetwork bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "point the daemon at a Docbank for attachments",
		Long: "Without --url, use the Docbank on this machine, starting it when needed and following its port and key " +
			"changes. With --url and --key-file, use a Docbank that already runs elsewhere. Both forms check the key, " +
			"add [docbank] to <KATA_HOME>/config.toml and restart running daemons.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := requireCurrentHomeDaemonCommand(); err != nil {
				return err
			}
			for _, key := range []string{"KATA_DOCBANK_URL", "KATA_DOCBANK_API_KEY_FILE", "KATA_DOCBANK_FOLDER", "KATA_DOCBANK_TRUST_PRIVATE_NETWORK"} {
				if strings.TrimSpace(os.Getenv(key)) != "" {
					return fmt.Errorf("unset %s, then rerun; it would override the [docbank] section setup writes", key)
				}
			}
			local := docbankURL == ""
			switch {
			case local && keyFile != "":
				return &cli.Error{Message: "--key-file goes with --url; the Docbank on this machine supplies its own key", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			case local && trustPrivateNetwork:
				return &cli.Error{Message: "--trust-private-network goes with --url; the Docbank on this machine needs no network trust", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			case !local && keyFile == "":
				return &cli.Error{Message: "--url needs --key-file naming a private file that holds the Docbank API key", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			path, err := config.DaemonConfigPath()
			if err != nil {
				return err
			}
			if !local && keyFile != "~" && !strings.HasPrefix(keyFile, "~/") {
				if keyFile, err = filepath.Abs(keyFile); err != nil {
					return err
				}
			}
			original, originalExists, err := cli.ReadDaemonConfig(path)
			if err != nil {
				return err
			}
			have, err := config.ParseDocbankFile(original)
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
			var wantHome string
			if local {
				if wantHome, err = docbank.LocalHome(); err != nil {
					return err
				}
				// Resolve symlinks before approval and persistence so retargeting a
				// symlink later cannot silently redirect Kata to another vault.
				resolved, err := pathresolve.EvalSymlinksAllowMissing(wantHome)
				if err != nil {
					return fmt.Errorf("resolve docbank home %s: %w", wantHome, err)
				}
				wantHome = resolved
			}
			trusted := have.TrustPrivateNetwork || trustPrivateNetwork
			wantCfg := config.DocbankConfig{Local: local, Home: wantHome, URL: docbankURL, APIKeyFile: keyFile, Folder: folder, TrustPrivateNetwork: trusted}
			want, err := config.NormalizeDocbankConfig(wantCfg)
			if errors.Is(err, config.ErrDocbankPlainHTTP) && !trusted {
				wantCfg.TrustPrivateNetwork = true
				if _, retryErr := config.NormalizeDocbankConfig(wantCfg); retryErr == nil {
					return &cli.Error{Message: "--url uses plain HTTP: pass --trust-private-network for a Docbank on a trusted private network, or use HTTPS", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
				}
			}
			if err != nil {
				return &cli.Error{Message: err.Error(), Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
			}
			hasSection := have != config.DocbankConfig{}
			if hasSection {
				if have, err = config.NormalizeDocbankConfig(have); err != nil || !sameDocbankSetupConfig(have, want) {
					return fmt.Errorf("%s already has a different [docbank] section; edit or remove it, then rerun", path)
				}
			}
			vault, label := want.URL, want.URL
			var key string
			if local {
				vault = want.Home
				label = "the Docbank on this machine (" + vault + ")"
			} else if key, err = want.ResolveKey(); err != nil {
				return err
			}
			changed := !hasSection
			if changed {
				warning := "Every issue reader and metadata writer served by this daemon can read any file in the Docbank vault at " + vault
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), warning); err != nil {
					return err
				}
				if !yes {
					if err := cli.ResolveYesNo(cmd, "Configure Docbank attachments and restart running daemons? [y/N] "); err != nil {
						if cli, ok := errors.AsType[*cli.Error](err); ok && cli.Code == "confirm_mismatch" {
							cli.Message = "docbank setup cancelled"
						}
						return err
					}
				}
			}
			// Starting Docbank and contacting a remote one wait for approval, but still precede any write.
			var client *docbank.Client
			if local {
				localTarget := localDocbank
				localTarget.Home = want.Home
				if err = localTarget.Ready(ctx); err != nil {
					return fmt.Errorf("cannot use the Docbank on this machine: %w; kata's config was not changed", err)
				}
				client = docbank.NewLocalClient(localTarget)
			} else {
				client = docbank.NewClient(want.URL, func() (string, error) { return key, nil })
			}
			if err := checkDocbankKey(ctx, client, label); err != nil {
				return err
			}
			if changed {
				proposed, err := appendTOMLTable(original, "docbank", docbankSection{Local: want.Local, Home: want.Home, URL: want.URL, APIKeyFile: want.APIKeyFile, Folder: want.Folder, TrustPrivateNetwork: want.TrustPrivateNetwork})
				if err != nil {
					return fmt.Errorf("cannot add [docbank] to %s: %w", path, err)
				}
				if written, err := config.ParseDocbankFile(proposed); err != nil || written != want {
					return fmt.Errorf("cannot add [docbank] to %s: the file already sets docbank keys", path)
				}
				if err := writeDaemonConfigAndRestart(ctx, cmd.ErrOrStderr(), path, original, originalExists, proposed); err != nil {
					return err
				}
			}
			if err := verifyRunningDaemonDocbank(ctx, want, changed, cmd.ErrOrStderr()); err != nil {
				return err
			}
			return printDocbankSetup(cmd.OutOrStdout(), want, label, changed)
		},
	}
	cmd.Flags().StringVar(&docbankURL, "url", "", "use a Docbank running elsewhere; HTTPS except on loopback or, with --trust-private-network, a private network")
	cmd.Flags().StringVar(&keyFile, "key-file", "", "private file holding that Docbank's API key (with --url)")
	cmd.Flags().StringVar(&folder, "folder", "", "Docbank folder for uploads (default /kata)")
	cmd.Flags().BoolVar(&trustPrivateNetwork, "trust-private-network", false, "allow plain HTTP to a Docbank on a trusted private network (with --url)")
	cmd.Flags().BoolVar(&yes, "yes", false, "approve the configuration change and restarts")
	return cmd
}

// printDocbankSetup reports the result; target names the Docbank (the machine's Docbank for the local form, the URL otherwise).
func printDocbankSetup(w io.Writer, want config.DocbankConfig, target string, changed bool) error {
	var err error
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		return cli.EmitJSON(w, struct {
			Local   bool   `json:"local"`
			Home    string `json:"home,omitempty"`
			URL     string `json:"url,omitempty"`
			Folder  string `json:"folder"`
			KeyFile string `json:"key_file,omitempty"`
			Changed bool   `json:"changed"`
		}{want.Local, want.Home, want.URL, want.Folder, want.APIKeyFile, changed})
	case cli.OutputAgent:
		if want.Local {
			_, err = fmt.Fprintf(w, "OK docbank-setup local=true home=%s folder=%s changed=%t\n", cli.AgentValue(want.Home), cli.AgentValue(want.Folder), changed)
		} else {
			_, err = fmt.Fprintf(w, "OK docbank-setup url=%s folder=%s changed=%t\n", cli.AgentValue(want.URL), cli.AgentValue(want.Folder), changed)
		}
	case cli.OutputHuman:
		if changed {
			_, err = fmt.Fprintf(w, "Docbank attachments use %s, folder %s.\n", target, want.Folder)
		} else {
			_, err = fmt.Fprintf(w, "Docbank attachments are already set up: %s, folder %s.\n", target, want.Folder)
		}
	}
	return err
}

// verifyRunningDaemonDocbank checks that a running daemon in the current
// KATA_HOME is using the Docbank mode and local vault path that setup approved.
func verifyRunningDaemonDocbank(ctx context.Context, want config.DocbankConfig, changed bool, stderr io.Writer) error {
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	target, found, err := client.DiscoverResolvedReadOnly(ctx, ns.DataDir)
	if err != nil {
		return fmt.Errorf("could not reach the running Kata daemon to verify its Docbank vault: %w; check `kata doctor` or restart the daemon", err)
	}
	if !found {
		return nil
	}
	hc, err := client.NewHTTPClientForResolved(ctx, target, client.Opts{Timeout: 5 * time.Second})
	if err != nil {
		return fmt.Errorf("connect to the running Kata daemon to verify its Docbank vault: %w", err)
	}
	apiClient, err := kataclient.NewWithHTTPClient(target.BaseURL, hc)
	if err != nil {
		return fmt.Errorf("connect to the running Kata daemon to verify its Docbank vault: %w", err)
	}
	res, err := apiClient.HealthWithResponse(ctx)
	if err != nil {
		return fmt.Errorf("could not verify which Docbank vault the running Kata daemon uses: %w; check `kata doctor` or restart the daemon", err)
	}
	if res == nil || res.StatusCode != http.StatusOK || res.JSON200 == nil {
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		return fmt.Errorf("could not verify which Docbank vault the running Kata daemon uses (HTTP %d); check `kata doctor` or restart the daemon", status)
	}
	if res.JSON200.DocbankConfig == nil {
		return errors.New("could not verify which Docbank vault the running Kata daemon uses (health response omitted docbank_config); check `kata doctor` or restart the daemon")
	}
	cfg := res.JSON200.DocbankConfig
	rawReportedHome := ""
	if cfg.LocalHome != nil {
		rawReportedHome = *cfg.LocalHome
	}
	displayReportedHome := textsafe.Line(strings.TrimSpace(rawReportedHome))
	if want.UsesLocal() {
		switch cfg.State {
		case generated.Local:
			if strings.TrimSpace(rawReportedHome) == "" {
				return fmt.Errorf("the running Kata daemon did not report its local Docbank vault path; upgrade or restart the daemon to confirm it uses %s", want.Home)
			}
			if !sameDocbankHome(rawReportedHome, want.Home) {
				return fmt.Errorf("the running Kata daemon uses the local Docbank at %s, not %s; restart the daemon or check its environment", displayReportedHome, want.Home)
			}
			return nil
		case generated.Remote:
			return fmt.Errorf("the running Kata daemon uses a remote Docbank instead of the local Docbank at %s; check its environment or restart the daemon", want.Home)
		case generated.Unconfigured:
			if changed {
				return fmt.Errorf("the running Kata daemon did not load [docbank] after restart; check its environment or logs")
			}
			_, _ = fmt.Fprintln(stderr, "The running Kata daemon has not loaded [docbank] yet; run `kata daemon restart`.")
			return nil
		default:
			return fmt.Errorf("the running Kata daemon reported an unknown Docbank mode %q; check `kata doctor` or restart the daemon", textsafe.Line(string(cfg.State)))
		}
	}
	switch cfg.State {
	case generated.Remote:
		return nil
	case generated.Local:
		if displayReportedHome != "" {
			return fmt.Errorf("the running Kata daemon uses the local Docbank at %s instead of %s; check its environment or restart the daemon", displayReportedHome, want.URL)
		}
		return fmt.Errorf("the running Kata daemon uses a local Docbank instead of %s; check its environment or restart the daemon", want.URL)
	case generated.Unconfigured:
		if changed {
			return fmt.Errorf("the running Kata daemon did not load [docbank] after restart; check its environment or logs")
		}
		_, _ = fmt.Fprintln(stderr, "The running Kata daemon has not loaded [docbank] yet; run `kata daemon restart`.")
		return nil
	default:
		return fmt.Errorf("the running Kata daemon reported an unknown Docbank mode %q; check `kata doctor` or restart the daemon", textsafe.Line(string(cfg.State)))
	}
}

func sameDocbankSetupConfig(have, want config.DocbankConfig) bool {
	if have == want {
		return true
	}
	if have.UsesLocal() && want.UsesLocal() && have.Home != "" && want.Home != "" {
		haveHome, wantHome := have.Home, want.Home
		have.Home, want.Home = "", ""
		return have == want && sameDocbankHome(haveHome, wantHome)
	}
	return false
}

func sameDocbankHome(a, b string) bool {
	ra, errA := pathresolve.EvalSymlinksAllowMissing(a)
	rb, errB := pathresolve.EvalSymlinksAllowMissing(b)
	return errA == nil && errB == nil && filepath.Clean(ra) == filepath.Clean(rb)
}

// checkDocbankKey reads Docbank's root folder through client, which carries the key the daemon will use.
// label names the Docbank in errors.
func checkDocbankKey(ctx context.Context, client *docbank.Client, label string) error {
	_, err := client.ResolvePath(ctx, "/")
	status, ok := errors.AsType[*docbank.Error](err)
	switch {
	case err == nil:
		return nil
	case ok && (status.Status == 401 || status.Status == 403):
		return fmt.Errorf("%s rejected the API key (HTTP %d); kata's config was not changed", label, status.Status)
	case ok && status.Status != 0:
		return fmt.Errorf("%s answered HTTP %d to a read of its root folder; kata's config was not changed", label, status.Status)
	default:
		return fmt.Errorf("cannot reach %s; kata's config was not changed", label)
	}
}

// appendTOMLTable keeps every existing byte and adds the table after them.
func appendTOMLTable(original []byte, name string, table any) ([]byte, error) {
	var encoded bytes.Buffer
	enc := toml.NewEncoder(&encoded)
	enc.Indent = ""
	if err := enc.Encode(map[string]any{name: table}); err != nil {
		return nil, err
	}
	proposed := bytes.Clone(original)
	if len(proposed) > 0 {
		if proposed[len(proposed)-1] != '\n' {
			proposed = append(proposed, '\n')
		}
		proposed = append(proposed, '\n')
	}
	return append(proposed, encoded.Bytes()...), nil
}
