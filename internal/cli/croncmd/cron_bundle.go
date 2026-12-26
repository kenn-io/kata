package croncmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cron"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

type cronBundleSelection struct {
	jobs, workflows []string
	all             bool
}

func (s *cronBundleSelection) flags(cmd *cobra.Command, allowAll bool) {
	cmd.Flags().StringArrayVar(&s.jobs, "job", nil, "job UID to include (repeatable; includes its workflow)")
	cmd.Flags().StringArrayVar(&s.workflows, "workflow", nil, "workflow UID to include (repeatable)")
	if allowAll {
		cmd.Flags().BoolVar(&s.all, "all", false, "include all live jobs and workflows")
	}
}

func (s *cronBundleSelection) validate(usage string) error {
	if s.all && len(s.jobs)+len(s.workflows) > 0 || !s.all && len(s.jobs)+len(s.workflows) == 0 {
		return cronCLIValidation(usage)
	}
	selection := cron.BundleSelection{Jobs: s.jobs, Workflows: s.workflows, All: s.all}
	return cronBundleCLIError(selection.Normalize())
}

func newCronExportCmd() *cobra.Command {
	var selection cronBundleSelection
	var output string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "export portable job and workflow definitions",
		Args:  cobra.NoArgs,
		Long: `Export live definitions as a bounded kata.cron.bundle v1 JSON archive.
--all cannot be combined with selectors, and fails before writing when the project
has held legacy workflows that the export would omit.
Runs, authors, revisions and deleted definitions are excluded. Stored historical
definitions remain exportable.
--output FILE replaces a file atomically.`,
		Example: "  kata cron export --job <job-uid>\n  kata cron export --all --output cron-bundle.json",
	}
	selection.flags(cmd, true)
	cmd.Flags().StringVar(&output, "output", "-", "bundle file, or - for stdout")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := selection.validate("select --job and/or --workflow, or --all alone"); err != nil {
			return err
		}
		a, err := cli.DialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		project, err := cronBundleProject(a.Ctx, cmd, a, false)
		if err != nil {
			return err
		}
		bundle, err := cronExportBundle(a.Ctx, a, project, selection)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(bundle, json.Deterministic(true), jsontext.ReorderRawObjects(true))
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		if len(raw) > cron.BundleLimit {
			return cronCLIValidation("bundle exceeds size limit")
		}
		if output != "-" {
			return atomicfile.WriteFile(output, raw, atomicfile.WithPrivate())
		}
		w := cmd.OutOrStdout()
		_, err = io.WriteString(w, cli.JSONForDisplay(w, cli.CurrentOutputMode(), string(raw)))
		return err
	}
	return cmd
}

// Workspace resolution normally needs only the numeric ID. Bundles also carry
// the immutable project UID, loaded through the ordinary project read.
func cronBundleProject(ctx context.Context, cmd *cobra.Command, a cli.DaemonAPI, write bool) (cli.ProjectRef, error) {
	a.Ctx = ctx
	project, err := cli.ResolveProjectArgFlagOrWorkspace(cmd, a, nil, write)
	if err != nil {
		return project, err
	}
	if project.UID == "" {
		client, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return project, err
		}
		response, callErr := client.ShowProjectWithResponse(ctx, &generated.ShowProjectRequestOptions{PathParams: &generated.ShowProjectPath{ProjectID: project.ID}})
		if response == nil {
			return project, cli.ExternalCLITransportError(response, callErr)
		}
		if err := cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
			return project, err
		}
		var show struct {
			Project cli.ProjectRef `json:"project"`
		}
		if err := json.Unmarshal(response.Body, &show); err != nil {
			return project, err
		}
		return show.Project, nil
	}
	return project, nil
}

func cronExportBundle(ctx context.Context, a cli.DaemonAPI, project cli.ProjectRef, selection cronBundleSelection) (cron.Bundle, error) {
	if selection.all {
		// Older daemons cannot say which workflows their list omits.
		if err := cli.RequireDaemonAPIVersion(ctx, a.Client, a.BaseURL, cli.APIVersionHeldWorkflowUIDs, "cron export --all"); err != nil {
			return cron.Bundle{}, err
		}
	}
	daemon, err := newCronBundleDaemon(a)
	if err != nil {
		return cron.Bundle{}, err
	}
	bundle, err := cron.ExportBundle(
		ctx,
		daemon,
		cron.BundleProject{ID: project.ID, UID: project.UID, Name: project.Name},
		cron.BundleSelection{Jobs: selection.jobs, Workflows: selection.workflows, All: selection.all},
	)
	return bundle, cronBundleCLIError(err)
}
