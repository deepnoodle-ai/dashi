// Package toolname makes text safe to send as a tool or namespace name.
package toolname

import "strings"

// MaxLen is the longest tool name that every model provider accepts.
const MaxLen = 64

// Sanitize replaces each character that a provider may reject with "_".
// Letters, digits, "_", and "-" stay.
func Sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
}

// Cut returns s shortened to at most n bytes. Use it on Sanitize output,
// which is ASCII.
func Cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
