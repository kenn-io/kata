package pgstore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch"
)

// Contract: kata_fold folds the Latin, Greek, Cyrillic, Armenian, and
// full-width blocks as textmatch.Fold does, so both backends match the same text.
func TestKataFoldMatchesGoFold(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	// Characters the two fold differently, none of them in ordinary text:
	// apostrophe and half-ring letters, a lone iota subscript, and letters
	// added after PostgreSQL 17's Unicode version.
	differences := map[rune]bool{
		0x0149: true, 0x0345: true, 0x1c89: true, 0x1e9a: true, 0xa7cb: true, 0xa7cc: true,
		0xa7ce: true, 0xa7d2: true, 0xa7d4: true, 0xa7da: true, 0xa7dc: true,
	}
	for _, block := range [][2]rune{
		{0x0001, 0x058f}, {0x1c80, 0x1c8f}, {0x1d00, 0x1fff}, {0x2100, 0x214f}, {0x2c60, 0x2c7f},
		{0xa640, 0xa7ff}, {0xab30, 0xab6f}, {0xfb00, 0xfb06}, {0xfb13, 0xfb17}, {0xff00, 0xff65},
	} {
		rows, err := store.QueryContext(ctx, `SELECT code, kata_fold(chr(code)), kata_fold('a' || chr(code))
			FROM generate_series($1::int, $2::int) AS code`, block[0], block[1])
		require.NoError(t, err)
		for rows.Next() {
			var r rune
			var alone, after string
			require.NoError(t, rows.Scan(&r, &alone, &after))
			same := alone == textmatch.Fold(string(r)) && after == textmatch.Fold("a"+string(r))
			if !same && !differences[r] {
				t.Errorf("U+%04X %q: kata_fold %q and %q, Fold %q and %q",
					r, r, alone, after, textmatch.Fold(string(r)), textmatch.Fold("a"+string(r)))
			}
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}
}

// Contract: U+0308 is dropped after U+0435 wherever it lands among that
// letter's marks, as textmatch.Fold does.
func TestKataFoldDropsDiaeresisAmongOtherMarks(t *testing.T) {
	ParallelTestSlot(t)
	ctx := t.Context()
	store := openUIStore(t)
	for _, text := range []string{
		"\u0451\u0323", "\u0401\u0323", "\u0435\u0301\u0308", "\u0435\u0308\u0308", "\u0435\u0483\u0308",
	} {
		var folded string
		require.NoError(t, store.QueryRowContext(ctx, `SELECT kata_fold($1)`, text).Scan(&folded))
		require.Equal(t, textmatch.Fold(text), folded, "%+q", text)
	}
}
