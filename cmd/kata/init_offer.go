package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/config"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

const initOfferPrompt = "No Kata project here. Run kata init now? [y/N] "

// initFixes reports whether running kata init in this folder clears err.
func initFixes(err error) bool {
	ce, ok := errors.AsType[*cliError](err)
	return ok && ce.Code == "project_not_initialized" && strings.Contains(ce.Hint, "kata init") &&
		!restoreHint(ce) && !strings.Contains(ce.Message, "archived")
}

func restoreHint(err error) bool {
	ce, ok := errors.AsType[*cliError](err)
	return ok && strings.Contains(ce.Hint, "kata projects restore")
}

// personAtTerminal reports whether a person can answer a question: human
// output, not --quiet, and stdin and stdout are terminals.
func personAtTerminal(cmd *cobra.Command) bool {
	if currentOutputMode() != outputHuman || flags.Quiet {
		return false
	}
	in, ok := cmd.InOrStdin().(*os.File)
	if !ok || !isTTY(in) {
		return false
	}
	out, ok := cmd.OutOrStdout().(*os.File)
	return ok && isTTY(out)
}

// canOfferInit reports whether kata init could link start for a person at a
// terminal who named no --project.
func canOfferInit(cmd *cobra.Command, start string) bool {
	if strings.TrimSpace(flags.Project) != "" || !personAtTerminal(cmd) {
		return false
	}
	_, err := localDerive(cmd.Context(), start, callInitOpts{})
	return err == nil
}

// askToInit asks on stderr and, on yes, runs kata init for start with the
// --workspace limits and --as actor. It reports whether init ran.
func askToInit(cmd *cobra.Command, a daemonAPI, start string) (bool, error) {
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), initOfferPrompt); err != nil {
		return false, err
	}
	yes, err := readYesLine(cmd.InOrStdin())
	if err != nil || !yes {
		return false, err
	}
	var opts initOptions
	if err := checkExplicitWorkspaceBinding(start, &opts); err != nil {
		return false, err
	}
	actor, _ := resolveActor(a.ctx, flags.As, nil)
	out, err := callInit(a.ctx, a.baseURL, start, callInitOpts{Actor: actor, SkipLocalWrites: opts.SkipLocalWrites})
	if err != nil {
		return false, err
	}
	_, err = fmt.Fprint(cmd.ErrOrStderr(), out)
	return err == nil, err
}

// readYesLine reads one answer line a byte at a time, so input after it, such
// as a body for a later read, stays unread.
func readYesLine(r io.Reader) (bool, error) {
	var line []byte
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				break
			}
			line = append(line, buf[0])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, err
		}
	}
	answer := strings.ToLower(strings.TrimSpace(string(line)))
	return answer == "y" || answer == "yes", nil
}

// offerInit runs lookup and, when it failed only because start isn't linked
// and the person agrees to link it, runs it once more after kata init.
func offerInit[T any](cmd *cobra.Command, a daemonAPI, start string, offer bool, lookup func() (T, error)) (T, error) {
	v, err := lookup()
	if err == nil || !offer || !initFixes(err) || !canOfferInit(cmd, start) {
		return v, err
	}
	ran, initErr := askToInit(cmd, a, start)
	if initErr != nil {
		return v, initErr
	}
	if !ran {
		return v, err
	}
	return lookup()
}

// unlinkedRef reports whether ref is a bare ID that failed because this
// folder has no .kata.toml or its .kata.toml names an unknown project.
func unlinkedRef(err error, ref string) bool {
	if err == nil || strings.TrimSpace(flags.Project) != "" || strings.Contains(ref, "#") {
		return false
	}
	ce, ok := errors.AsType[*cliError](err)
	return errors.Is(err, errNoWorkspaceProject) || ok && ce.Code == "project_not_initialized"
}

// checkUnlinkedFolder decides what to do when a bare ID found no project.
// Both failures skip the daemon's alias lookup, so this asks it with the alias
// alone, which never attaches the alias or rewrites .kata.toml. It returns the
// project to continue with, a zero project when init ran, or an error.
func checkUnlinkedFolder(cmd *cobra.Command, a daemonAPI, start string, original error) (projectRef, error) {
	if !canOfferInit(cmd, start) {
		return projectRef{}, original
	}
	disc, err := config.DiscoverPaths(start)
	if err != nil {
		return projectRef{}, original
	}
	alias, err := config.ComputeAliasIdentity(a.ctx, disc)
	if err != nil {
		return projectRef{}, original
	}
	linked := workspaceProjectName(start) != ""
	project, err := resolveAliasOnly(a, alias)
	switch {
	case err == nil && linked:
		return project, nil
	case err == nil:
	case aliasUnregistered(err):
		// init uses .kata.toml's name when there is one, so its restore
		// hint comes from the name lookup.
		if linked && restoreHint(original) || !linked && restoreHint(err) {
			return projectRef{}, original
		}
	default:
		return projectRef{}, original
	}
	ran, err := askToInit(cmd, a, start)
	if err != nil {
		return projectRef{}, err
	}
	if !ran {
		return projectRef{}, original
	}
	return projectRef{}, nil
}

func aliasUnregistered(err error) bool {
	ce, ok := errors.AsType[*cliError](err)
	return ok && ce.Code == "project_not_initialized" && strings.HasSuffix(ce.Message, "is not registered")
}

func resolveAliasOnly(a daemonAPI, alias config.AliasInfo) (projectRef, error) {
	apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
	if err != nil {
		return projectRef{}, err
	}
	body := generated.ResolveProjectBody{Alias: &generated.AliasInput{Identity: alias.Identity, Kind: alias.Kind}}
	response, callErr := apiClient.ResolveProjectWithResponse(a.ctx, &generated.ResolveProjectRequestOptions{Body: &body})
	if response == nil {
		return projectRef{}, externalCLITransportError(response, callErr)
	}
	if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return projectRef{}, err
	}
	var resolved struct {
		Project projectRef `json:"project"`
	}
	if err := json.Unmarshal(response.Body, &resolved); err != nil {
		return projectRef{}, err
	}
	return resolved.Project, nil
}

// send runs a write once, and once more when the daemon refused it only
// because this folder isn't linked and the person agreed to link it. The
// daemon refuses before the write runs, so the repeat sends the same body,
// headers, and idempotency key.
func (p *projectMutation) send(call func() (*http.Response, []byte, error)) ([]byte, error) {
	resp, data, callErr := call()
	if resp != nil && resp.StatusCode == http.StatusNotFound && p.cmd != nil &&
		initFixes(apiErrFromBody(resp.StatusCode, data)) && canOfferInit(p.cmd, p.start) {
		ran, err := askToInit(p.cmd, p.api, p.start)
		if err != nil {
			return nil, err
		}
		if ran {
			resp, data, callErr = call()
		}
	}
	return p.finishMutation(resp, data, callErr)
}
