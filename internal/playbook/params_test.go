// SPDX-License-Identifier: Apache-2.0

package playbook

import (
	"path/filepath"
	"reflect"
	"testing"
)

// A param that its action does not read is a warning: the playbook still
// loads, and the warning names the step, the action and the param.
func TestUnreadParamsAreWarningsNotErrors(t *testing.T) {
	book := &Playbook{Name: "ladder", Target: "node", Steps: []Step{
		{Name: "drain", Action: "platform.drain", Params: map[string]string{"force": "false"}},
		{Name: "verify", Action: "verify.node_health", Params: map[string]string{"quiet_window": "30m", "diag_level": "3"}},
		{Name: "ticket", Action: "notify.ticket", Params: map[string]string{"note": "RMA", "quarantine": "true"}},
	}}
	if err := book.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want a playbook with unread params to load", err)
	}
	got := book.UnreadParams()
	want := []UnreadParam{
		{Step: "verify", Action: "verify.node_health", Param: "diag_level"},
		{Step: "verify", Action: "verify.node_health", Param: "quiet_window"},
		{Step: "ticket", Action: "notify.ticket", Param: "quarantine"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UnreadParams() = %+v, want %+v", got, want)
	}
	if text, want := got[0].String(), "step verify: action verify.node_health does not read params.diag_level, "+
		"so it has no effect. Remove it, or see the params each action reads in docs/playbook-authoring.md"; text != want {
		t.Errorf("String() = %q, want %q", text, want)
	}
}

// No file playbook the project ships carries a param that its action does not
// read.
func TestShippedFilePlaybooksReadEveryParam(t *testing.T) {
	books, err := LoadDir(filepath.Join("..", "..", "configs", "playbooks"))
	if err != nil {
		t.Fatalf("loading shipped playbooks: %v", err)
	}
	for name, book := range books {
		for _, unread := range book.UnreadParams() {
			t.Errorf("configs/playbooks %s: %s", name, unread)
		}
	}
}
