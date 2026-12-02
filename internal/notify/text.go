// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"strings"
	"unicode"
)

// PlainText returns s with every character that a terminal, a chat client or
// a pager acts on, or that hides or reorders the text around it, replaced by
// a space: control characters, the Unicode line and paragraph separators and
// the bidirectional overrides. A line break is kept when keepLines is set,
// for a value that is several lines by design. Values an operator, an agent
// or a resource names reach a notification through it.
func PlainText(s string, keepLines bool) string {
	if strings.IndexFunc(s, func(r rune) bool { return unsafeRune(r, keepLines) }) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unsafeRune(r, keepLines) {
			return ' '
		}
		return r
	}, s)
}

func unsafeRune(r rune, keepLines bool) bool {
	switch {
	case r == '\n':
		return !keepLines
	case r == unicode.ReplacementChar:
		return false
	case unicode.IsControl(r):
		return true
	case r == '\u2028', r == '\u2029':
		return true
	case r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069', r == '\u200e', r == '\u200f', r == '\u061c':
		return true
	}
	return false
}
