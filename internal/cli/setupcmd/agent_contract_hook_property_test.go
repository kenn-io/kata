//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package setupcmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"hegel.dev/go/hegel"
)

func TestAgentContractHookPromptRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt.txt")
	hegel.Test(t, func(ht *hegel.T) {
		prompt := hegel.Draw(ht, hegel.Text())
		if err := os.WriteFile(path, []byte(prompt), 0o600); err != nil {
			ht.Fatal(err)
		}
		cmd := NewAgentContractHookCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--source", path})
		if err := cmd.Execute(); err != nil {
			ht.Fatal(err)
		}
		var response struct {
			Output struct {
				Text string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(out.Bytes(), &response); err != nil {
			ht.Fatal(err)
		}
		if response.Output.Text != prompt {
			ht.Fatalf("prompt did not round-trip: want %q, got %q", prompt, response.Output.Text)
		}
	})
}
