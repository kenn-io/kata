package projectcmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func projectsMetaCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "meta", Short: "read and write project metadata"}
	var jsonValue bool
	var setIfMatch, unsetIfMatch string
	set := &cobra.Command{
		Use:   "set <project> <key> <value>",
		Short: "set one project metadata key",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.ValidateMetaIfMatchFlag(cmd, setIfMatch); err != nil {
				return err
			}
			value, err := cli.ParseMetaValue(args[2], jsonValue,
				"null is not allowed with --json-value; use kata projects meta unset to clear a key")
			if err != nil {
				return err
			}
			return runProjectMeta(cmd, args[0], args[1], value, setIfMatch)
		},
	}
	set.Flags().BoolVar(&jsonValue, "json-value", false, "treat value as raw JSON")
	set.Flags().StringVar(&setIfMatch, "if-match", "", "expected project revision (N or rev-N)")
	unset := &cobra.Command{
		Use:   "unset <project> <key>",
		Short: "remove one project metadata key",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cli.ValidateMetaIfMatchFlag(cmd, unsetIfMatch); err != nil {
				return err
			}
			return runProjectMeta(cmd, args[0], args[1], jsontext.Value("null"), unsetIfMatch)
		},
	}
	unset.Flags().StringVar(&unsetIfMatch, "if-match", "", "expected project revision (N or rev-N)")
	cmd.AddCommand(set, unset, &cobra.Command{
		Use:   "get <project> <key>",
		Short: "get one project metadata key",
		Long:  "Read one key. A missing key succeeds with no text, or a null value with --json.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectMeta(cmd, args[0], args[1], nil, "")
		},
	})
	return cmd
}

type projectMetaOutput struct {
	ProjectID int64          `json:"project_id"`
	Project   string         `json:"project"`
	Revision  int64          `json:"revision"`
	Key       string         `json:"key"`
	Value     jsontext.Value `json:"value"`
	Changed   *bool          `json:"changed,omitempty"`
}

// A nil patch is a read; a raw JSON null is an explicit deletion.
func runProjectMeta(cmd *cobra.Command, selector, key string, patch jsontext.Value, ifMatch string) error {
	if strings.TrimSpace(key) == "" {
		return &cli.Error{Message: "project metadata key must be non-empty", Kind: cli.KindValidation, ExitCode: cli.ExitValidation}
	}
	a, err := cli.DialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	project, err := cli.ResolveProjectSelectorOrID(a, selector)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
	if err != nil {
		return err
	}

	var body []byte
	if patch == nil {
		var instance struct {
			Auth struct {
				Scope *struct {
					Kind string `json:"kind"`
				} `json:"scope"`
			} `json:"auth"`
		}
		if err := cli.GetInstanceStatus(a.Ctx, a.Client, a.BaseURL, &instance); err != nil {
			return err
		}
		if instance.Auth.Scope != nil {
			return &cli.Error{Message: "cannot read project metadata with a scoped credential", Kind: cli.KindInternal, ExitCode: cli.ExitInternal}
		}
		response, callErr := apiClient.ShowProjectWithResponse(a.Ctx, &generated.ShowProjectRequestOptions{
			PathParams: &generated.ShowProjectPath{ProjectID: project.ID},
		})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		body = response.Body
	} else {
		actor, _ := cli.ResolveActor(a.Ctx, cli.Flags.As, nil)
		options := &generated.PatchProjectMetadataRequestOptions{
			PathParams: &generated.PatchProjectMetadataPath{ProjectID: project.ID},
			Body:       &generated.PatchProjectMetadataBody{Actor: actor, Patch: map[string]any{key: patch}},
		}
		if ifMatch != "" {
			etag, err := cli.NormalizeMetaIfMatch(ifMatch)
			if err != nil {
				return err
			}
			options.Header = &generated.PatchProjectMetadataHeaders{IfMatch: &etag}
		}
		response, callErr := apiClient.PatchProjectMetadataWithResponse(a.Ctx, options)
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		body = response.Body
	}

	// Decode the raw metadata so numbers and JSON types are never coerced
	// by an intermediate map[string]any.
	var response struct {
		Project struct {
			ID       int64                     `json:"id"`
			Name     string                    `json:"name"`
			Revision int64                     `json:"revision"`
			Metadata map[string]jsontext.Value `json:"metadata"`
		} `json:"project"`
		Changed bool `json:"changed"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return err
	}
	value, found := response.Project.Metadata[key]
	out := projectMetaOutput{
		ProjectID: response.Project.ID,
		Project:   response.Project.Name,
		Revision:  response.Project.Revision,
		Key:       key,
		Value:     jsontext.Value("null"),
	}
	if found {
		out.Value = cli.CompactRaw(value)
	}
	if patch != nil {
		out.Changed = &response.Changed
	}
	return printProjectMeta(cmd, out, found)
}

func printProjectMeta(cmd *cobra.Command, out projectMetaOutput, found bool) error {
	w := cmd.OutOrStdout()
	if cli.CurrentOutputMode() == cli.OutputJSON {
		return cli.EmitJSON(w, out)
	}
	if out.Changed != nil && cli.Flags.Quiet {
		return nil
	}
	if cli.CurrentOutputMode() == cli.OutputAgent {
		fields := []cli.AgentField{
			cli.AgentRowField("id", strconv.FormatInt(out.ProjectID, 10)),
			cli.AgentRowField("project", out.Project),
			cli.AgentRowField("key", out.Key),
			cli.AgentRowField("revision", fmt.Sprintf("rev-%d", out.Revision)),
		}
		if out.Changed != nil {
			fields = append(fields, cli.AgentRowField("changed", strconv.FormatBool(*out.Changed)))
		} else {
			fields = append(fields, cli.AgentRowField("value", string(out.Value)))
		}
		return cli.WriteAgentProjectAction(w, "meta-"+cmd.Name(), fields...)
	}
	if out.Changed != nil {
		_, err := fmt.Fprintf(w, "project meta %s #%d %s rev-%d\n",
			cmd.Name(), out.ProjectID, textsafe.Line(out.Key), out.Revision)
		return err
	}
	if !found {
		return nil
	}
	return cli.PrintMetaTextValue(cmd, out.Value)
}
