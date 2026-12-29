package daemoncmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
)

type configWriteError struct{ error }

func (e configWriteError) Unwrap() error { return e.error }

// writeConfigSnapshot refuses a changed config before atomically replacing it.
func writeConfigSnapshot(path string, original []byte, existed bool, proposed []byte) error {
	return writeConfigSnapshotWithMode(path, original, existed, proposed, false)
}

func writeConfigSnapshotWithMode(path string, original []byte, existed bool, proposed []byte, private bool) error {
	latest, latestExists, err := cli.ReadDaemonConfig(path)
	if err != nil {
		return fmt.Errorf("read configuration before writing: %w", err)
	}
	if latestExists != existed || !bytes.Equal(latest, original) {
		return fmt.Errorf("configuration %q changed; try again", path)
	}
	mode := atomicfile.WithPreserveMode()
	if private {
		// An unchanged inline secret can still be in a readable file.
		mode = atomicfile.WithPrivate()
	} else if bytes.Equal(original, proposed) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return configWriteError{err}
	}
	if err := atomicfile.WriteFile(path, proposed, mode, atomicfile.WithFollowLink()); err != nil {
		return configWriteError{err}
	}
	return nil
}

// restoreConfigSnapshot preserves changes made after the proposed config was written.
func restoreConfigSnapshot(path string, original []byte, existed bool, proposed []byte) (bool, error) {
	if bytes.Equal(original, proposed) {
		return false, nil
	}
	latest, latestExists, err := cli.ReadDaemonConfig(path)
	if err != nil {
		return false, err
	}
	if !latestExists || !bytes.Equal(latest, proposed) {
		return false, nil
	}
	if existed {
		err = atomicfile.WriteFile(path, original, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink())
	} else {
		err = os.Remove(path)
	}
	return err == nil, err
}

// writeDaemonConfigAndRestart replaces the snapshot ReadDaemonConfig returned with proposed and restarts
// this home's running daemons. It refuses when the file changed since the snapshot, and restores the
// snapshot when a restart fails.
func writeDaemonConfigAndRestart(ctx context.Context, stderr io.Writer, path string, original []byte, originalExists bool, proposed []byte) error {
	if err := requireUnmanagedCurrentDaemon(ctx); err != nil {
		return err
	}
	var proposedPolicy struct {
		Mode string `toml:"socket_activation"`
	}
	if _, err := toml.Decode(string(proposed), &proposedPolicy); err != nil {
		return err
	}
	if err := config.ValidateSocketActivation(proposedPolicy.Mode); err != nil {
		return err
	}
	if proposedPolicy.Mode != "" {
		return config.SocketActivationControlError(proposedPolicy.Mode)
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	running, release, err := lockLiveDaemons(ctx, ns, stderr)
	if err != nil {
		return err
	}
	defer release()
	if err := requireRestartable(running); err != nil {
		return err
	}
	if err := writeConfigSnapshot(path, original, originalExists, proposed); err != nil {
		return err
	}
	if _, _, err := restartRunningDaemons(ctx, ns, running, nil); err != nil {
		restored, restoreErr := restoreConfigSnapshot(path, original, originalExists, proposed)
		if restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		if restored {
			return fmt.Errorf("%w; configuration restored", err)
		}
		return err
	}
	_, err = fmt.Fprintln(stderr, "Service environment settings can override this configuration.")
	return err
}
