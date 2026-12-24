// SPDX-License-Identifier: Apache-2.0

package auditrows

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Compare all three lists in both directions, including prefixes a future
// writer adds. The panel uses them for holds and repeated requests.
func TestPanelStepResultPrefixes(t *testing.T) {
	page, err := os.ReadFile("../../web/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(page), "const stepResultPrefixes = ")
	if !ok {
		t.Fatal("missing panel step result prefixes")
	}
	var got map[string][]string
	if err := json.NewDecoder(strings.NewReader(after)).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, stepResultPrefixes) {
		t.Errorf("panel step result prefixes = %q, want %q", got, stepResultPrefixes)
	}
}
