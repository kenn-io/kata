package mcpserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolschema"

	"go.kenn.io/kata/internal/storageadmin"
)

func TestServerToolSchemas(t *testing.T) {
	admin, err := storageadmin.New(storageadmin.Config{Root: t.TempDir(), SourceDSN: "source.db"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })

	var sections []string
	for _, section := range toolSections(true, true) {
		sections = append(sections, section.section)
	}
	server, err := New(t.Context(), Options{
		Client: inertTestClient(t), Scope: NewAllScope(), Actor: "example-agent", Version: "test-version",
		Events: true, StorageAdmin: admin, EnableTokenAdmin: true, StartupSections: sections,
	})
	require.NoError(t, err)
	require.NoError(t, mcptoolschema.Check(t.Context(), server))

	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "schema-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	var issues []string
	toolCount := 0
	for tool, err := range session.Tools(t.Context(), nil) {
		require.NoError(t, err)
		toolCount++
		issues = append(issues, checkToolSchema(tool.Name, "inputSchema", tool.InputSchema, true)...)
		issues = append(issues, checkToolSchema(tool.Name, "outputSchema", tool.OutputSchema, false)...)
	}
	require.Positive(t, toolCount)
	require.Empty(t, issues, "MCP tool schemas must use object subschemas, not boolean schemas")
}

func checkToolSchema(toolName, rootName string, raw any, required bool) []string {
	if raw == nil {
		if required {
			return []string{fmt.Sprintf("%s.%s: missing schema", toolName, rootName)}
		}
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return []string{fmt.Sprintf("%s.%s: marshal schema: %v", toolName, rootName, err)}
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(data, &parsed); err != nil {
		return []string{fmt.Sprintf("%s.%s: unmarshal jsonschema.Schema: %v", toolName, rootName, err)}
	}
	if _, err := parsed.Resolve(nil); err != nil {
		return []string{fmt.Sprintf("%s.%s: resolve schema: %v", toolName, rootName, err)}
	}

	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return []string{fmt.Sprintf("%s.%s: unmarshal raw JSON: %v", toolName, rootName, err)}
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("%s.%s: expected JSON object, got %T (%s)", toolName, rootName, decoded, string(data))}
	}
	var issues []string
	if root["type"] != "object" {
		issues = append(issues, fmt.Sprintf("%s.%s: expected root type \"object\", got %#v", toolName, rootName, root["type"]))
	}
	return append(issues, checkSubschemas(toolName+"."+rootName, root)...)
}

func checkSubschemas(path string, node any) []string {
	obj, ok := node.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("%s: expected schema object, got %T (%v)", path, node, node)}
	}
	var issues []string
	for _, mapKey := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		rawMap, exists := obj[mapKey]
		if !exists {
			continue
		}
		entries, ok := rawMap.(map[string]any)
		if !ok {
			issues = append(issues, fmt.Sprintf("%s.%s: expected object map, got %T", path, mapKey, rawMap))
			continue
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			issues = append(issues, checkSubschemas(path+"."+mapKey+"."+k, entries[k])...)
		}
	}
	if rawDeps, exists := obj["dependencies"]; exists {
		if entries, ok := rawDeps.(map[string]any); ok {
			keys := make([]string, 0, len(entries))
			for k := range entries {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				if _, isList := entries[k].([]any); !isList {
					issues = append(issues, checkSubschemas(path+".dependencies."+k, entries[k])...)
				}
			}
		}
	}
	for _, listKey := range []string{"allOf", "anyOf", "oneOf", "prefixItems"} {
		rawList, exists := obj[listKey]
		if !exists {
			continue
		}
		entries, ok := rawList.([]any)
		if !ok {
			issues = append(issues, fmt.Sprintf("%s.%s: expected array, got %T", path, listKey, rawList))
			continue
		}
		for i, entry := range entries {
			issues = append(issues, checkSubschemas(fmt.Sprintf("%s.%s[%d]", path, listKey, i), entry)...)
		}
	}
	for _, singleKey := range []string{"items", "contains", "propertyNames", "not", "if", "then", "else", "contentSchema"} {
		rawChild, exists := obj[singleKey]
		if !exists {
			continue
		}
		if singleKey == "items" {
			if entries, ok := rawChild.([]any); ok {
				for i, entry := range entries {
					issues = append(issues, checkSubschemas(fmt.Sprintf("%s.items[%d]", path, i), entry)...)
				}
				continue
			}
		}
		issues = append(issues, checkSubschemas(path+"."+singleKey, rawChild)...)
	}
	for _, optKey := range []string{"additionalProperties", "unevaluatedProperties", "unevaluatedItems"} {
		if rawChild, exists := obj[optKey]; exists {
			if _, isBool := rawChild.(bool); !isBool {
				issues = append(issues, checkSubschemas(path+"."+optKey, rawChild)...)
			}
		}
	}
	return issues
}
