package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kit/atomicfile"
)

// readDaemonConfig snapshots config.toml before a command edits it.
// A dangling symlink reads as absent, but writing through it would create its target.
func readDaemonConfig(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304 G703 -- read the operator-selected KATA_HOME configuration
	if !errors.Is(err, os.ErrNotExist) {
		return data, err == nil, err
	}
	if _, err := os.Lstat(path); err == nil { // #nosec G703 -- inspect the same operator-selected configuration path
		return nil, false, fmt.Errorf("configuration %q is a symlink to a missing file; create its target or remove the link, then rerun", path)
	}
	return nil, false, nil
}

type configWriteError struct{ error }

func (e configWriteError) Unwrap() error { return e.error }

// writeConfigSnapshot refuses a changed config before atomically replacing it.
func writeConfigSnapshot(path string, original []byte, existed bool, proposed []byte) error {
	latest, latestExists, err := readDaemonConfig(path)
	if err != nil {
		return fmt.Errorf("read configuration before writing: %w", err)
	}
	if latestExists != existed || !bytes.Equal(latest, original) {
		return fmt.Errorf("configuration %q changed; try again", path)
	}
	if bytes.Equal(original, proposed) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return configWriteError{err}
	}
	if err := atomicfile.WriteFile(path, proposed, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink()); err != nil {
		return configWriteError{err}
	}
	return nil
}

// restoreConfigSnapshot preserves changes made after the proposed config was written.
func restoreConfigSnapshot(path string, original []byte, existed bool, proposed []byte) (bool, error) {
	if bytes.Equal(original, proposed) {
		return false, nil
	}
	latest, latestExists, err := readDaemonConfig(path)
	if err != nil {
		return false, err
	}
	if !latestExists || !bytes.Equal(latest, proposed) {
		return false, nil
	}
	if existed {
		err = atomicfile.WriteFile(path, original, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink())
	} else {
		err = os.Remove(path)
	}
	return err == nil, err
}

// writeDaemonConfigAndRestart replaces the snapshot readDaemonConfig returned with proposed and restarts
// this home's running daemons. It refuses when the file changed since the snapshot, and restores the
// snapshot when a restart fails.
func writeDaemonConfigAndRestart(ctx context.Context, stderr io.Writer, path string, original []byte, originalExists bool, proposed []byte) error {
	if err := requireUnmanagedCurrentDaemon(ctx); err != nil {
		return err
	}
	var proposedPolicy struct {
		Mode string `toml:"socket_activation"`
	}
	if _, err := toml.Decode(string(proposed), &proposedPolicy); err != nil {
		return err
	}
	if err := config.ValidateSocketActivation(proposedPolicy.Mode); err != nil {
		return err
	}
	if proposedPolicy.Mode != "" {
		return config.SocketActivationControlError(proposedPolicy.Mode)
	}
	ns, err := daemonruntime.NewNamespace()
	if err != nil {
		return err
	}
	running, release, err := lockLiveDaemons(ctx, ns, stderr)
	if err != nil {
		return err
	}
	defer release()
	if err := requireRestartable(running); err != nil {
		return err
	}
	if err := writeConfigSnapshot(path, original, originalExists, proposed); err != nil {
		return err
	}
	if _, _, err := restartRunningDaemons(ctx, ns, running, nil); err != nil {
		restored, restoreErr := restoreConfigSnapshot(path, original, originalExists, proposed)
		if restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		if restored {
			return fmt.Errorf("%w; configuration restored", err)
		}
		return err
	}
	_, err = fmt.Fprintln(stderr, "Service environment settings can override this configuration.")
	return err
}

// rewriteTOMLKeys replaces a table's fields and removes selected key expressions,
// preserving unrelated text and comments.
func rewriteTOMLKeys(data []byte, target []string, encoded []byte, remove func([]string, *unstable.Node) bool) ([]byte, bool, error) {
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
			table = localTOMLKey(node)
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
		path := append(slices.Clone(table), localTOMLKey(node)...)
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
