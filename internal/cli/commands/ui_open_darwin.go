//go:build darwin

package commands

import (
	"context"
	"os/exec"
)

func platformOpenTarget(ctx context.Context, target string) error {
	return exec.CommandContext(ctx, "open", target).Run() //nolint:gosec // Target is a validated URL passed as one argument, never through a shell.
}
