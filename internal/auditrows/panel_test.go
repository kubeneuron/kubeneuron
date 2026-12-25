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
	literal := func(name string, into any) {
		t.Helper()
		_, after, ok := strings.Cut(string(page), "const "+name+" = ")
		if !ok {
			t.Fatalf("missing panel %s", name)
		}
		if err := json.NewDecoder(strings.NewReader(after)).Decode(into); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var got map[string][]string
	literal("stepResultPrefixes", &got)
	if !reflect.DeepEqual(got, stepResultPrefixes) {
		t.Errorf("panel step result prefixes = %q, want %q", got, stepResultPrefixes)
	}
	var vote struct {
		Actions           []string
		Controller, Round string
	}
	literal("approvalVoteRule", &vote)
	if want := []string{votePrefix + approved, votePrefix + rejected}; !reflect.DeepEqual(vote.Actions, want) ||
		vote.Controller != controllerActor || vote.Round != ApprovalRoundParam {
		t.Errorf("panel vote rule = %+v", vote)
	}
	var settled struct{ Action, Param string }
	literal("settledRowRule", &settled)
	if settled.Action != SettledAction || settled.Param != settledParam {
		t.Errorf("panel settlement rule = %+v", settled)
	}
}
