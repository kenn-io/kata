//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package setupcmd

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"hegel.dev/go/hegel"
)

func TestNativePluginsConfigPreservesArbitraryForeignStrings(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		foreign := hegel.Draw(ht, hegel.Lists(hegel.Text()))
		entries, err := json.Marshal(foreign)
		if err != nil {
			ht.Fatal(err)
		}
		if foreign == nil {
			entries = []byte("[]")
		}
		original := append([]byte("{\n// authored\n\"plugins\":"), entries...)
		original = append(original, []byte(",\"other\":{\"enabled\":false},\n}\n")...)
		installed, present, _, err := editPluginAgentHookConfig(original, "file:///example/kata-plugin", true, false)
		if err != nil {
			ht.Fatal(err)
		}
		if present {
			ht.Skip("authored entry already matches owned URL")
		}
		restored, _, _, err := editPluginAgentHookConfig(installed, "file:///example/kata-plugin", false, true)
		if err != nil {
			ht.Fatal(err)
		}
		if !bytes.Equal(restored, original) {
			ht.Fatalf("foreign bytes changed: before=%q after=%q", original, restored)
		}
	})
}
