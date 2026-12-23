package main

import (
	"bufio"
	"context"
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
		!restoreHint(ce) && !strings.HasSuffix(ce.Message, " points at an archived project")
}

func restoreHint(err error) bool {
	ce, ok := errors.AsType[*cliError](err)
	return ok && strings.Contains(ce.Hint, "kata projects restore")
}

// personAtTerminal reports whether a person can answer a question: human
// output, not --quiet, and stdin, stdout, and stderr are terminals.
func personAtTerminal(cmd *cobra.Command) bool {
	return currentOutputMode() == outputHuman && !flags.Quiet && cronEditTerminal(cmd) && stderrIsTerminal(cmd)
}

// stderrIsTerminal reports whether the prompt's stream reaches a person.
func stderrIsTerminal(cmd *cobra.Command) bool {
	f, ok := cmd.ErrOrStderr().(*os.File)
	return ok && isTTY(f)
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

// linkFolder runs kata init for start and returns what init printed. The init
// command sets it, because init depends on the code that offers it.
var linkFolder = func(context.Context, string, string) (string, error) {
	return "", errors.New("kata init is not part of this command")
}

// askToInit asks on stderr and, on yes, runs kata init for start with the
// --workspace limits and --as actor. It reports whether init ran.
func askToInit(cmd *cobra.Command, a daemonAPI, start string) (bool, error) {
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), initOfferPrompt); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if !isYes(line) {
		return false, nil
	}
	out, err := linkFolder(a.ctx, a.baseURL, start)
	if err != nil {
		return false, err
	}
	_, err = fmt.Fprint(cmd.ErrOrStderr(), out)
	return err == nil, err
}

// isYes reports whether a typed answer is y or yes, in any case.
func isYes(answer string) bool {
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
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

// checkUnlinkedFolder decides whether to offer kata init when a bare ID found
// no project. Both failures skip the daemon's alias lookup, so this asks it
// with the alias alone, which never attaches the alias or rewrites
// .kata.toml. It returns nil only when init ran.
func checkUnlinkedFolder(cmd *cobra.Command, a daemonAPI, start string, original error) error {
	if !canOfferInit(cmd, start) {
		return original
	}
	disc, err := config.DiscoverPaths(start)
	if err != nil {
		return original
	}
	alias, err := config.ComputeAliasIdentity(a.ctx, disc)
	if err != nil {
		return original
	}
	linked := workspaceProjectName(start) != ""
	switch err := resolveAlias(a, alias); {
	case err == nil:
	case aliasUnregistered(err):
		// init uses .kata.toml's name when there is one, so its restore
		// hint comes from the name lookup.
		if linked && restoreHint(original) || !linked && restoreHint(err) {
			return original
		}
	default:
		return original
	}
	ran, err := askToInit(cmd, a, start)
	if err != nil {
		return err
	}
	if !ran {
		return original
	}
	return nil
}

func aliasUnregistered(err error) bool {
	ce, ok := errors.AsType[*cliError](err)
	return ok && ce.Code == "project_not_initialized" && strings.HasSuffix(ce.Message, "is not registered")
}

// resolveAlias reports the daemon's answer for the alias alone.
func resolveAlias(a daemonAPI, alias config.AliasInfo) error {
	apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
	if err != nil {
		return err
	}
	body := generated.ResolveProjectBody{Alias: &generated.AliasInput{Identity: alias.Identity, Kind: alias.Kind}}
	response, callErr := apiClient.ResolveProjectWithResponse(a.ctx, &generated.ResolveProjectRequestOptions{Body: &body})
	if response == nil {
		return externalCLITransportError(response, callErr)
	}
	return externalCLIResponseError(response.StatusCode, response.Body, callErr)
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
