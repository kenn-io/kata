package cli

import (
	"github.com/spf13/cobra"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/promo"
)

// ShowPromo prints the one-time Kenn app notice after a command that set up
// Kata or started its daemon. Machine output and --quiet skip it, and so does a
// configuration that cannot be read.
func ShowPromo(cmd *cobra.Command) {
	if CurrentOutputMode() != OutputHuman || Flags.Quiet {
		return
	}
	home, err := config.KataHome()
	if err != nil {
		return
	}
	if cfg, err := config.ReadDaemonConfig(); err == nil {
		promo.Show(home, cfg.DisablePromo, cmd.OutOrStdout(), cmd.ErrOrStderr())
	}
}
