package commands

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cli/clitest"
)

// runEmitJSON invokes EmitJSON against a fresh buffer and returns its output,
// removing the var-buf-then-String dance from each test case.
func runEmitJSON(t *testing.T, payload any) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := cli.EmitJSON(&buf, payload)
	return buf.String(), err
}

func TestResolveBody(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T) (cli.BodySources, io.Reader)
		want    string
		wantErr string
		kind    cli.ErrKind
		code    int
	}{
		{
			name: "flag wins",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Body: "hello", BodySet: true}, nil
			},
			want: "hello",
		},
		{
			name: "explicit empty is honored",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Body: "", BodySet: true}, nil
			},
			want: "",
		},
		{
			name: "from file",
			setup: func(t *testing.T) (cli.BodySources, io.Reader) {
				path := t.TempDir() + "/b.txt"
				clitest.WriteStringFile(t, path, "café\n\n")
				return cli.BodySources{File: path, FileSet: true}, nil
			},
			want: "café",
		},
		{
			name: "from stdin",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Stdin: true}, bytes.NewBufferString("from `stdin`\n\n")
			},
			want: "from `stdin`",
		},
		{
			name: "file with a UTF-8 byte order mark",
			setup: func(t *testing.T) (cli.BodySources, io.Reader) {
				path := t.TempDir() + "/b.md"
				clitest.WriteStringFile(t, path, "\ufeff# Heading\n")
				return cli.BodySources{File: path, FileSet: true}, nil
			},
			want: "# Heading",
		},
		{
			name: "stdin with a UTF-8 byte order mark",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Stdin: true}, bytes.NewBufferString("\ufeff# Heading\n")
			},
			want: "# Heading",
		},
		{
			name: "UTF-16 file",
			setup: func(t *testing.T) (cli.BodySources, io.Reader) {
				path := t.TempDir() + "/notes.md"
				clitest.WriteStringFile(t, path, "\xff\xfeA\x00")
				return cli.BodySources{File: path, FileSet: true}, nil
			},
			wantErr: "notes.md is not valid UTF-8; convert it to UTF-8 and try again",
			kind:    cli.KindValidation, code: cli.ExitValidation,
		},
		{
			name: "Latin-1 stdin",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Stdin: true}, bytes.NewBufferString("caf\xe9")
			},
			wantErr: "stdin is not valid UTF-8; convert it to UTF-8 and try again",
			kind:    cli.KindValidation, code: cli.ExitValidation,
		},
		{
			name: "Latin-1 --body flag",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Body: "caf\xe9", BodySet: true}, nil
			},
			wantErr: "--body is not valid UTF-8; convert it to UTF-8 and try again",
			kind:    cli.KindValidation, code: cli.ExitValidation,
		},
		{
			name: "two sources is error",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Body: "x", BodySet: true, Stdin: true}, nil
			},
			wantErr: "exactly one",
			kind:    cli.KindUsage, code: cli.ExitUsage,
		},
		{
			// An explicit `--body ""` together with `--body-stdin` is still a
			// conflict — the previous (count by non-empty value) implementation
			// missed this case.
			name: "two sources with empty body is error",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Body: "", BodySet: true, Stdin: true}, nil
			},
			wantErr: "exactly one",
			kind:    cli.KindUsage, code: cli.ExitUsage,
		},
		{
			name: "file read failure",
			setup: func(t *testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{File: t.TempDir() + "/missing", FileSet: true}, nil
			},
			wantErr: "read ",
			kind:    cli.KindValidation, code: cli.ExitValidation,
		},
		{
			name: "stdin read failure",
			setup: func(*testing.T) (cli.BodySources, io.Reader) {
				return cli.BodySources{Stdin: true}, iotest.ErrReader(errors.New("failed"))
			},
			wantErr: "read stdin: failed",
			kind:    cli.KindValidation, code: cli.ExitValidation,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sources, stdin := tc.setup(t)
			got, err := cli.ResolveBody(sources, stdin)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				ce := clitest.RequireCLIError(t, err, tc.code)
				assert.Equal(t, tc.kind, ce.Kind)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestResolveActor_Precedence(t *testing.T) {
	t.Run("flag wins", func(t *testing.T) {
		t.Setenv("KATA_AUTHOR", "env-shouldnt-win")
		t.Setenv("USER", "user-shouldnt-win")
		got, src := cli.ResolveActor(t.Context(), "flag-actor", func(context.Context) (string, error) { return "git-shouldnt-win", nil })
		assert.Equal(t, "flag-actor", got)
		assert.Equal(t, "flag", src)
	})
	t.Run("env wins when no flag", func(t *testing.T) {
		t.Setenv("KATA_AUTHOR", "env-actor")
		t.Setenv("USER", "user-shouldnt-win")
		got, src := cli.ResolveActor(t.Context(), "", func(context.Context) (string, error) { return "git-shouldnt-win", nil })
		assert.Equal(t, "env-actor", got)
		assert.Equal(t, "env", src)
	})
	t.Run("user wins when no flag or KATA_AUTHOR", func(t *testing.T) {
		t.Setenv("KATA_AUTHOR", "")
		t.Setenv("USER", "loginname")
		got, src := cli.ResolveActor(t.Context(), "", func(context.Context) (string, error) { return "git-shouldnt-win", nil })
		assert.Equal(t, "loginname", got)
		assert.Equal(t, "user", src)
	})
	t.Run("git wins when no flag, no env, no $USER", func(t *testing.T) {
		t.Setenv("KATA_AUTHOR", "")
		t.Setenv("USER", "")
		got, src := cli.ResolveActor(t.Context(), "", func(context.Context) (string, error) { return "git-user", nil })
		assert.Equal(t, "git-user", got)
		assert.Equal(t, "git", src)
	})
	t.Run("fallback when nothing else", func(t *testing.T) {
		t.Setenv("KATA_AUTHOR", "")
		t.Setenv("USER", "")
		got, src := cli.ResolveActor(t.Context(), "", func(context.Context) (string, error) { return "", nil })
		assert.Equal(t, "anonymous", got)
		assert.Equal(t, "fallback", src)
	})
}

func TestEmitJSON_AddsAPIVersion(t *testing.T) {
	out, err := runEmitJSON(t, map[string]string{"x": "y"})
	require.NoError(t, err)
	assert.Contains(t, out, `"kata_api_version":1`)
	assert.Contains(t, out, `"x":"y"`)
	assert.True(t, strings.HasSuffix(out, "\n"))
}

func TestEmitJSON_EscapesHiddenCharactersOnATerminal(t *testing.T) {
	const text = "a\u009b2Jb\u202ec می\u200cشود\U000e0067"
	clitest.ResetFlags(t)
	clitest.StubIsTTY(t, true)
	for _, mode := range []cli.OutputMode{cli.OutputHuman, cli.OutputAgent, cli.OutputJSON} {
		cli.Flags.Mode = mode
		path := filepath.Join(t.TempDir(), "terminal")
		terminal, err := os.Create(path) //nolint:gosec // G304: the test's own temp file.
		require.NoError(t, err)
		require.NoError(t, cli.EmitJSON(terminal, map[string]string{"text": text}))
		require.NoError(t, terminal.Close())
		raw, err := os.ReadFile(path) //nolint:gosec // G304: the test's own temp file.
		require.NoError(t, err)
		if mode != cli.OutputJSON {
			assert.Contains(t, string(raw), `a\u009b2Jb\u202ec می\u200cشود\udb40\udc67`)
		} else {
			assert.Contains(t, string(raw), text, "--json stays as written")
		}
		var got struct {
			Text string `json:"text"`
		}
		require.NoError(t, json.Unmarshal(raw, &got))
		assert.Equal(t, text, got.Text)
	}
}

func TestEmitJSON_EmptyObject(t *testing.T) {
	out, err := runEmitJSON(t, struct{}{})
	require.NoError(t, err)
	assert.Equal(t, "{\"kata_api_version\":1}\n", out)
}

func TestEmitJSON_RejectsNonObject(t *testing.T) {
	_, err := runEmitJSON(t, "scalar")
	require.Error(t, err)
	_, err = runEmitJSON(t, []int{1, 2, 3})
	require.Error(t, err)
	_, err = runEmitJSON(t, nil)
	require.Error(t, err)
}

func TestEmitJSON_RejectsReservedKey(t *testing.T) {
	_, err := runEmitJSON(t, map[string]any{"kata_api_version": "evil"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kata_api_version")
}

// A payload whose key is unicode-escaped must still be rejected. JSON
// permits "\uXXXX" escapes inside string content, so a payload like
// {"kata_api_version":"evil"} decodes to {"kata_api_version":"evil"}
// while the raw bytes do not contain the literal reserved key. A simple
// bytes.Contains(`"kata_api_version"`) guard would have let this slip
// through and produced a duplicate-keyed envelope downstream.
func TestEmitJSON_RejectsEscapedReservedKey(t *testing.T) {
	// Build the escape sequence explicitly — backtick raw strings interpret
	// the bytes literally, but writing `k` here avoids any rendering
	// ambiguity in the source file.
	payload := jsontext.Value([]byte(`{"\u006bata_api_version":"evil"}`))
	require.NotContains(t, string(payload), `"kata_api_version"`,
		"test fixture itself must contain the escape, not the literal key")
	_, err := runEmitJSON(t, payload)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kata_api_version")
}
