package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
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
	os.Exit(run(os.Getenv("KATA_TEST_CODEX_AGENT")))
}

// run answers the app-server requests agenthook.Check sends. Trust keys follow
// Codex's group and handler indices so tests can observe index changes.
func run(mode string) int {
	if mode == "cold" || mode == "interactive-cold" {
		marker := filepath.Join(os.Getenv("CODEX_HOME"), "cold-started")
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			if err := os.WriteFile(marker, []byte("started"), 0600); err != nil {
				return 1
			}
			time.Sleep(15 * time.Second)
		}
	}
	time.Sleep(map[string]time.Duration{"slow": 2 * time.Second}[mode])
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
		case "mcpServerStatus/list":
			server := map[string]any{"name": "kata", "tools": map[string]any{}}
			if mode == "mcp-failure" {
				server["toolsError"] = "MCP startup failed"
			}
			result = map[string]any{"data": []map[string]any{server}}
		case "hooks/list":
			path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
			data, err := os.ReadFile(path) //nolint:gosec // Test fixture config path.
			var config struct {
				Hooks map[string][]struct {
					Hooks []json.RawMessage `json:"hooks"`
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
						if mode == "interactive-cold" {
							var parsed struct {
								Command string `json:"command"`
							}
							if json.Unmarshal(handler, &parsed) != nil {
								return 1
							}
							hash := fmt.Sprintf("%x", sha256.Sum256([]byte(parsed.Command)))
							hook["command"], hook["currentHash"] = parsed.Command, hash
							if _, err := os.Stat(filepath.Join(os.Getenv("CODEX_HOME"), "trust-written")); err == nil {
								hook["trustStatus"] = "trusted"
							}
						}
						hooks = append(hooks, hook)
					}
				}
			}
			result = map[string]any{"data": []any{map[string]any{"hooks": hooks, "errors": []any{}}}}
		case "config/batchWrite":
			if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "trust-written"), nil, 0600); err != nil {
				return 1
			}
		default:
			return 1
		}
		if json.NewEncoder(os.Stdout).Encode(map[string]any{"id": req.ID, "result": result}) != nil {
			return 1
		}
	}
	return 0
}
