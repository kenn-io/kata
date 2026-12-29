//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package connector

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"hegel.dev/go/hegel"
)

// Arbitrary bytes exercise the acceptance and rejection directions of the
// portable text contract, including invalid UTF-8 and NUL.
func TestPortableTextValidationProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		text := string(hegel.Draw(ht, hegel.Binary(0, -1)))
		valid := utf8.ValidString(text) && !strings.ContainsRune(text, '\x00')
		for _, value := range []FieldValue{{Kind: "string", Value: text}, {Kind: "string_set", Values: []string{text}}} {
			err := ValidateFieldValue(value)
			if (err == nil) != valid {
				ht.Fatalf("validation(%#v) = %v, want valid=%v", value, err, valid)
			}
		}
	})
}

func TestCanonicalizeSetMembershipProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		input := hegel.Draw(ht, hegel.Lists(hegel.Text()))
		members := map[string]bool{}
		valid := true
		for _, text := range input {
			members[text] = true
			if strings.ContainsRune(text, '\x00') {
				valid = false
			}
		}
		got, err := CanonicalizeFieldValue(FieldValue{Kind: "string_set", Values: input})
		if !valid {
			if err == nil {
				ht.Fatal("accepted NUL set member")
			}
			return
		}
		if err != nil {
			ht.Fatalf("rejected text set: %v", err)
		}
		if len(got.Values) != len(members) {
			ht.Fatalf("got %d members, want %d", len(got.Values), len(members))
		}
		for i, text := range got.Values {
			if !members[text] || (i > 0 && got.Values[i-1] >= text) {
				ht.Fatalf("noncanonical or altered set: %#v", got.Values)
			}
		}
	})
}

func TestCanonicalizeSetIdempotenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		value := FieldValue{Kind: "string_set", Values: hegel.Draw(ht, hegel.Lists(hegel.Text()))}
		first, err := CanonicalizeFieldValue(value)
		if err != nil {
			for _, text := range value.Values {
				if strings.ContainsRune(text, '\x00') {
					return
				}
			}
			ht.Fatalf("rejected valid set before idempotence check: %v", err)
		}
		second, err := CanonicalizeFieldValue(first)
		if err != nil || !reflect.DeepEqual(first, second) {
			ht.Fatalf("canonicalization changed canonical value: first=%#v second=%#v err=%v", first, second, err)
		}
	})
}
