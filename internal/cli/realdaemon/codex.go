package realdaemon

import (
	"bufio"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CodexProgram plays Codex, and Claude for its MCP check. Kit's own fake Codex is
// internal to Kit.
func CodexProgram() {
	if mode := os.Getenv("KATA_TEST_CLAUDE_MCP"); mode != "" {
		if strings.Join(os.Args[1:], " ") != "mcp get -- kata" {
			os.Exit(1)
		}
		status := map[string]string{"connected": "Connected", "failed": "Failed to connect"}[mode]
		if status == "" {
			os.Exit(1)
		}
		fmt.Printf("Scope: User config\nStatus: %s\n", status)
		return
	}
	os.Exit(runCodexProgram(os.Getenv("KATA_TEST_CODEX_AGENT")))
}

// runCodexProgram answers the app-server requests agenthook.Check sends. Trust keys follow
// Codex's group and handler indices so tests can observe index changes.
func runCodexProgram(mode string) int {
	if mode == "hang" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Cwd  string   `json:"cwd"`
				Cwds []string `json:"cwds"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			return 1
		}
		if want := os.Getenv("KATA_TEST_EXPECT_WORKSPACE"); want != "" {
			cwd, err := os.Getwd()
			if err != nil || cwd != want || (req.Method == "config/read" && req.Params.Cwd != want) || (req.Method == "hooks/list" && (len(req.Params.Cwds) != 1 || req.Params.Cwds[0] != want)) {
				return 1
			}
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialized":
			continue
		case "initialize":
		case "config/read":
			result = map[string]any{"config": map[string]any{"features": map[string]bool{"hooks": true}}}
		case "thread/start":
			// Kit's Codex MCP check now opens an ephemeral thread before listing servers.
			result = map[string]any{"thread": map[string]any{"id": "thread-1"}}
		case "mcpServerStatus/list":
			server := map[string]any{"name": "kata", "tools": map[string]any{}}
			if mode == "mcp-failure" {
				server["toolsError"] = "MCP startup failed"
			}
			result = map[string]any{"data": []map[string]any{server}}
		case "hooks/list":
			home, err := os.OpenRoot(os.Getenv("CODEX_HOME"))
			if err != nil {
				return 1
			}
			defer func() { _ = home.Close() }()
			path := filepath.Join(home.Name(), "hooks.json")
			data, err := home.ReadFile("hooks.json")
			var config struct {
				Hooks map[string][]struct {
					Hooks []jsontext.Value `json:"hooks"`
				} `json:"hooks"`
			}
			if err != nil || json.Unmarshal(data, &config) != nil {
				return 1
			}
			hooks := []map[string]any{}
			for event, groups := range config.Hooks {
				for i, group := range groups {
					for j, handler := range group.Hooks {
						trust := os.Getenv("TEST_HOOK_TRUST")
						if trust == "one-modified" {
							trust = map[bool]string{true: "modified", false: "trusted"}[strings.EqualFold(event, "SessionEnd")]
						}
						hook := map[string]any{"source": "user", "sourcePath": path, "key": fmt.Sprintf("%s:%s:%d:%d", path, strings.ToLower(event), i, j), "enabled": true, "trustStatus": trust}
						if mode == "interactive" {
							var parsed struct {
								Command string `json:"command"`
							}
							if json.Unmarshal(handler, &parsed) != nil {
								return 1
							}
							hash := fmt.Sprintf("%x", sha256.Sum256([]byte(parsed.Command)))
							hook["command"], hook["currentHash"] = parsed.Command, hash
							if _, err := home.Stat("trust-written"); err == nil {
								hook["trustStatus"] = "trusted"
							}
						}
						hooks = append(hooks, hook)
					}
				}
			}
			result = map[string]any{"data": []any{map[string]any{"hooks": hooks, "errors": []any{}}}}
		case "config/batchWrite":
			home, err := os.OpenRoot(os.Getenv("CODEX_HOME"))
			if err != nil {
				return 1
			}
			defer func() { _ = home.Close() }()
			if err := home.WriteFile("trust-written", nil, 0600); err != nil {
				return 1
			}
		default:
			return 1
		}
		reply, err := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if err != nil {
			return 1
		}
		// The caller reads one reply per line.
		if _, err := fmt.Printf("%s\n", reply); err != nil {
			return 1
		}
	}
	return 0
}
