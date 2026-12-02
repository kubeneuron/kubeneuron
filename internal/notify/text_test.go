// SPDX-License-Identifier: Apache-2.0

package notify

import "testing"

func TestPlainText(t *testing.T) {
	for _, tc := range []struct {
		in        string
		keepLines bool
		want      string
	}{
		{"node gpu-07 rebooted", false, "node gpu-07 rebooted"},
		{"Grüße, ç, ✓", false, "Grüße, ç, ✓"},
		{"a\nb", false, "a b"},
		{"a\nb", true, "a\nb"},
		{"a\r\nb", true, "a \nb"},
		{"a\tb\x00c\x1b[31md\x7f", true, "a b c [31md "},
		{"a\u2028b\u2029c", true, "a b c"},
		{"admin\u202etxt.exe", false, "admin txt.exe"},
		{"x\u2066y\u2069\u200e\u200f\u061cz", false, "x y    z"},
		{"\u0085next line", false, " next line"},
	} {
		if got := PlainText(tc.in, tc.keepLines); got != tc.want {
			t.Errorf("PlainText(%q, %v) = %q, want %q", tc.in, tc.keepLines, got, tc.want)
		}
	}
}

func TestApprovalCommandsQuoteTheirValues(t *testing.T) {
	approve, reject := ApprovalCommands("inc-2", 3, "sha256:abc")
	if approve != "kubeneuronctl approve inc-2 --round 3 --impact-digest sha256:abc" || reject != "kubeneuronctl reject inc-2 --round 3" {
		t.Fatalf("commands = %q, %q", approve, reject)
	}
	approve, reject = ApprovalCommands("inc 2; reboot", 1, "x'y")
	if approve != `kubeneuronctl approve 'inc 2; reboot' --round 1 --impact-digest 'x'\''y'` || reject != "kubeneuronctl reject 'inc 2; reboot' --round 1" {
		t.Fatalf("commands = %q, %q", approve, reject)
	}
}
