package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/pelletier/go-toml/v2/unstable"
)

// ReadDaemonConfig snapshots config.toml before a command edits it.
// A dangling symlink reads as absent, but writing through it would create its target.
func ReadDaemonConfig(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 G703 -- read the operator-selected KATA_HOME configuration
	if !errors.Is(err, os.ErrNotExist) {
		return data, err == nil, err
	}
	if _, err := os.Lstat(path); err == nil { // #nosec G703 -- inspect the same operator-selected configuration path
		return nil, false, fmt.Errorf("configuration %q is a symlink to a missing file; create its target or remove the link, then rerun", path)
	}
	return nil, false, nil
}

// RewriteTOMLKeys replaces a table's fields and removes selected key expressions,
// preserving unrelated text and comments.
func RewriteTOMLKeys(data []byte, target []string, encoded []byte, remove func([]string, *unstable.Node) bool) ([]byte, bool, error) {
	type edit struct {
		start, end int
		text       []byte
	}
	var edits []edit
	var table []string
	inserted := false
	parser := unstable.Parser{KeepComments: true}
	parser.Reset(data)
	for parser.NextExpression() {
		node := parser.Expression()
		if node.Kind == unstable.Table || node.Kind == unstable.ArrayTable {
			table = LocalTOMLKey(node)
			if len(target) > 0 && slices.Equal(table, target) && !inserted {
				key := node.Key()
				key.Next()
				end := int(key.Node().Raw.Offset)
				if n := bytes.IndexByte(data[end:], '\n'); n >= 0 {
					end += n + 1
				} else {
					end = len(data)
				}
				text := bytes.Clone(encoded)
				if end > 0 && data[end-1] != '\n' {
					text = append([]byte("\n"), text...)
				}
				edits = append(edits, edit{end, end, text})
				inserted = true
			}
		}
		if node.Kind != unstable.KeyValue {
			continue
		}
		path := append(slices.Clone(table), LocalTOMLKey(node)...)
		if !remove(path, node) {
			continue
		}
		var comments bytes.Buffer
		localTOMLComments(node.Value(), &comments)
		start := int(node.Raw.Offset)
		end := start + int(node.Raw.Length)
		if trailing := node.Next(); trailing != nil && trailing.Kind == unstable.Comment {
			commentEnd := int(trailing.Raw.Offset + trailing.Raw.Length)
			comments.Write(data[end:commentEnd])
			comments.WriteByte('\n')
			end = commentEnd
		}
		if n := bytes.IndexByte(data[end:], '\n'); n >= 0 {
			end += n + 1
		}
		start = bytes.LastIndexByte(data[:start], '\n') + 1
		edits = append(edits, edit{start, end, comments.Bytes()})
	}
	if err := parser.Error(); err != nil {
		return nil, false, fmt.Errorf("parse config text: %w", err)
	}
	var result bytes.Buffer
	position := 0
	for _, e := range edits {
		result.Write(data[position:e.start])
		result.Write(e.text)
		position = e.end
	}
	result.Write(data[position:])
	return result.Bytes(), inserted, nil
}

// LocalTOMLKey returns the parts of a dotted TOML key.
func LocalTOMLKey(node *unstable.Node) []string {
	var key []string
	it := node.Key()
	for it.Next() {
		key = append(key, string(it.Node().Data))
	}
	return key
}

func localTOMLComments(node *unstable.Node, out *bytes.Buffer) {
	if node.Kind == unstable.Comment {
		out.Write(node.Data)
		out.WriteByte('\n')
	}
	children := node.Children()
	for children.Next() {
		localTOMLComments(children.Node(), out)
	}
}
