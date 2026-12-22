package testfix

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// RunIsolated gives a test package its own application home and temporary files.
// Child test processes retain their parent's explicit fixture setup.
func RunIsolated(m *testing.M) (code int) {
	if os.Getenv("KATA_TEST_HOME") != "" {
		return m.Run()
	}
	// macOS gives each user a long TMPDIR under the /var symlink. Test socket
	// paths there exceed the 104-byte sun_path limit, and child processes
	// report working directories under /private/var instead. Set it before
	// creating the test home, so that home is short too.
	if runtime.GOOS == "darwin" {
		if err := os.Setenv("TMPDIR", "/private/tmp"); err != nil {
			fmt.Fprintf(os.Stderr, "set test TMPDIR: %v\n", err)
			return 1
		}
	}
	output, err := exec.CommandContext(context.Background(), "go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOPATH", "GOROOT").Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve test toolchain: %v\n", err)
		return 1
	}
	var toolchain map[string]string
	if err := json.Unmarshal(output, &toolchain); err != nil {
		fmt.Fprintf(os.Stderr, "decode test toolchain: %v\n", err)
		return 1
	}
	// Process-scoped files such as hook locks do not belong to an individual
	// t.TempDir. Keep them under one short root that is removed after the suite.
	temporary, err := os.MkdirTemp("", "kt-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test temporary directory: %v\n", err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(temporary); err != nil {
			fmt.Fprintf(os.Stderr, "remove test temporary directory: %v\n", err)
			code = 1
		}
	}()
	home, err := os.MkdirTemp(temporary, "home-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test home: %v\n", err)
		return 1
	}
	environment := map[string]string{
		"HOME": home, "USERPROFILE": home, "KATA_HOME": home, "KATA_TEST_HOME": home,
		"TMPDIR": temporary, "TMP": temporary, "TEMP": temporary,
		// Windows ignores TMP and TEMP for processes that run as SYSTEM, such as
		// Namespace runner jobs, and reads this instead.
		"SystemTemp": temporary,
	}
	maps.Copy(environment, toolchain)
	// Keep the selected Go executable when HOME changes a tool manager's lookup.
	environment["PATH"] = filepath.Join(toolchain["GOROOT"], "bin") + string(os.PathListSeparator) + os.Getenv("PATH")
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(name, "GIT_") {
			_ = os.Unsetenv(name)
		}
	}
	environment["GIT_CONFIG_GLOBAL"] = filepath.Join(home, ".gitconfig")
	environment["GIT_CONFIG_NOSYSTEM"] = "1"
	for name, value := range environment {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintf(os.Stderr, "set test environment: %v\n", err)
			_ = os.RemoveAll(home)
			return 1
		}
	}
	code = m.Run()
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintf(os.Stderr, "remove test home: %v\n", err)
		code = 1
	}
	return code
}
