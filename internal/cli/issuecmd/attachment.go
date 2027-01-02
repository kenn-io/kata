package issuecmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kata/internal/textsafe"
)

// NewAttachmentCmd adds setup, which prepares the daemon that stores the files.
func NewAttachmentCmd(setup *cobra.Command) *cobra.Command {
	root := &cobra.Command{Use: "attachments", Short: "attach and download issue files"}
	for _, action := range []string{"add", "ls", "get", "rm"} {
		var output string
		var force bool
		var reuseExisting bool
		cmd := &cobra.Command{Use: action + " <issue> <attachment>", Short: action + " issue attachments", Args: cobra.ExactArgs(2)}
		if action == "add" {
			cmd.Use = "add <issue> <file>..."
			cmd.Args = cobra.MinimumNArgs(2)
			cmd.Flags().BoolVar(&reuseExisting, "reuse-existing", false, "reuse an existing reference to the uploaded version")
		}
		if action == "ls" {
			cmd.Use = "ls <issue>"
			cmd.Args = cobra.ExactArgs(1)
		}
		if action == "get" {
			cmd.Flags().StringVarP(&output, "output", "o", "", "destination (defaults to attachment name)")
			cmd.Flags().BoolVar(&force, "force", false, "replace the destination")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			ctx, base, pid, ref, err := cli.ResolveIssueRefForCommandWithOptions(cmd, args[0], false, action == "add" || action == "rm")
			if err != nil {
				return err
			}
			hc, err := cli.LongRunningClientFor(ctx, base)
			if err != nil {
				return err
			}
			if action == "add" {
				if reuseExisting {
					if err := cli.RequireDaemonAPIVersion(ctx, hc, base, cli.APIVersionDocbankAttachmentReuse, "Docbank attachment reuse"); err != nil {
						return err
					}
				}
				return addAttachmentsCLI(ctx, cmd, hc, base, pid, ref.RefForAPI, args[1:], reuseExisting)
			}
			issue, _, err := fetchMetaIssue(ctx, hc, base, pid, ref.RefForAPI)
			if err != nil {
				return err
			}
			entries := map[string]metadata.Attachment{}
			var ids []string
			for key, raw := range issue.Metadata {
				if id, ok := strings.CutPrefix(key, metadata.AttachmentPrefix); ok {
					ids = append(ids, id)
					if e, valid := metadata.Valid(raw); valid {
						entries[id] = e
					}
				}
			}
			if action == "ls" {
				return printAttachmentsCLI(cmd, entries)
			}
			id, err := resolveAttachmentSuffix(ids, args[1])
			if err != nil {
				return err
			}
			if action == "rm" {
				return runMetaPatch(cmd, args[0], metadata.AttachmentPrefix+id, jsontext.Value("null"), "", "unset")
			}
			e, valid := entries[id]
			if !valid {
				return cli.ExternalCLIValidation("attachment_invalid")
			}
			if output == "" {
				if output, err = attachmentFileName(e.Name); err != nil {
					return err
				}
			}
			endpoint := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/attachments/%s/content", base, pid, url.PathEscape(ref.RefForAPI), url.PathEscape(id))
			if err := downloadAttachmentCLI(ctx, hc, endpoint, e, output, force); err != nil {
				return err
			}
			switch cli.CurrentOutputMode() {
			case cli.OutputJSON:
				return cli.EmitJSON(cmd.OutOrStdout(), map[string]any{"attachment_id": id, "path": output, "size": e.Size, "downloaded": true})
			case cli.OutputAgent:
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "OK docbank-attachments-get attachment_id=%s path=%s size=%d\n", cli.AgentValue(id), cli.AgentValue(output), e.Size)
			}
			return err
		}
		root.AddCommand(cmd)
	}
	root.AddCommand(newAttachmentLinkCmd())
	parent := &cobra.Command{Use: "docbank", Short: "work with Docbank files"}
	parent.AddCommand(root, setup)
	return parent
}
func resolveAttachmentSuffix(ids []string, suffix string) (string, error) {
	suffix = strings.ToUpper(strings.TrimSpace(suffix))
	if suffix == "" {
		return "", cli.ExternalCLIValidation("attachment id is empty")
	}
	for _, id := range ids {
		if strings.ToUpper(id) == suffix {
			return id, nil
		}
	}
	match := ""
	for _, id := range ids {
		if strings.HasSuffix(strings.ToUpper(id), suffix) {
			if match != "" {
				return "", &cli.Error{Message: "ambiguous attachment suffix", Kind: cli.KindConflict, ExitCode: cli.ExitConflict}
			}
			match = id
		}
	}
	if match == "" {
		return "", &cli.Error{Message: "attachment not found", Kind: cli.KindNotFound, ExitCode: cli.ExitNotFound}
	}
	return match, nil
}
func printAttachmentsCLI(cmd *cobra.Command, entries map[string]metadata.Attachment) error {
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(cmd.OutOrStdout(), map[string]any{"attachments": entries})
	}
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if cli.CurrentOutputMode() == cli.OutputAgent {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK docbank-attachments-ls count=%d\n", len(ids)); err != nil {
			return err
		}
	}
	for _, id := range ids {
		e := entries[id]
		var err error
		if cli.CurrentOutputMode() == cli.OutputAgent {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "- id=%s name=%s media_type=%s size=%d\n", cli.AgentValue(id), cli.AgentValue(e.Name), cli.AgentValue(e.MediaType), e.Size)
		} else {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %d bytes  %s\n", textsafe.Line(e.Name), textsafe.Line(e.MediaType), e.Size, id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func addAttachmentsCLI(ctx context.Context, cmd *cobra.Command, c *http.Client, base string, pid int64, ref string, files []string, reuseExisting bool) error {
	actor, _ := cli.ResolveActor(ctx, cli.Flags.As, nil)
	type outcome struct {
		File  string `json:"file"`
		ID    string `json:"attachment_id"`
		Error string `json:"error,omitempty"`
	}
	out := make([]outcome, 0, len(files))
	var failures []error
	for _, file := range files {
		id, err := uploadAttachmentCLI(ctx, c, base, pid, ref, actor, file, reuseExisting)
		result := outcome{File: file, ID: id}
		if err != nil {
			result.Error = err.Error()
			failures = append(failures, err)
		}
		out = append(out, result)
		if cli.CurrentOutputMode() == cli.OutputHuman && !cli.Flags.Quiet {
			state := id
			if err != nil {
				state = err.Error()
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s  %s\n", textsafe.Line(file), textsafe.Line(state)); err != nil {
				return err
			}
		}
	}
	switch cli.CurrentOutputMode() {
	case cli.OutputJSON:
		if err := cli.EmitJSON(cmd.OutOrStdout(), map[string]any{"results": out}); err != nil {
			return err
		}
	case cli.OutputAgent:
		if len(failures) == 0 {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "OK docbank-attachments-add count=%d\n", len(out)); err != nil {
				return err
			}
		}
		for _, result := range out {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "- file=%s attachment_id=%s error=%s\n", cli.AgentValue(result.File), cli.AgentValue(result.ID), cli.AgentValue(result.Error)); err != nil {
				return err
			}
		}
	}
	return errors.Join(failures...)
}
func uploadAttachmentCLI(ctx context.Context, c *http.Client, base string, pid int64, ref, actor, filename string, reuseExisting bool) (string, error) {
	file, err := os.Open(filename) //nolint:gosec // The operator selects the source file.
	if err != nil {
		return "", cli.ExternalCLIValidation(err.Error())
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	query := url.Values{"name": {filepath.Base(filename)}, "actor": {actor}}
	if reuseExisting {
		query.Set("reuse_existing", "true")
	}
	endpoint := fmt.Sprintf("%s/api/v1/projects/%d/issues/%s/attachments?", base, pid, url.PathEscape(ref)) + query.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, file)
	if err != nil {
		return "", err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if err := cli.ExternalCLIResponseError(resp.StatusCode, raw, nil); err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"attachment_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}
func downloadAttachmentCLI(ctx context.Context, c *http.Client, endpoint string, e metadata.Attachment, dest string, force bool) error {
	if !force {
		if _, err := os.Lstat(dest); err == nil {
			return &cli.Error{Message: "destination already exists (use --force)", Kind: cli.KindConflict, ExitCode: cli.ExitConflict}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		unexpected := fmt.Errorf("unexpected HTTP status %d downloading attachment", resp.StatusCode)
		return cli.ExternalCLIResponseError(resp.StatusCode, b, unexpected)
	}
	temp, err := os.CreateTemp(filepath.Dir(dest), ".kata-attachment-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	defer func() { _ = temp.Close() }()
	n, err := io.Copy(temp, io.LimitReader(resp.Body, e.Size+1))
	if err != nil {
		return err
	}
	if n != e.Size {
		return errors.New("attachment integrity failure")
	}
	if err = temp.Close(); err != nil {
		return err
	}
	if force {
		return atomicfile.Replace(temp.Name(), dest)
	}
	return atomicfile.PublishNoReplace(temp.Name(), dest)
}

// attachmentFileName returns the name to save an attachment under when the user
// gives none. Hidden files can configure Kata and other tools in the current
// folder, so the user has to choose those names.
func attachmentFileName(name string) (string, error) {
	if strings.HasPrefix(name, ".") || strings.Contains(name, ":") || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return "", &cli.Error{
			Message: fmt.Sprintf("the attachment is named %q, which Kata does not use as a file name by itself", name),
			Hint:    "pass -o <file> to choose where to save it", Kind: cli.KindValidation, ExitCode: cli.ExitValidation,
		}
	}
	return name, nil
}
