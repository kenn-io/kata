package importlabels

import (
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercase", "Needs Review", "needs-review"},
		{"whitespace to dash", " needs\treview \nnow ", "needs-review-now"},
		{"invalid characters replaced", "Bad Label! @#$ ok", "bad-label-ok"},
		{"empty fallback", "!!!", "imported"},
		{"emoji prefix", "🐛 bug", "bug"},
		{"emoji variation selector", "❤️ bug", "bug"},
		{"non-Latin", "работа", "imported-4913b122"},
		{"unicode punctuation", "needs—review", "needs-review"},
		{"allowed punctuation preserved", "source:beads.release_1", "source:beads.release_1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Normalize(tt.in); got != tt.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeMaxHashTruncates(t *testing.T) {
	got := Normalize(strings.Repeat("x", 100))
	want := strings.Repeat("x", 55) + "-09ecb6eb"
	if got != want {
		t.Fatalf("Normalize(long) = %q, want %q", got, want)
	}
	if len(got) != 64 {
		t.Fatalf("Normalize(long) length = %d, want 64", len(got))
	}
}

func TestAppendNormalizedDeduplicates(t *testing.T) {
	seen := map[string]struct{}{}
	got := AppendNormalized([]string{"existing"}, seen,
		"Needs Review",
		"needs-review",
		"needs   review!!!",
		"Other",
	)

	want := []string{"existing", "needs-review", "other"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AppendNormalized() = %#v, want %#v", got, want)
	}
}

func TestAppendNormalizedPreservesDistinctUnicodeLabels(t *testing.T) {
	got := AppendNormalized(nil, map[string]struct{}{}, "работа", "покупки", "重要", " РАБОТА ", "Büro", "BÜRO", "Bäro", "b-ro", "b２ro", "🐛", "🎉", "два слова", "два  слова")
	if len(got) != 10 {
		t.Fatalf("want ten distinct labels, got %v", got)
	}
}

func TestNormalizeDecomposedAccents(t *testing.T) {
	if Normalize("cafe\u0301") == Normalize("cafe") {
		t.Error("accented and unaccented labels merged")
	}
	if Normalize("m\u0300") == Normalize("m") {
		t.Error("an accent with no single-character form was dropped")
	}
	if Normalize("Bu\u0308ro") != Normalize("Büro") {
		t.Error("equivalent spellings of Büro produced different labels")
	}
}

func TestNormalizeIgnoresUnicodeCase(t *testing.T) {
	for _, pair := range [][2]string{{"ΚΟΣΜΟΣ", "κοσμος"}, {"Straße", "STRASSE"}, {"Büro Straße", "BÜRO STRASSE"}} {
		if Normalize(pair[0]) != Normalize(pair[1]) {
			t.Errorf("%q and %q produced different labels", pair[0], pair[1])
		}
	}
}

func TestAppendNormalizedPreservesDottedI(t *testing.T) {
	got := AppendNormalized(nil, map[string]struct{}{}, "İş", "Iş")
	if len(got) != 2 {
		t.Fatalf("want two distinct labels, got %v", got)
	}
}
