// SPDX-License-Identifier: Apache-2.0

// Package shell writes the values of a command a person is told to run.
package shell

import (
	"fmt"
	"strings"
	"unicode"
)

// Quote returns s as one argument of a command a person pastes into a
// shell: as it is when it is made only of characters no shell treats
// specially, which every incident ID KubeNeuron makes is; single-quoted
// otherwise; and in $'…' with every other character written as an escape
// when it holds a character that single quotes cannot carry visibly, or a
// backtick, which a chat code span cannot show.
func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool { return !shellSafe(r) }) < 0 {
		return s
	}
	if !strings.ContainsFunc(s, needsEscape) {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	var b strings.Builder
	b.WriteString("$'")
	for _, c := range []byte(s) {
		switch {
		case c == '\'' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x20 && c < 0x7f && c != '`':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func shellSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
		strings.ContainsRune("-_.:/@%+=,", r)
}

// needsEscape is true for a character single quotes cannot carry visibly: a
// control character and one that hides or reorders the text around it; and
// for a backtick, which a chat code span cannot show.
func needsEscape(r rune) bool {
	return r == '`' || r == '\u2028' || r == '\u2029' || unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
}
