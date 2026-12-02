// SPDX-License-Identifier: Apache-2.0

package shell

import "testing"

func TestQuote(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"ecc-dbe-n1-abcd", "ecc-dbe-n1-abcd"},
		{"sha256:0f1e", "sha256:0f1e"},
		{"", "''"},
		{"a b", "'a b'"},
		{"x; rm -rf ~", "'x; rm -rf ~'"},
		{"$(id)", "'$(id)'"},
		{"`id`", `$'\x60id\x60'`},
		{"it's", `'it'\''s'`},
		{"a\nb", `$'a\x0ab'`},
		{"it's\x1b[2J", `$'it\'s\x1b[2J'`},
		{`back\slash` + "\t", `$'back\\slash\x09'`},
		{"nöde", "'nöde'"},
		{"é\u202e", `$'\xc3\xa9\xe2\x80\xae'`},
	} {
		if got := Quote(tc.in); got != tc.want {
			t.Errorf("Quote(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}
