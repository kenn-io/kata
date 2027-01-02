package daemoncmd

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/configedit"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/client"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/textsafe"
)

func daemonRemoteCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "remote", Short: "manage named remote daemons in this home's config.toml"}
	cmd.AddCommand(
		&cobra.Command{Use: "configure", Short: "add or replace a remote from version 1 JSON on stdin", Args: cobra.NoArgs, RunE: editRemote,
			Example: `  echo '{"version":1,"name":"team","url":"https://kata.example.test","activate":true}' | kata daemon remote configure`},
		&cobra.Command{Use: "list", Short: "list remotes without reading credentials", Args: cobra.NoArgs, RunE: listRemotes},
		&cobra.Command{Use: "select <name>", Short: "make a named remote the default daemon", Args: cobra.ExactArgs(1), RunE: editRemote},
		&cobra.Command{Use: "remove <name>", Short: "remove a named remote from this home", Args: cobra.ExactArgs(1), RunE: editRemote},
	)
	return cmd
}

func remoteUsage(message string) error {
	return &cli.Error{Kind: cli.KindUsage, ExitCode: cli.ExitUsage, Message: message}
}

type remoteChange struct {
	name     string
	entry    map[string]any
	activate bool
}

func readRemote(in io.Reader) (remoteChange, error) {
	const limit = 16 << 10
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil {
		return remoteChange{}, err
	}
	if len(data) > limit {
		return remoteChange{}, remoteUsage("daemon configuration exceeds 16 KiB")
	}
	var doc struct {
		Version int            `json:"version"`
		Fields  map[string]any `json:",embed"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.Version != 1 {
		return remoteChange{}, remoteUsage("expected one version 1 JSON object on stdin")
	}
	row := doc.Fields
	var change remoteChange
	if v, ok := row["activate"]; ok {
		if change.activate, ok = v.(bool); !ok {
			return change, remoteUsage("activate must be a boolean")
		}
		delete(row, "activate")
	}
	var allowInsecure bool
	for key, value := range row {
		switch key {
		case "allow_insecure":
			var ok bool
			if allowInsecure, ok = value.(bool); !ok {
				return change, remoteUsage("allow_insecure must be a boolean")
			}
		case "credential_provider":
			args, ok := value.([]any)
			if !ok || len(args) == 0 {
				return change, remoteUsage("credential_provider requires an executable and optional arguments")
			}
			for _, arg := range args {
				if _, ok := arg.(string); !ok {
					return change, remoteUsage("credential_provider must be an array of strings")
				}
			}
		case "name", "url", "token", "token_file", "token_env", "certificate":
			s, ok := value.(string)
			if !ok || strings.TrimSpace(s) == "" || key != "certificate" && strings.ContainsFunc(s, unicode.IsControl) {
				return change, remoteUsage(key + " must be a nonempty string")
			}
			if key != "certificate" {
				row[key] = strings.TrimSpace(s)
			}
		default:
			return change, remoteUsage("unknown field in remote daemon configuration")
		}
	}
	change.name, _ = row["name"].(string)
	if change.name == "" {
		return change, remoteUsage("name is required")
	}
	raw, _ := row["url"].(string)
	if _, unix, err := client.UnixSocketPath(raw); unix {
		if err != nil {
			return change, remoteUsage("url must name an absolute Unix socket")
		}
	} else {
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") ||
			(u.Path != "" && u.Path != "/") || u.RawPath != "" || strings.ContainsAny(raw, "?#") {
			return change, remoteUsage("url must be an HTTP(S) origin without user info, path, query or fragment")
		}
		origin, err := client.NormalizeRemoteURL(raw, allowInsecure)
		if err != nil {
			return change, remoteUsage("invalid remote daemon url: " + err.Error())
		}
		row["url"] = origin
	}
	if token, ok := row["token"].(string); ok && strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return change, remoteUsage("token must use printable ASCII without spaces")
	}
	if path, ok := row["token_file"].(string); ok && !filepath.IsAbs(path) && !strings.HasPrefix(path, "~/") {
		return change, remoteUsage("token_file requires an absolute or ~/ path")
	}
	if env, ok := row["token_env"].(string); ok && strings.Contains(env, "=") {
		return change, remoteUsage("invalid token_env name")
	}
	change.entry = row
	return change, nil
}

func (change remoteChange) apply(doc map[string]any) error {
	rows, ok := doc["daemon"].([]map[string]any)
	if !ok && doc["daemon"] != nil {
		if list, ok := doc["daemon"].([]any); !ok || len(list) != 0 {
			return remoteUsage("expected a daemon array in config.toml")
		}
	}
	i := slices.IndexFunc(rows, func(row map[string]any) bool {
		name, _ := row["name"].(string)
		return strings.TrimSpace(name) == change.name
	})
	if i >= 0 && rows[i]["local"] == true {
		return remoteUsage("name belongs to a local daemon")
	}
	switch {
	case change.entry != nil:
		if i < 0 {
			rows = append(rows, change.entry)
		} else {
			rows[i] = change.entry
		}
		doc["daemon"] = rows
	case i < 0:
		return remoteUsage("no remote daemon with that name")
	case !change.activate:
		doc["daemon"] = slices.Delete(rows, i, i+1)
		if active, _ := doc["active_daemon"].(string); strings.TrimSpace(active) == change.name {
			delete(doc, "active_daemon")
		}
	}
	if change.activate {
		doc["active_daemon"] = change.name
	}
	return nil
}

func editRemote(cmd *cobra.Command, args []string) error {
	if err := requireCurrentHomeDaemonCommand(); err != nil {
		return err
	}
	var change remoteChange
	if cmd.Name() == "configure" {
		var err error
		change, err = readRemote(cmd.InOrStdin())
		if err != nil {
			return err
		}
	} else {
		change.name = strings.TrimSpace(args[0])
		change.activate = cmd.Name() == "select"
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return err
	}
	original, existed, err := cli.ReadDaemonConfig(path)
	if err != nil {
		return err
	}
	if _, err := config.ParseDaemonCatalog(path, original); err != nil {
		return remoteUsage(err.Error())
	}
	proposed, err := configedit.Edit(original, configedit.Rules{RowKeys: map[string][]string{"daemon": {"name"}}}, change.apply)
	if err != nil {
		return err
	}
	cfg, err := config.ParseDaemonCatalogEdit(path, proposed)
	if err != nil {
		return remoteUsage(fmt.Sprintf("cannot %s remote %q: %v", cmd.Name(), change.name, err))
	}
	if err := writeConfigSnapshotWithMode(path, original, existed, proposed, change.entry["token"] != nil); err != nil {
		return err
	}
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), map[string]string{"name": change.name, "active_daemon": cfg.ActiveDaemon, "action": cmd.Name()})
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK daemon remote action=%s name=%s active_daemon=%s\n", cmd.Name(), cli.AgentValue(change.name), cli.AgentValue(cfg.ActiveDaemon))
	} else {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), textsafe.Line(change.name))
	}
	return err
}

func listRemotes(cmd *cobra.Command, _ []string) error {
	if err := requireCurrentHomeDaemonCommand(); err != nil {
		return err
	}
	cfg, err := config.ReadDaemonCatalogAndAuthPolicy()
	if err != nil {
		return err
	}
	type remote struct {
		Name        string `json:"name"`
		URL         string `json:"url"`
		TokenSource string `json:"token_source"`
		Pinned      bool   `json:"pinned"`
	}
	var result struct {
		Active  string   `json:"active_daemon"`
		Daemons []remote `json:"daemons"`
	}
	result.Active = cfg.ActiveDaemon
	for _, d := range cfg.Daemons {
		if !d.Local {
			result.Daemons = append(result.Daemons, remote{d.Name, d.CredentialFreeURL(), d.TokenKind(), d.Certificate != nil})
		}
	}
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), result)
	}
	w := cmd.OutOrStdout()
	agent := cli.CurrentOutputMode() == cli.OutputAgent
	if agent {
		if _, err := fmt.Fprintf(w, "OK daemon remote count=%d active_daemon=%s\n", len(result.Daemons), cli.AgentValue(result.Active)); err != nil {
			return err
		}
	}
	for _, d := range result.Daemons {
		if agent {
			_, err = fmt.Fprintf(w, "name=%s url=%s token_source=%s pinned=%t\n", cli.AgentValue(d.Name), cli.AgentValue(d.URL), d.TokenSource, d.Pinned)
		} else {
			marker := " "
			if result.Active == d.Name {
				marker = "*"
			}
			_, err = fmt.Fprintf(w, "%s %s  %s  %s\n", marker, textsafe.Line(d.Name), textsafe.Line(d.URL), d.TokenSource)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
