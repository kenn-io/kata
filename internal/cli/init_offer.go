package cli

import (
	"bufio"
	"context"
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

// InitOfferPrompt asks whether to link the current folder.
const InitOfferPrompt = "No Kata project here. Run kata init now? [y/N] "

// initFixes reports whether running kata init in this folder clears err.
func initFixes(err error) bool {
	ce, ok := errors.AsType[*Error](err)
	return ok && ce.Code == "project_not_initialized" && strings.Contains(ce.Hint, "kata init") &&
		!restoreHint(ce) && !ReleasedName(ce) && !strings.HasSuffix(ce.Message, " points at an archived project")
}

// ReleasedName reports whether err says a rename or merge released the project
// name, so creating it again would be wrong.
func ReleasedName(err error) bool {
	ce, ok := errors.AsType[*Error](err)
	if !ok {
		return false
	}
	var data struct {
		CurrentProject string `json:"current_project"`
	}
	return json.Unmarshal(ce.Data, &data) == nil && data.CurrentProject != ""
}

func restoreHint(err error) bool {
	ce, ok := errors.AsType[*Error](err)
	return ok && strings.Contains(ce.Hint, "kata projects restore")
}

// PersonAtTerminal reports whether a person can answer a question: human
// output, not --quiet, and stdin, stdout, and stderr are terminals.
func PersonAtTerminal(cmd *cobra.Command) bool {
	return CurrentOutputMode() == OutputHuman && !Flags.Quiet && CronEditTerminal(cmd) && stderrIsTerminal(cmd)
}

// stderrIsTerminal reports whether the prompt's stream reaches a person.
func stderrIsTerminal(cmd *cobra.Command) bool {
	f, ok := cmd.ErrOrStderr().(*os.File)
	return ok && IsTTY(f)
}

// canOfferInit reports whether kata init could link start for a person at a
// terminal who named no --project.
func canOfferInit(cmd *cobra.Command, start string) bool {
	if strings.TrimSpace(Flags.Project) != "" || !PersonAtTerminal(cmd) {
		return false
	}
	_, err := LocalDerive(cmd.Context(), start, CallInitOpts{})
	return err == nil
}

// LinkFolder runs kata init for start and returns what init printed. The init
// command sets it, because init depends on the code that offers it.
var LinkFolder = func(context.Context, string, string) (string, error) {
	return "", errors.New("kata init is not part of this command")
}

// AskToInit asks on stderr and, on yes, runs kata init for start with the
// --workspace limits and --as actor. It reports whether init ran.
func AskToInit(cmd *cobra.Command, a DaemonAPI, start string) (bool, error) {
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), InitOfferPrompt); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if !IsYes(line) {
		return false, nil
	}
	out, err := LinkFolder(a.Ctx, a.BaseURL, start)
	if err != nil {
		return false, err
	}
	_, err = fmt.Fprint(cmd.ErrOrStderr(), out)
	return err == nil, err
}

// IsYes reports whether a typed answer is y or yes, in any case.
func IsYes(answer string) bool {
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

// OfferInit runs lookup and, when it failed only because start isn't linked
// and the person agrees to link it, runs it once more after kata init.
func OfferInit[T any](cmd *cobra.Command, a DaemonAPI, start string, offer bool, lookup func() (T, error)) (T, error) {
	v, err := lookup()
	if err == nil || !offer || !initFixes(err) || !canOfferInit(cmd, start) {
		return v, err
	}
	ran, initErr := AskToInit(cmd, a, start)
	if initErr != nil {
		return v, initErr
	}
	if !ran {
		return v, err
	}
	return lookup()
}

// UnlinkedRef reports whether ref is a bare ID that failed because this
// folder has no .kata.toml or its .kata.toml names an unknown project.
func UnlinkedRef(err error, ref string) bool {
	if err == nil || strings.TrimSpace(Flags.Project) != "" || strings.Contains(ref, "#") {
		return false
	}
	ce, ok := errors.AsType[*Error](err)
	return errors.Is(err, errNoWorkspaceProject) || ok && ce.Code == "project_not_initialized"
}

// CheckUnlinkedFolder decides whether to offer kata init when a bare ID found
// no project. Both failures skip the daemon's alias lookup, so this asks it
// with the alias alone, which never attaches the alias or rewrites
// .kata.toml. It returns nil only when init ran.
func CheckUnlinkedFolder(cmd *cobra.Command, a DaemonAPI, start string, original error) error {
	if !canOfferInit(cmd, start) {
		return original
	}
	disc, err := config.DiscoverPaths(start)
	if err != nil {
		return original
	}
	alias, err := config.ComputeAliasIdentity(a.Ctx, disc)
	if err != nil {
		return original
	}
	linked := WorkspaceProjectName(start) != ""
	switch err := resolveAlias(a, alias); {
	case err == nil:
	case aliasUnregistered(err):
		// init uses .kata.toml's name when there is one, so its restore
		// hint comes from the name lookup.
		if linked && (restoreHint(original) || ReleasedName(original)) || !linked && restoreHint(err) {
			return original
		}
	default:
		return original
	}
	ran, err := AskToInit(cmd, a, start)
	if err != nil {
		return err
	}
	if !ran {
		return original
	}
	return nil
}

func aliasUnregistered(err error) bool {
	ce, ok := errors.AsType[*Error](err)
	return ok && ce.Code == "project_not_initialized" && strings.HasSuffix(ce.Message, "is not registered")
}

// resolveAlias reports the daemon's answer for the alias alone.
func resolveAlias(a DaemonAPI, alias config.AliasInfo) error {
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}
	body := generated.ResolveProjectBody{Alias: &generated.AliasInput{Identity: alias.Identity, Kind: alias.Kind}}
	response, callErr := apiClient.ResolveProjectWithResponse(a.Ctx, &generated.ResolveProjectRequestOptions{Body: &body})
	if response == nil {
		return ExternalCLITransportError(response, callErr)
	}
	return ExternalCLIResponseError(response.StatusCode, response.Body, callErr)
}

// Send runs a write once, and once more when the daemon refused it only
// because this folder isn't linked and the person agreed to link it. The
// daemon refuses before the write runs, so the repeat sends the same body,
// headers, and idempotency key.
func (p *ProjectMutation) Send(call func() (*http.Response, []byte, error)) ([]byte, error) {
	resp, data, callErr := call()
	if resp != nil && resp.StatusCode == http.StatusNotFound && p.Cmd != nil &&
		initFixes(APIErrFromBody(resp.StatusCode, data)) && canOfferInit(p.Cmd, p.Start) {
		ran, err := AskToInit(p.Cmd, p.API, p.Start)
		if err != nil {
			return nil, err
		}
		if ran {
			resp, data, callErr = call()
		}
	}
	return p.FinishMutation(resp, data, callErr)
}
