package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/kit/agenthook"
	"mvdan.cc/sh/v3/syntax"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/jsonutil"
	"gopkg.in/yaml.v3"
)

const agentContractMarker = "--source " + legacyAgentContractHookSource

type agentHookEntry struct {
	Event            string
	GroupIndex       int
	HandlerIndex     int
	Matcher          string
	Command          string
	AlternateCommand string
	Fields           map[string]any
	GroupFields      map[string]any
	ManagedBy        string
	ForeignKind      agentHookKind
	Kind             agentHookKind
	Contract         bool
	Attention        bool
}

// Kit validates native structure before these shared ownership and no-op reads.
func inspectAgentHookEntries(agent agenthook.Agent, path string) ([]agentHookEntry, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the selected agent config.
	if errors.Is(err, os.ErrNotExist) {
		return []agentHookEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateAgentHookSnapshot(agent, path, data); err != nil {
		return nil, err
	}
	return parseAgentHookEntries(agent, data)
}

func parseAgentHookEntries(agent agenthook.Agent, data []byte) ([]agentHookEntry, error) {
	var document map[string]any
	if len(bytes.TrimSpace(data)) == 0 {
		return []agentHookEntry{}, nil
	}
	if agent == agenthook.AgentHermes {
		if err := yaml.Unmarshal(data, &document); err != nil {
			return nil, err
		}
	} else {
		if err := json.Unmarshal(data, &document, jsonutil.PreserveNumberLiterals()); err != nil {
			return nil, err
		}
	}
	hooks, _ := document["hooks"].(map[string]any)
	events := make([]string, 0, len(hooks))
	for event := range hooks {
		events = append(events, event)
	}
	sort.Strings(events)
	entries := []agentHookEntry{}
	for _, event := range events {
		groups, _ := hooks[event].([]any)
		for index, raw := range groups {
			group, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if agent != agenthook.AgentCursor && agent != agenthook.AgentCopilot && agent != agenthook.AgentHermes {
				handlers, _ := group["hooks"].([]any)
				for handlerIndex, rawHandler := range handlers {
					handler, ok := rawHandler.(map[string]any)
					if ok {
						entries = append(entries, makeAgentHookEntry(agent, event, index, handlerIndex, group, handler))
					}
				}
			} else {
				entries = append(entries, makeAgentHookEntry(agent, event, -1, index, nil, group))
			}
		}
	}
	if err := markForeignAgentHookEntries(agent, data, entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func makeAgentHookEntry(agent agenthook.Agent, event string, groupIndex, handlerIndex int, group, handler map[string]any) agentHookEntry {
	matcher := handler["matcher"]
	if group != nil {
		matcher = group["matcher"]
	}

	entry := agentHookEntry{Event: event, GroupIndex: groupIndex, HandlerIndex: handlerIndex, Fields: map[string]any{}, GroupFields: map[string]any{}}
	for key, value := range group {
		if key != "hooks" {
			entry.GroupFields[key] = value
		}
	}
	// Every handler field participates: fields such as args and if change
	// execution semantics even when the command and timeout are unchanged.
	maps.Copy(entry.Fields, handler)
	if matcher != nil {
		entry.Fields["matcher"] = matcher
	}
	entry.Matcher, _ = matcher.(string)
	entry.Command, _ = handler["command"].(string)
	if entry.Command == "" {
		entry.Command, _ = handler["bash"].(string)
	}
	// Report an exec-form handler as the command line it runs.
	if executable, args, execForm, _ := agentHookExecForm(agent, handler); execForm {
		if commands, err := agenthook.BuildCommand(executable, args...); err == nil {
			entry.Command = commands.Native
		}
	}
	entry.AlternateCommand, _ = handler["commandWindows"].(string)
	if entry.AlternateCommand == "" {
		entry.AlternateCommand, _ = handler["powershell"].(string)
	}
	entry.setKind(classifyAgentHookHandler(agent, handler))
	return entry
}

func (entry *agentHookEntry) setKind(kind agentHookKind) {
	entry.Kind = kind
	entry.Contract = kind == contractHook
	entry.Attention = kind == attentionStartHook || kind == attentionEndHook
}

func claimForeignAgentHooks(entries []agentHookEntry) {
	for i := range entries {
		if entries[i].ForeignKind != "" {
			entries[i].setKind(entries[i].ForeignKind)
		}
	}
}

// Ask Kit to resolve manager metadata. The shared marker covers all supported
// Kata command names, and matching each occurrence in order preserves siblings.
func markForeignAgentHookEntries(agent agenthook.Agent, data []byte, entries []agentHookEntry) error {
	needsProbe := false
	for i := range entries {
		e := &entries[i]
		if e.Kind == "" && (strings.Contains(e.Command, "#") || strings.Contains(e.AlternateCommand, "#")) {
			fields := maps.Clone(e.Fields)
			for _, field := range agentHookCommandFields {
				if v, ok := fields[field].(string); ok {
					fields[field] = agentHookWithoutTrailingComment(v)
				}
			}
			e.ForeignKind = classifyAgentHookHandler(agent, fields)
		}
		if e.Kind != "" || e.ForeignKind != "" {
			_, handlerTag := e.Fields["_managedBy"]
			_, groupTag := e.GroupFields["_managedBy"]
			needsProbe = needsProbe || handlerTag || groupTag || strings.Contains(e.Command, "#") || strings.Contains(e.AlternateCommand, "#")
		}
	}
	if !needsProbe {
		return nil
	}
	stage, err := os.MkdirTemp("", "kata-hook-ownership-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if agent == agenthook.AgentHermes {
		data, err = cloneYAMLAgentHooksAlias(data)
		if err != nil {
			return err
		}
	}
	path := filepath.Join(stage, "config")
	if err = os.WriteFile(path, data, 0600); err != nil { //nolint:gosec // G703: OS-created temporary directory and fixed basename.
		return err
	}
	result, err := agenthook.PlanUninstall(agent, agenthook.InstallOptions{ConfigPath: path, Marker: "hook"})
	if err != nil && !errors.Is(err, agenthook.ErrForeignHook) {
		return err
	}
	// Kit reports matches in native order within each event. Match occurrences,
	// including untagged ones, so identical tagged and untagged hooks stay distinct.
	used := make([]bool, len(result.Foreign))
	for i := range entries {
		e := &entries[i]
		candidate := e.Kind != "" || e.ForeignKind != ""
		matched := false
		for j, f := range result.Foreign {
			if used[j] || f.Event != e.Event || f.Matcher != e.Matcher || (f.Command != e.Command && f.Command != agentHookKitMarkerText(e.Fields)) {
				continue
			}
			used[j] = true
			matched = true
			if f.ManagedBy != "" {
				e.ManagedBy = f.ManagedBy
				if e.Kind != "" {
					e.ForeignKind = e.Kind
				}
				e.setKind("")
			} else {
				e.ForeignKind = ""
			}
			break
		}
		if e.ManagedBy == "" {
			e.ForeignKind = ""
		}
		_, handlerTag := e.Fields["_managedBy"]
		_, groupTag := e.GroupFields["_managedBy"]
		if candidate && (handlerTag || groupTag || strings.Contains(e.Command, "#") || strings.Contains(e.AlternateCommand, "#")) && !matched {
			return fmt.Errorf("cannot determine hook ownership for %s", e.Event)
		}
	}
	return nil
}

// Strip only a shell comment, leaving quoted hashes in executable paths intact.
func agentHookWithoutTrailingComment(command string) string {
	command = strings.TrimSpace(command)
	prefix := strings.TrimPrefix(command, "& ")
	parsed, err := syntax.NewParser(syntax.KeepComments(true)).Parse(strings.NewReader(prefix), "")
	if err != nil {
		return command
	}
	syntax.Walk(parsed, func(node syntax.Node) bool {
		if comment, ok := node.(*syntax.Comment); ok && int(comment.End().Offset()) == len(prefix) {
			command = strings.TrimSpace(command[:len(command)-len(prefix)+int(comment.Pos().Offset())])
		}
		return true
	})
	return command
}

func ownedContractMatches(current, planned []agentHookEntry) bool {
	return ownedAgentHookEntriesMatch(current, planned, contractHook)
}

func agentHookContractEvent(agent agenthook.Agent) string {
	switch agent {
	case agenthook.AgentHermes:
		return "pre_llm_call"
	case agenthook.AgentCursor:
		return "sessionStart"
	default:
		return string(agenthook.EventSessionStart)
	}
}

func hasAgentHookContract(agent agenthook.Agent, entries []agentHookEntry) bool {
	for _, entry := range entries {
		if effectiveAgentHookDefault(agent, entry) && entry.Event == agentHookContractEvent(agent) && kitAgentHookMatcherCoversLifecycle(agent, entry) {
			return true
		}
	}
	return false
}

func agentHookWorkspacePath() (string, error) {
	if flags.Workspace != "" {
		return filepath.Abs(flags.Workspace)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	discovered, err := config.DiscoverPaths(cwd)
	if err != nil {
		return "", err
	}
	return config.WriteDestination(discovered, cwd), nil
}

func sameAgentHookFile(a, b string) bool {
	aAbs, aErr := filepath.Abs(a)
	bAbs, bErr := filepath.Abs(b)
	if aErr == nil && bErr == nil && aAbs == bAbs {
		return true
	}
	aInfo, aErr := os.Stat(a)
	bInfo, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(aInfo, bInfo)
}

func agentHookDuplicateHint(ctx context.Context, agent agenthook.Agent, userPath, workspace string) (string, error) {
	if agent != agenthook.AgentCodex {
		return "", nil
	}
	workspacePath := filepath.Join(workspace, ".codex", "hooks.json")
	if sameAgentHookFile(userPath, workspacePath) {
		return "", nil
	}
	entries, err := inspectAgentHookEntries(agent, workspacePath)
	if err != nil {
		return "", fmt.Errorf("inspect workspace hooks: %w", err)
	}
	if hasAgentHookContract(agent, entries) {
		tracked, err := codexHookFileTracked(ctx, workspace)
		if err != nil {
			return "", err
		}
		if tracked {
			return "workspace duplicate is in tracked .codex/hooks.json; kata init --with-codex-hooks keeps shared hooks for teammates", nil
		}
		return "run kata init --with-codex-hooks here to drop the workspace duplicate", nil
	}
	return "", nil
}
