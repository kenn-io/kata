package commands

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/federationsigning"
	"go.kenn.io/kata/internal/federationsigning/signingpolicy"
	"go.kenn.io/kata/internal/httpurl"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func signingSource(base, id, file, env string) (*signingpolicy.Source, error) {
	if id == "" && file == "" && env == "" {
		return nil, nil
	}
	canonical, err := httpurl.CanonicalHTTPBaseURL(base)
	if err != nil {
		return nil, err
	}
	if _, err := signingpolicy.ExternalBase(canonical); err != nil {
		return nil, &cli.Error{
			Message:  "with signing flags, --hub-url " + signingpolicy.ExternalBaseRequirement,
			Kind:     cli.KindValidation,
			ExitCode: cli.ExitValidation,
		}
	}
	// Resolve here: the daemon may have another home and working directory.
	if file != "" {
		file, err = signingpolicy.AbsKeyFile(file)
		if err != nil {
			return nil, fmt.Errorf("resolve federation signing key file: %w", err)
		}
	}
	source := signingpolicy.Source{KeyID: id, KeyFile: file, KeyEnv: env, HubURL: canonical}
	if err := signingpolicy.ValidatePolicy(source.HubURL, []signingpolicy.Key{{Source: source, EnrollmentID: 1}}); err != nil {
		return nil, err
	}
	return &source, nil
}

func federationSigningCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "signing", Short: "configure federation signing references"}
	var uid, id, file, env, hub string
	configure := &cobra.Command{Use: "configure", Args: cobra.NoArgs, Short: "select a signing source for an existing enrollment", RunE: func(cmd *cobra.Command, _ []string) error {
		a, err := cli.DialDaemon(cmd.Context())
		if err != nil {
			return err
		}
		apiClient, err := kataclient.NewWithHTTPClient(a.BaseURL, a.Client)
		if err != nil {
			return err
		}
		response, callErr := apiClient.ConfigureFederationSigningWithResponse(a.Ctx,
			&generated.ConfigureFederationSigningRequestOptions{
				PathParams: &generated.ConfigureFederationSigningPath{ProjectUID: uid},
				Body: &generated.ConfigureFederationSigningBody{
					KeyID: id, KeyFile: new(file), KeyEnv: new(env), HubURL: new(hub),
				},
			})
		if response == nil {
			return cli.ExternalCLITransportError(response, callErr)
		}
		return cli.ExternalCLIResponseError(response.StatusCode, response.Body, callErr)
	}}
	configure.Flags().StringVar(&uid, "project-uid", "", "project UID on the selected daemon")
	configure.Flags().StringVar(&id, "key-id", "", "public signing key ID")
	configure.Flags().StringVar(&file, "key-file", "", "absolute or ~/ path to an owner-only signing key file on the daemon")
	configure.Flags().StringVar(&env, "key-env", "", "daemon environment variable containing the signing secret")
	configure.Flags().StringVar(&hub, "hub-url", "", "explicit HTTPS base for this signing key, including any prefix")
	_ = configure.MarkFlagRequired("project-uid")
	var state string
	initialize := &cobra.Command{Use: "init-replay", Args: cobra.NoArgs, Short: "create new replay state without replacing existing state", RunE: func(_ *cobra.Command, _ []string) error {
		if state == "" {
			home, err := config.KataHome()
			if err != nil {
				return err
			}
			state = filepath.Join(home, "federation-signing-replay.state")
		} else if !filepath.IsAbs(state) {
			return fmt.Errorf("state-file must be an absolute path")
		}
		return federationsigning.InitializeReplayState(state)
	}}
	initialize.Flags().StringVar(&state, "state-file", "", "private replay state file")
	cmd.AddCommand(configure, initialize)
	return cmd
}
