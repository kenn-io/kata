package importlabels

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"go.kenn.io/kata/internal/lazyre"
)

var (
	invalidChar  = lazyre.New(`[^a-z0-9._:-]+`)
	repeatedDash = lazyre.New(`-+`)
)

// Normalize converts an external label into kata's import label alphabet.
func Normalize(s string) string {
	return NormalizeMax(s, 64)
}

// NormalizeMax converts an external label into kata's import label alphabet
// and bounds it to maxLen bytes.
func NormalizeMax(s string, maxLen int) string {
	s = norm.NFC.String(strings.TrimSpace(s))
	normalized := strings.Join(strings.Fields(strings.ToLower(s)), "-")
	normalized = invalidChar.ReplaceAllString(normalized, "-")
	normalized = repeatedDash.ReplaceAllString(normalized, "-")
	normalized = strings.Trim(normalized, "-._:")
	lostName := strings.ContainsFunc(s, func(r rune) bool {
		accent := unicode.Is(unicode.Mn, r) && !unicode.Is(unicode.Variation_Selector, r)
		return r > unicode.MaxASCII && (normalized == "" || unicode.IsLetter(r) || unicode.IsNumber(r) || accent)
	})
	if normalized == "" {
		normalized = "imported"
	}
	digestInput := normalized
	if lostName {
		digestInput = cases.Fold().String(strings.Join(strings.Fields(s), " "))
	} else if len(normalized) <= maxLen {
		return normalized
	}
	sum := sha256.Sum256([]byte(digestInput))
	suffix := hex.EncodeToString(sum[:])[:8]
	prefixLen := maxLen - len(suffix) - 1
	if prefixLen < 1 {
		return suffix[:maxLen]
	}
	prefix := strings.TrimRight(normalized[:min(prefixLen, len(normalized))], "-._:")
	if prefix == "" {
		prefix = "imported"
	}
	return prefix + "-" + suffix
}

// AppendNormalized appends normalized labels that have not already been seen.
func AppendNormalized(out []string, seen map[string]struct{}, labels ...string) []string {
	for _, label := range labels {
		normalized := Normalize(label)
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out
}
