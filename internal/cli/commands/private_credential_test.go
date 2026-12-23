package commands

import (
	"os"
	"path/filepath"
	"testing"

	"go.kenn.io/kit/safefileio"
)

func writePrivateCredentialFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // G302: the key file rules refuse group-writable folders
		t.Fatal(err)
	}
	file, err := safefileio.CreatePrivateFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(contents); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}
