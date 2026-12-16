package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kata/internal/textsafe"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func projectsMetaCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "meta", Short: "read and write project metadata"}
	var jsonValue bool
	set := &cobra.Command{
		Use:   "set <project> <key> <value>",
		Short: "set one project metadata key",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			value, err := parseMetaValue(args[2], jsonValue,
				"null is not allowed with --json-value; use kata projects meta unset to clear a key")
			if err != nil {
				return err
			}
			return runProjectMeta(cmd, args[0], args[1], value)
		},
	}
	set.Flags().BoolVar(&jsonValue, "json-value", false, "treat value as raw JSON")
	cmd.AddCommand(set, &cobra.Command{
		Use:   "unset <project> <key>",
		Short: "remove one project metadata key",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectMeta(cmd, args[0], args[1], jsontext.Value("null"))
		},
	}, &cobra.Command{
		Use:   "get <project> <key>",
		Short: "get one project metadata key",
		Long:  "Read one key. A missing key succeeds with no text, or a null value with --json.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProjectMeta(cmd, args[0], args[1], nil)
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
func runProjectMeta(cmd *cobra.Command, selector, key string, patch jsontext.Value) error {
	if strings.TrimSpace(key) == "" {
		return &cliError{Message: "project metadata key must be non-empty", Kind: kindValidation, ExitCode: ExitValidation}
	}
	a, err := dialDaemon(cmd.Context())
	if err != nil {
		return err
	}
	project, err := resolveProjectSelector(a, selector)
	if err != nil {
		return err
	}
	apiClient, err := kataclient.NewWithHTTPClient(a.baseURL, a.client)
	if err != nil {
		return err
	}

	var body []byte
	if patch == nil {
		response, callErr := apiClient.ShowProjectWithResponse(a.ctx, &generated.ShowProjectRequestOptions{
			PathParams: &generated.ShowProjectPath{ProjectID: project.ID},
		})
		if response == nil {
			return externalCLITransportError(response, callErr)
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return err
		}
		body = response.Body
	} else {
		actor, _ := resolveActor(a.ctx, flags.As, nil)
		response, callErr := apiClient.PatchProjectMetadataWithResponse(a.ctx, &generated.PatchProjectMetadataRequestOptions{
			PathParams: &generated.PatchProjectMetadataPath{ProjectID: project.ID},
			Body:       &generated.PatchProjectMetadataBody{Actor: actor, Patch: map[string]any{key: patch}},
		})
		if response == nil {
			return externalCLITransportError(response, callErr)
		}
		if err := externalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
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
		out.Value = compactRaw(value)
	}
	if patch != nil {
		out.Changed = &response.Changed
	}
	return printProjectMeta(cmd, out, found)
}

func printProjectMeta(cmd *cobra.Command, out projectMetaOutput, found bool) error {
	w := cmd.OutOrStdout()
	if currentOutputMode() == outputJSON {
		return emitJSON(w, out)
	}
	if out.Changed != nil && flags.Quiet {
		return nil
	}
	if currentOutputMode() == outputAgent {
		fields := []agentField{
			agentRowField("id", strconv.FormatInt(out.ProjectID, 10)),
			agentRowField("project", out.Project),
			agentRowField("key", out.Key),
			agentRowField("revision", fmt.Sprintf("rev-%d", out.Revision)),
		}
		if out.Changed != nil {
			fields = append(fields, agentRowField("changed", strconv.FormatBool(*out.Changed)))
		} else {
			fields = append(fields, agentRowField("value", string(out.Value)))
		}
		return writeAgentProjectAction(w, "meta-"+cmd.Name(), fields...)
	}
	if out.Changed != nil {
		_, err := fmt.Fprintf(w, "project meta %s #%d %s rev-%d\n",
			cmd.Name(), out.ProjectID, textsafe.Line(out.Key), out.Revision)
		return err
	}
	if !found {
		return nil
	}
	var display string
	if err := json.Unmarshal(out.Value, &display); err != nil {
		display = string(out.Value)
	}
	_, err := fmt.Fprintln(w, textsafe.Line(display))
	return err
}
