package daemoncmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/kata/internal/cli/realdaemon"
)

const (
	oldRelease = "v0.1.0"
	newRelease = "v0.2.0"
	// newReleaseConfig is config that only the new release accepts, because only
	// that program sets the variable.
	newReleaseConfig   = "[agentsview]\nurl = 'https://agentsview.example'\ntoken_env = '" + newReleaseVariable + "'\n"
	newReleaseVariable = "KATA_TEST_NEW_RELEASE"
)

// kataProgram plays the kata release that installKata put at this program's path.
func kataProgram() {
	path, err := os.Executable()
	if err == nil {
		var release []byte
		if release, err = os.ReadFile(path + ".release"); err == nil { //nolint:gosec // G304: installKata wrote this file.
			playKata(strings.TrimSpace(string(release)))
			return
		}
	}
	fmt.Fprintln(os.Stderr, "find the kata release to play:", err)
	os.Exit(1)
}

func playKata(release string) {
	if release == newRelease {
		if err := os.Setenv(newReleaseVariable, "example-token"); err != nil {
			panic(err)
		}
	}
	// Do not find an embedding service that runs on this machine.
	localEmbeddingsInspect = func(ctx context.Context, opts embedlocal.Options) (embedlocal.Status, error) {
		opts.SkipOllama = true
		return embedlocal.Inspect(ctx, opts)
	}
	realdaemon.KataProgram(testCommands, release, "")()
}

// installKata installs a kata release at path and returns the path, with the
// extension that Windows needs.
func installKata(t *testing.T, path, release string) string {
	t.Helper()
	path = realdaemon.InstallProgram(t, path)
	require.NoError(t, setRelease(path, release))
	return path
}

func setRelease(path, release string) error {
	return os.WriteFile(path+".release", []byte(release), 0o600)
}
