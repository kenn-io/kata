package similarity_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kata/internal/similarity"
)

func TestBodyPrefix(t *testing.T) {
	t.Run("short body is unchanged", func(t *testing.T) {
		assert.Equal(t, "short body", similarity.BodyPrefix("short body"))
	})

	t.Run("ASCII is limited to 500 runes", func(t *testing.T) {
		got := similarity.BodyPrefix(strings.Repeat("a", 501))
		assert.Equal(t, 500, utf8.RuneCountInString(got))
		assert.Equal(t, strings.Repeat("a", 500), got)
	})

	t.Run("multibyte text stays valid at the boundary", func(t *testing.T) {
		got := similarity.BodyPrefix(strings.Repeat("界", 501))
		assert.Equal(t, 500, utf8.RuneCountInString(got))
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, strings.Repeat("界", 500), got)
	})
}

func TestLookalikeQuery(t *testing.T) {
	prefix := strings.Repeat("界", 499) + "留"
	body := prefix + " discard-this-suffix"

	got := similarity.LookalikeQuery("  full issue title  ", body)

	assert.Contains(t, got, "full issue title")
	assert.Contains(t, got, "留")
	assert.NotContains(t, got, "discard-this-suffix")
	assert.True(t, utf8.ValidString(got))
	assert.Equal(t, "full issue title   "+prefix, got)
}

func TestLookalikeQuery_TitleIsBounded(t *testing.T) {
	title := strings.Repeat("界", 499) + "留 discard-this-suffix"

	got := similarity.LookalikeQuery(title, "")

	assert.Contains(t, got, "留")
	assert.NotContains(t, got, "discard-this-suffix")
	assert.True(t, utf8.ValidString(got))
}

const epsilon = 1e-9

type tokenizeTestCase struct {
	name string
	in   string
	want []string
}

func runTokenizeTests(t *testing.T, cases []tokenizeTestCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, similarity.Tokenize(tc.in))
		})
	}
}

func assertScore(t *testing.T, want float64, titleA, bodyA, titleB, bodyB string, msgAndArgs ...any) {
	t.Helper()
	got := similarity.Score(titleA, bodyA, titleB, bodyB)
	assert.InDelta(t, want, got, epsilon, msgAndArgs...)
}

func TestCanonical(t *testing.T) {
	// Decomposed "café" = e + combining acute (U+0065 U+0301).
	decomposed := string([]rune{'c', 'a', 'f', 'e', '́'})
	// Precomposed "café" = U+00E9.
	precomposed := string([]rune{'c', 'a', 'f', 'é'})
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"trim", "  hello  ", "hello"},
		{"collapse_internal_runs", "fix\t\nlogin   bug", "fix login bug"},
		{"preserves_case", "Fix Login Bug", "Fix Login Bug"},
		{"nfc_normalizes_combining_marks", precomposed, precomposed},
		{"nfc_normalizes_decomposed_form", decomposed, precomposed},
		{"non_ascii_whitespace_is_collapsed", "foo\u00a0bar", "foo bar"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, similarity.Canonical(tc.in))
		})
	}
}

func TestTokenize(t *testing.T) {
	runTokenizeTests(t, []tokenizeTestCase{
		{"empty", "", nil},
		{"single_word", "fix", []string{"fix"}},
		{"drops_stop_words", "the bug is in login", []string{"bug", "login"}},
		{"lowercases", "Fix Login", []string{"fix", "login"}},
		{"stems_simple_suffixes",
			"fixing crashes for testing",
			[]string{"fix", "crash", "test"}},
		{"drops_short_tokens", "a b is fix", []string{"fix"}},
		{"splits_on_punctuation", "fix-login: crash!", []string{"fix", "login", "crash"}},
	})
}

func TestJaccard(t *testing.T) {
	cases := []struct {
		name string
		a, b []string
		want float64
	}{
		{"both_empty", nil, nil, 0.0},
		{"one_empty", []string{"x"}, nil, 0.0},
		{"identical", []string{"a", "b"}, []string{"a", "b"}, 1.0},
		{"half_overlap", []string{"a", "b"}, []string{"b", "c"}, 1.0 / 3.0},
		{"dedupes_inputs", []string{"a", "a", "b"}, []string{"a", "b", "b"}, 1.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.want, similarity.Jaccard(tc.a, tc.b), epsilon)
		})
	}
}

func TestScore_WeightedSum(t *testing.T) {
	assertScore(t, 1.0,
		"fix login crash", "stack trace here",
		"fix login crash", "stack trace here")
	assertScore(t, 0.6,
		"fix login crash", "stack trace here",
		"fix login crash", "completely different body")
	assertScore(t, 0.4,
		"fix login crash", "shared body text",
		"unrelated title", "shared body text")
	assert.InDelta(t, similarity.MinTitleJaccard,
		similarity.Jaccard(similarity.Tokenize("alpha beta"), similarity.Tokenize("alpha")), epsilon)
	assertScore(t, similarity.Threshold,
		"alpha beta", "shared body text",
		"alpha", "shared body text")
	assertScore(t, 0.0,
		"alpha", "beta", "gamma", "delta")
}

func TestScore_Body500CharLimit(t *testing.T) {
	prefix := strings.Repeat("x", 500)
	assertScore(t, 1.0,
		"same", prefix+" alpha-divergent",
		"same", prefix+" beta-divergent",
		"divergence past 500 chars must not affect the score")
}

func TestScore_MissingBody(t *testing.T) {
	for _, tc := range []struct {
		name, titleA, bodyA, titleB, bodyB string
		want                               float64
	}{
		{"first empty", "fix login crash", "", "fix login crash", "stack trace here", 1},
		{"second empty", "fix login crash", "stack trace here", "fix login crash", "", 1},
		{"case differs", "fix LOGIN crash", "", "fix login crash", "", 0.6},
		{"whitespace differs", " fix\tlogin crash ", "", "fix login crash", "", 0.6},
		{"empty bounded body", "fix login crash", strings.Repeat(" ", 500) + "trace", "fix login crash", "trace", 1},
		{"punctuation only", "!!!", "", "!!!", "", 1},
		{"one-token ASCII title", "cleanup", "", "cleanup", "", 0.6},
		{"unspaced CJK title", "修复登录页面崩溃", "", "修复登录页面崩溃", "", 1},
		{"single character", "x", "", "x", "", 1},
		{"stop words only", "this is it", "", "this is it", "", 1},
		{"suffix past rune limit", strings.Repeat("界", 500) + "alpha", "", strings.Repeat("界", 500) + "beta", "", 0.6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertScore(t, tc.want, tc.titleA, tc.bodyA, tc.titleB, tc.bodyB)
		})
	}
}

func TestSameTitle(t *testing.T) {
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"case differs", "Fix login race", "fix login race", true},
		{"whitespace and trailing punctuation", " Fix\tlogin  race! ", "fix login race", true},
		{"one token", "Cleanup", "Cleanup", false},
		{"one repeated token", "fix fix", "fix fix", false},
		{"unspaced CJK sentence", "修复登录页面崩溃", "修复登录页面崩溃", true},
		{"different token sets", "fix login race", "fix login crash", false},
		{"numbered series", "migrate table 1", "migrate table 2", false},
		{"lettered series", "Rollout phase A", "Rollout phase B", false},
		{"same number", "Migrate table 1", "migrate table 1", true},
		{"version numbers", "Release widget 1.2.1", "Release widget 1.2.2", false},
		{"dates with swapped digits", "Weekly report 2026-11-12", "Weekly report 2026-12-11", false},
		{"protocol ending", "Serve docs over HTTP", "Serve docs over HTTPS", false},
		{"swapped numbers", "Upgrade postgres 17 to 18", "Upgrade postgres 18 to 17", false},
		{"swapped nouns", "Merge hub into spoke", "Merge spoke into hub", false},
		{"trailing symbol", "Port parser to C", "Port parser to C++", false},
		{"preposition differs", "Migrate issues to hub", "Migrate issues from hub", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, similarity.SameTitle(tc.a, tc.b))
		})
	}
}

func TestTitleScore(t *testing.T) {
	assert.InDelta(t, 2.0/3.0, similarity.TitleScore("fix login crash", "fix login"), epsilon)
	assert.InDelta(t, 1.0, similarity.TitleScore("!!!", "!!!"), epsilon)
	assert.InDelta(t, 0.0, similarity.TitleScore("!!!", "???"), epsilon)
	assert.InDelta(t, 1.0, similarity.TitleScore("Cleanup", "cleanup"), epsilon,
		"scored alone, a one-word title matches by itself")
	assert.InDelta(t, 0.5, similarity.TitleScore("migrate table 1", "migrate table 2"), epsilon,
		"a one-character word counts as a word of the title")
	for _, pair := range [][2]string{
		{"Release widget 1.2.1", "Release widget 1.2.2"},
		{"Weekly report 2026-11-12", "Weekly report 2026-12-11"},
		{"Serve docs over HTTP", "Serve docs over HTTPS"},
		{"Upgrade postgres 17 to 18", "Upgrade postgres 18 to 17"},
		{"Merge hub into spoke", "Merge spoke into hub"},
		{"Port parser to C", "Port parser to C++"},
		{"Migrate issues to hub", "Migrate issues from hub"},
	} {
		assert.Less(t, similarity.TitleScore(pair[0], pair[1]), similarity.Threshold,
			"distinct titles %q vs %q must score below threshold", pair[0], pair[1])
	}
}

func TestScore_Title500RuneLimit(t *testing.T) {
	prefix := strings.Repeat("x", 500)
	assertScore(t, 1.0,
		prefix+" alpha-divergent", "same body",
		prefix+" beta-divergent", "same body",
		"title divergence past 500 runes must not affect the score")
}

// TestTokenize_AllStopWordsAreFiltered guards against stopword/stem ordering
// regressions. Spec §3.7: stopword removal must come BEFORE stemming so
// "has" doesn't stem to "ha" and slip through.
func TestTokenize_AllStopWordsAreFiltered(t *testing.T) {
	stopWords := []string{
		"a", "an", "and", "are", "as", "at", "be", "by", "for", "from",
		"has", "have", "in", "is", "it", "of", "on", "or", "that", "the",
		"this", "to", "was", "were", "will", "with",
	}
	for _, w := range stopWords {
		t.Run(w, func(t *testing.T) {
			got := similarity.Tokenize(w)
			assert.Empty(t, got, "stopword %q must be filtered, got %v", w, got)
		})
	}
}

// TestTokenize_StopWordsBeforeStem verifies the spec's documented order: a
// phrase containing only stopwords (some of which would stem to nonsense
// tokens if processed in the wrong order) yields an empty token slice.
func TestTokenize_StopWordsBeforeStem(t *testing.T) {
	runTokenizeTests(t, []tokenizeTestCase{
		{"this_was_a_bug", "this was a bug", []string{"bug"}},
		{"all_stopwords_strippable", "this was has", nil},
		{"mixed_phrase", "this issue has the login crash", []string{"issue", "login", "crash"}},
	})
}

// TestTokenize_DropsSingleRuneNonASCII pins the rune-count short-token filter:
// "é" is one rune (two bytes) and must be dropped per the documented
// "shorter than 2 runes" rule, not retained because of byte length.
func TestTokenize_DropsSingleRuneNonASCII(t *testing.T) {
	runTokenizeTests(t, []tokenizeTestCase{
		{"single_nonascii_rune", "é", nil},
		{"single_ascii_letter", "a", nil},
		{"two_runes_nonascii_kept", "éé", []string{"éé"}},
	})
}
