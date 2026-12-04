// SPDX-License-Identifier: Apache-2.0

package cloudid

import (
	"strings"
	"testing"
)

func TestShow(t *testing.T) {
	for _, tc := range []struct{ name, id, want string }{
		{"error code", "AuthorizationFailed", "AuthorizationFailed"},
		{"dotted service", "compute.googleapis.com", "compute.googleapis.com"},
		{"underscore and dash", "Client.Unauthorized_Operation-1", "Client.Unauthorized_Operation-1"},
		{"longest", strings.Repeat("a", MaxLength), strings.Repeat("a", MaxLength)},
		{"empty", "", "fallback"},
		{"over-long", strings.Repeat("a", MaxLength+1), "fallback"},
		{"space", "Access Denied", "fallback"},
		{"slash", "projects/p/services/compute", "fallback"},
		{"colon", "arn:aws:iam", "fallback"},
		{"line break", "Code\nnext", "fallback"},
		{"escape", "Code\x1b[2J", "fallback"},
		{"non-ASCII letter", "Códe", "fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Show(tc.id, "fallback"); got != tc.want {
				t.Errorf("Show(%q) = %q, want %q", tc.id, got, tc.want)
			}
		})
	}
}
