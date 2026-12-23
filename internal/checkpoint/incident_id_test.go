// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func TestIsIncidentID(t *testing.T) {
	// The controller makes IDs of this form: <class>-<node>-<8 hex digits>.
	longest := strings.Repeat("c", types.MaxClassLength) + "-" + strings.Repeat("n", 253) + "-0123abcd"
	for _, id := range []string{"ecc-dbe-gpu-node-1.example.internal-0123abcd", "XID_79.x-n1-0123abcd", "a", longest} {
		if !IsIncidentID(id) {
			t.Errorf("%q is refused", id)
		}
	}
	for name, id := range map[string]string{
		"empty": "", "one character too long": longest + "x", "very long": strings.Repeat("a", 200_000),
		"line break": "inc-1\nlevel=ERROR", "line break at the end": "inc-1\n", "escape": "inc-1\x1b[2J", "NUL": "inc-1\x00",
		"space": "inc 1", "slash": "cr-1/inc-1", "not ASCII": "inc-é", "not UTF-8": "inc-\xff",
	} {
		if IsIncidentID(id) {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMayBeStoredIncidentID(t *testing.T) {
	longest := strings.Repeat("a", 4096)
	for _, id := range []string{"ecc-dbe-n1-0123abcd", "my class-n1-0123abcd", "a/b\nc-é-n1-0123abcd", longest} {
		if !MayBeStoredIncidentID(id) {
			t.Errorf("%.40q is refused", id)
		}
	}
	for name, id := range map[string]string{
		"empty": "", "one character too long": longest + "a", "NUL": "inc-1\x00", "not UTF-8": "inc-\xff",
	} {
		if MayBeStoredIncidentID(id) {
			t.Errorf("%s: accepted", name)
		}
	}
}
