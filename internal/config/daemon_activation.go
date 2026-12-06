package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

// ValidateSocketActivation validates the durable manager policy without
// depending on server-side descriptor acquisition or the caller's platform.
func ValidateSocketActivation(mode string) error {
	if mode == "" || mode == "systemd" {
		return nil
	}
	return errors.New("socket_activation must be empty or systemd")
}

// ReadSocketActivationForHome reads only lifecycle ownership. A config that
// does not parse reports no manager: process-control fast paths such as stop
// keep working, and the daemon itself refuses to start from that config, so
// no unmanaged replacement can begin. Live managed daemons stay protected by
// their runtime metadata.
func ReadSocketActivationForHome(ctx context.Context, home string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(home, "config.toml")) //nolint:gosec // G304: fixed config file in the operator-selected home, consistent with daemon config.
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if parsed := parseDaemonConfigCached(data); parsed.err == nil {
		return parsed.cfg.SocketActivation, ValidateSocketActivation(parsed.cfg.SocketActivation)
	}
	var policy struct {
		Mode string `toml:"socket_activation"`
	}
	if _, err := toml.Decode(string(data), &policy); err != nil {
		return "", nil
	}
	return policy.Mode, ValidateSocketActivation(policy.Mode)
}

// SocketActivationControlError directs operators to the service manager,
// without guessing a unit name.
func SocketActivationControlError(mode string) error {
	return fmt.Errorf("daemon uses socket_activation=%q; use %s to control or restart its service (and its activation socket when stopping completely), not kata daemon start/stop/restart", mode, mode)
}

// RequireUnmanagedDaemonHome refuses process control in a manager-owned home.
func RequireUnmanagedDaemonHome(ctx context.Context, home string) error {
	mode, err := ReadSocketActivationForHome(ctx, home)
	if err != nil {
		return err
	}
	if mode != "" {
		return SocketActivationControlError(mode)
	}
	return nil
}
