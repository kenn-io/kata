// Package lazyre compiles package-level regular expressions on first use, so
// processes that never touch them do not pay for compilation during package
// initialisation.
package lazyre

import (
	"regexp"
	"sync"
)

// Regexp is a regexp.Regexp that compiles its pattern on first use.
type Regexp struct {
	once sync.Once
	src  string
	re   *regexp.Regexp
}

// New returns a Regexp for src. Like regexp.MustCompile, it panics on first
// use if src is not a valid expression.
func New(src string) *Regexp { return &Regexp{src: src} }

func (r *Regexp) get() *regexp.Regexp {
	r.once.Do(func() { r.re = regexp.MustCompile(r.src) })
	return r.re
}

// MatchString reports whether s contains a match.
func (r *Regexp) MatchString(s string) bool { return r.get().MatchString(s) }

// FindStringSubmatch returns the leftmost match and its submatches.
func (r *Regexp) FindStringSubmatch(s string) []string { return r.get().FindStringSubmatch(s) }

// FindAllStringSubmatch returns all matches with their submatches, up to n.
func (r *Regexp) FindAllStringSubmatch(s string, n int) [][]string {
	return r.get().FindAllStringSubmatch(s, n)
}

// ReplaceAllString replaces every match in src with repl.
func (r *Regexp) ReplaceAllString(src, repl string) string {
	return r.get().ReplaceAllString(src, repl)
}
