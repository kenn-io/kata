package setupcmd

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/config"
)

// planAgentHookPreferencesChange builds one config.toml change recording
// user-scope [agent_hooks.<agent>].contract preferences for agents whose
// effective setting changes. When no effective preference changes, it returns
// an empty change and nil changedAgents so config.toml is untouched.
func planAgentHookPreferencesChange(updates map[string]bool) (nativeAgentHookChange, map[string]bool, error) {
	if len(updates) == 0 {
		return nativeAgentHookChange{}, nil, nil
	}
	path, err := config.DaemonConfigPath()
	if err != nil {
		return nativeAgentHookChange{}, nil, err
	}
	original, existed, err := cli.ReadDaemonConfig(path)
	if err != nil {
		return nativeAgentHookChange{}, nil, err
	}
	current, err := config.ParseAgentHooksConfig(original)
	if err != nil {
		return nativeAgentHookChange{}, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	changedAgents := make(map[string]bool)
	for agent, desiredContract := range updates {
		if !config.IsKnownAgentHookHarness(agent) {
			return nativeAgentHookChange{}, nil, fmt.Errorf("unknown agent hook preference target %q", agent)
		}
		if current.ContractEnabled(agent) != desiredContract {
			changedAgents[agent] = desiredContract
		}
	}
	if len(changedAgents) == 0 {
		return nativeAgentHookChange{}, nil, nil
	}
	proposed, err := rewriteAgentHooksConfigTOML(original, changedAgents)
	if err != nil {
		return nativeAgentHookChange{}, nil, fmt.Errorf("update %s: %w", path, err)
	}
	return nativeAgentHookChange{
		Path:           path,
		Original:       original,
		OriginalExists: existed,
		Content:        proposed,
	}, changedAgents, nil
}

// rewriteAgentHooksConfigTOML updates [agent_hooks.<agent>].contract entries
// while preserving unrelated sections, keys, and comments.
func rewriteAgentHooksConfigTOML(data []byte, updates map[string]bool) ([]byte, error) {
	bom := []byte{0xef, 0xbb, 0xbf}
	hasBOM := bytes.HasPrefix(data, bom)
	body := bytes.TrimPrefix(data, bom)

	beforeDoc := map[string]any{}
	if len(bytes.TrimSpace(body)) > 0 {
		if _, err := toml.Decode(string(body), &beforeDoc); err != nil {
			return nil, fmt.Errorf("parse config text: %w", err)
		}
	}
	beforePrefs, err := config.ParseAgentHooksConfig(body)
	if err != nil {
		return nil, err
	}

	agents := make([]string, 0, len(updates))
	for agent := range updates {
		agents = append(agents, agent)
	}
	slices.Sort(agents)

	out := body
	for _, agent := range agents {
		desired := updates[agent]
		var encoded []byte
		if !desired {
			encoded = []byte("contract = false\n")
		}
		var target []string
		if !desired {
			target = []string{"agent_hooks", agent}
		}
		rootInline := false
		rewritten, inserted, err := cli.RewriteTOMLKeys(out, target, encoded, func(path []string, node *unstable.Node) bool {
			if slices.Equal(path, []string{"agent_hooks"}) && node.Value().Kind == unstable.InlineTable {
				rootInline = true
				return true
			}
			if slices.Equal(path, []string{"agent_hooks", agent}) {
				return true
			}
			return slices.Equal(path, []string{"agent_hooks", agent, "contract"})
		})
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		buf.Write(rewritten)
		if rootInline {
			// Re-emit every other agent that lived in the removed inline agent_hooks table.
			otherAgents := make([]string, 0, len(beforePrefs))
			for other := range beforePrefs {
				if other == agent {
					continue
				}
				if _, updating := updates[other]; updating {
					continue
				}
				otherAgents = append(otherAgents, other)
			}
			slices.Sort(otherAgents)
			for _, other := range otherAgents {
				pref := beforePrefs[other]
				if pref.Contract == nil {
					continue
				}
				appendTOMLSection(&buf, fmt.Sprintf("[agent_hooks.%s]\ncontract = %t\n", other, *pref.Contract))
			}
		}
		if !desired && !inserted {
			appendTOMLSection(&buf, fmt.Sprintf("[agent_hooks.%s]\ncontract = false\n", agent))
		}
		out = buf.Bytes()
		if desired {
			out, err = removeEmptyTOMLTable(out, []string{"agent_hooks", agent})
			if err != nil {
				return nil, err
			}
		}
	}

	afterPrefs, err := config.ParseAgentHooksConfig(out)
	if err != nil {
		return nil, fmt.Errorf("rewrite config text: %w", err)
	}
	for agent, desired := range updates {
		if afterPrefs.ContractEnabled(agent) != desired {
			return nil, fmt.Errorf("rewrite config text: agent_hooks.%s.contract did not converge", agent)
		}
	}
	for agent := range beforePrefs {
		if _, updated := updates[agent]; updated {
			continue
		}
		if afterPrefs.ContractEnabled(agent) != beforePrefs.ContractEnabled(agent) {
			return nil, fmt.Errorf("rewrite config text: agent_hooks.%s changed unexpectedly", agent)
		}
	}
	afterDoc := map[string]any{}
	if len(bytes.TrimSpace(out)) > 0 {
		if _, err := toml.Decode(string(out), &afterDoc); err != nil {
			return nil, fmt.Errorf("rewrite config text: %w", err)
		}
	}
	delete(beforeDoc, "agent_hooks")
	delete(afterDoc, "agent_hooks")
	if !reflect.DeepEqual(beforeDoc, afterDoc) {
		return nil, errors.New("cannot rewrite config text without changing other settings")
	}
	if hasBOM {
		return append(bom, out...), nil
	}
	return out, nil
}

func appendTOMLSection(buf *bytes.Buffer, section string) {
	if buf.Len() > 0 {
		b := buf.Bytes()
		if b[len(b)-1] != '\n' {
			buf.WriteByte('\n')
		}
		if len(bytes.TrimSpace(b)) > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n\n")) {
			buf.WriteByte('\n')
		}
	}
	buf.WriteString(section)
}

// removeEmptyTOMLTable removes a [target...] table header line if it contains
// no key-value entries before the next table header or EOF. Comments stay.
func removeEmptyTOMLTable(data []byte, target []string) ([]byte, error) {
	type span struct{ start, end int }
	var removals []span
	parser := unstable.Parser{KeepComments: true}
	parser.Reset(data)

	inTarget := false
	targetHasKeys := false
	var targetSpan span

	flush := func() {
		if inTarget && !targetHasKeys {
			removals = append(removals, targetSpan)
		}
		inTarget = false
		targetHasKeys = false
	}

	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			flush()
			if node.Kind == unstable.Table && slices.Equal(cli.LocalTOMLKey(node), target) {
				key := node.Key()
				if !key.Next() {
					continue
				}
				firstOffset := int(key.Node().Raw.Offset)
				lastEnd := int(key.Node().Raw.Offset + key.Node().Raw.Length)
				for key.Next() {
					lastEnd = int(key.Node().Raw.Offset + key.Node().Raw.Length)
				}
				start := bytes.LastIndexByte(data[:firstOffset], '\n') + 1
				end := lastEnd
				if n := bytes.IndexByte(data[end:], '\n'); n >= 0 {
					end += n + 1
				} else {
					end = len(data)
				}
				if bytes.IndexByte(data[lastEnd:end], '#') >= 0 {
					// Preserve a table header that carries an inline comment.
					continue
				}
				// Collapse a single preceding blank line when removing the header.
				if start >= 2 && data[start-1] == '\n' && data[start-2] == '\n' {
					start--
				}
				inTarget = true
				targetSpan = span{start, end}
			}
		case unstable.KeyValue:
			if inTarget {
				targetHasKeys = true
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, fmt.Errorf("parse config text: %w", err)
	}
	flush()
	if len(removals) == 0 {
		return data, nil
	}
	var result bytes.Buffer
	pos := 0
	for _, r := range removals {
		result.Write(data[pos:r.start])
		pos = r.end
	}
	result.Write(data[pos:])
	return result.Bytes(), nil
}
