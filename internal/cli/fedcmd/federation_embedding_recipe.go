package fedcmd

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/cli/daemoncmd"
	"go.kenn.io/kata/internal/config"
)

func federationEmbeddingRecipeCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "embedding-recipe",
		Short:   "export the exact local configured document recipe as JSON",
		Long:    "Export the exact document recipe from the selected Kata home's configuration. This does not inspect a remote daemon, open a vector index, or make an embedding request. Use the JSON with the root's existing project metadata API to select a producer.",
		Example: "  kata federation embedding-recipe",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.ReadSearchConfig()
			if err != nil {
				return err
			}
			effective := cfg.Embeddings
			if !effective.Enabled() {
				dsn, err := config.KataDSN(cmd.Context())
				if err != nil {
					return err
				}
				effective, err = daemoncmd.ApplySharedEmbeddingChoice(cmd.Context(), effective, dsn)
				if err != nil {
					if !effective.Enabled() {
						return err
					}
					slog.Warn("shared embeddings choice", "err", err)
				}
			}
			encoder, _, err := daemoncmd.PreflightEmbeddingStartup(effective, "")
			if err != nil {
				return err
			}
			if encoder == nil {
				return fmt.Errorf("embeddings are not configured in the selected Kata home")
			}
			recipe, err := encoder.ArtifactIdentity("", "", "")
			if err != nil {
				return err
			}
			// This is an interoperable recipe payload, consumed verbatim by the
			// strict project metadata API rather than a versioned CLI envelope.
			if err := json.MarshalWrite(cmd.OutOrStdout(), recipe); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout())
			return err
		},
	}
}
