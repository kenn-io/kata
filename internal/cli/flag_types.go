package cli

import (
	"strings"
)

// OptionalString omits an empty flag from the request body.
func OptionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// IssueRefHelp describes the accepted issue references.
const IssueRefHelp = "ref: short_id (abc4), qualified short_id (kata#abc4), or full ULID"

// RefSliceValue is a pflag.Value implementation backing a []string of
// issue refs. It mirrors pflag's StringSlice behavior (comma-split,
// append on each --flag call) but reports its Type() as "ref" instead
// of "strings", so `--help` reads `--blocks ref` not `--blocks strings`.
//
// Issue refs are short_id values, qualified short_id values, or full ULIDs.
// None of those forms can contain a comma, so the comma-split behavior is safe.
type RefSliceValue struct {
	target *[]string
	// changed records whether Set has been called at least once.
	// pflag uses this to distinguish "user passed --flag once" (replace
	// the default) from "user passed --flag again" (append). We
	// replicate the semantics so a user passing `--blocks 5` doesn't
	// accidentally inherit a stale default.
	changed bool
}

// NewRefSliceValue returns a flag value that writes to target.
func NewRefSliceValue(target *[]string) *RefSliceValue {
	return &RefSliceValue{target: target}
}

func (v *RefSliceValue) String() string {
	if v == nil || v.target == nil {
		return ""
	}
	return strings.Join(*v.target, ",")
}

// Set adds the comma-separated references in s.
func (v *RefSliceValue) Set(s string) error {
	parts := SplitRefList(s)
	if !v.changed {
		*v.target = append((*v.target)[:0], parts...)
		v.changed = true
	} else {
		*v.target = append(*v.target, parts...)
	}
	return nil
}

// Type names the flag's type in help.
func (v *RefSliceValue) Type() string { return "ref" }

// SplitRefList splits a comma-separated ref list, trimming surrounding
// whitespace on each entry. Empty entries are PRESERVED so the
// downstream resolver can reject them with the standard
// "<flag> must not be empty" error — silently dropping them would
// let `--blocks ,` succeed with no link applied, and a mixed
// `kata edit 1 --title T --blocks ,` would land the title change
// while quietly discarding the malformed relationship operand.
func SplitRefList(s string) []string {
	if s == "" {
		// Preserve the empty literal so the resolver fires its
		// "must not be empty" validation instead of silently
		// accepting nothing.
		return []string{""}
	}
	raw := strings.Split(s, ",")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}
