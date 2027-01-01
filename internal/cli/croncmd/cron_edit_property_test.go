//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package croncmd

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestCronEditBufferRoundTripProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		text := hegel.Draw(ht, hegel.Text())
		body, err := json.Marshal(map[string]any{"name": text, "definition": map[string]any{"value": text, "number": jsontext.Value(`9007199254740993`)}})
		if err != nil {
			ht.Fatal(err)
		}
		for _, resource := range []string{"job", "workflow"} {
			buffer := cronEditBuffer(resource, "01J00000000000000000000001", "01J00000000000000000000002", body, []string{"error: example\n// nested"})
			got, conflict := cronEditSplit(buffer)
			if !bytes.Equal(got, body) || conflict {
				ht.Fatalf("buffer changed body: %q != %q (conflict %v)", got, body, conflict)
			}
		}
	}, hegel.WithTestCases(1000))
}

func TestCronEditUnknownFieldsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		field := "extra_" + hegel.Draw(ht, hegel.Text())
		for _, resource := range []string{"job", "workflow"} {
			definition := jsontext.Value(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"git status"}]}`)
			if resource == "job" {
				definition = jsontext.Value(`{"version":1,"kind":"job","enabled":false,"trigger":{"kind":"manual"},"action":{"kind":"execute","prompt":"Inspect"},"issue":{"kind":"per-run","title":"Inspection"},"overlap":"forbid","catchup":"all"}`)
			}
			raw, err := json.Marshal(map[string]any{"name": "Inspection", "definition": definition, field: true})
			if err != nil {
				ht.Fatal(err)
			}
			if _, err := cronEditParse(resource, raw); err == nil {
				ht.Fatalf("%s accepted unknown field %q", resource, field)
			}
		}
	}, hegel.WithTestCases(1000))
}

func TestCronEditLineDiffAccountsForChangesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		// Small complete diffs only; the separate scale probe covers the
		// intentionally truncated large-document path.
		lines := hegel.Lists(hegel.Text().MaxSize(64)).MaxSize(12)
		a := hegel.Draw(ht, lines)
		b := hegel.Draw(ht, lines)
		balance := map[string]int{}
		for _, line := range a {
			balance[line]++
		}
		for _, line := range b {
			balance[line]--
		}
		diff := cronLineDiff(a, b)
		// Independent exhaustive subsequence oracle for the small LCS path.
		best := 0
		for mask := 0; mask < 1<<len(a); mask++ {
			j, matched := 0, 0
			for i, line := range a {
				if mask&(1<<i) == 0 {
					continue
				}
				for j < len(b) && b[j] != line {
					j++
				}
				if j == len(b) {
					matched = -1
					break
				}
				j++
				matched++
			}
			best = max(best, matched)
		}
		if len(diff) != len(a)+len(b)-2*best {
			ht.Fatalf("nonminimal small diff: %d lines, LCS %d", len(diff), best)
		}
		for _, line := range diff {
			switch {
			case strings.HasPrefix(line, "- "):
				balance[line[2:]]--
			case strings.HasPrefix(line, "+ "):
				balance[line[2:]]++
			default:
				ht.Fatalf("unexpected diff line %q", line)
			}
		}
		for line, remaining := range balance {
			if remaining != 0 {
				ht.Fatalf("diff lost change %q: balance %d", line, remaining)
			}
		}
	}, hegel.WithTestCases(1000))
}

func TestCronEditConflictMarkerWhitespaceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		padding := strings.Repeat(" ", hegel.Draw(ht, hegel.Integers(1, 20)))
		body, marked := cronEditSplit([]byte("// header\n//" + padding + strings.TrimPrefix(cronEditConflictMarker, "// ") + padding + "\r\n{}"))
		if !marked || string(body) != "{}" {
			ht.Fatalf("whitespace acknowledged conflict: %q, marked=%v", body, marked)
		}
	}, hegel.WithTestCases(100))
}

func TestCronEditPartialHeaderWritePreservesDraftProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		body := []byte("draft " + hegel.Draw(ht, hegel.Text()))
		path := t.TempDir() + "/draft.json"
		require.NoError(ht, os.WriteFile(path, body, 0o600))
		original := cronEditWriteTemp
		defer func() { cronEditWriteTemp = original }()
		cronEditWriteTemp = func(file *os.File, raw []byte) (int, error) {
			n, err := file.Write(raw[:len(raw)/2])
			if err != nil {
				return n, err
			}
			return n, io.ErrShortWrite
		}
		if err := writeCronEditFile(t.Context(), path, append([]byte("// recovery\n"), body...)); err == nil {
			ht.Fatal("partial header write succeeded")
		}
		got, err := os.ReadFile(path) //nolint:gosec // The draft path is inside t.TempDir.
		if err != nil || !bytes.Equal(body, got) {
			ht.Fatalf("partial header write lost draft: %q != %q (%v)", got, body, err)
		}
	}, hegel.WithTestCases(100))
}

func TestCronEditValidOpaqueRoundTripProperty(t *testing.T) {
	tokens := []string{"9007199254740993", "12345678901234567890123", "-0", "1.0", "1e0", "1E+00", "1e308", "1e-9999", "1e9999"}
	hegel.Test(t, func(ht *hegel.T) {
		text := hegel.Draw(ht, hegel.Text())
		token := hegel.Draw(ht, hegel.SampledFrom(tokens))
		options, err := json.Marshal(map[string]any{"text": text, "empty": jsontext.Value(`{}`), "values": jsontext.Value(`[null,[],{},true,` + token + `]`)})
		require.NoError(ht, err)
		for _, resource := range []string{"job", "workflow"} {
			body := cronEditValidTestBody(resource, options)
			rendered := cronEditBuffer(resource, "example", "revision", cronEditPretty(body), nil)
			stripped, _ := cronEditSplit(rendered)
			parsed, err := cronEditParse(resource, stripped)
			// Existing domain validation decodes options into float64 for its
			// portable-field checks, and rejects overflow. Edit shares that rule.
			if token == "1e9999" {
				require.Error(ht, err)
				continue
			}
			require.NoError(ht, err)
			var definition map[string]jsontext.Value
			require.NoError(ht, json.Unmarshal(parsed["definition"], &definition))
			expected, actual := jsontext.Value(options).Clone(), definition["options"].Clone()
			opts := []jsontext.Options{jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)}
			require.NoError(ht, expected.Canonicalize(opts...))
			require.NoError(ht, actual.Canonicalize(opts...))
			require.Equal(ht, expected, actual)
			normalized, err := json.Marshal(parsed)
			require.NoError(ht, err)
			second, err := cronEditParse(resource, normalized)
			require.NoError(ht, err)
			require.Equal(ht, parsed, second)
		}
	}, hegel.WithTestCases(1000))
}

func TestCronEditTrimmedNameBytesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers(0, 257))
		name := strings.Repeat("é", n/2) + strings.Repeat("a", n%2)
		for _, resource := range []string{"job", "workflow"} {
			body := cronEditTestRename(cronEditValidTestBody(resource, jsontext.Value(`{}`)), "\u2003"+name+"\u2003")
			parsed, err := cronEditParse(resource, body)
			if n == 0 || n > 256 {
				require.Error(ht, err)
				continue
			}
			require.NoError(ht, err)
			var got string
			require.NoError(ht, json.Unmarshal(parsed["name"], &got))
			require.Equal(ht, name, got)
		}
	}, hegel.WithTestCases(1000))
}
