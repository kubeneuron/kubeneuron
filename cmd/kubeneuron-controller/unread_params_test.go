// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/playbook"
)

// The controller logs one warning per unread param, with the step, the action
// and the param, and never the param's value.
func TestWarnUnreadParamsNamesTheParamNotItsValue(t *testing.T) {
	var out bytes.Buffer
	warnUnreadParams(slog.New(slog.NewJSONHandler(&out, nil)), map[string]*playbook.Playbook{
		"reboot": {Name: "reboot", Steps: []playbook.Step{
			{Name: "reboot", Action: "agent.reboot", Approval: "required"},
			{Name: "verify", Action: "verify.node_health", Params: map[string]string{"quiet_window": "a-value-nobody-logs"}},
		}},
		"rma": {Name: "rma", Steps: []playbook.Step{
			{Name: "ticket", Action: "notify.ticket", Params: map[string]string{"note": "RMA"}},
		}},
	})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("logged %d lines, want 1:\n%s", len(lines), out.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"level": "WARN",
		"msg": "step verify: action verify.node_health does not read params.quiet_window, so it has no effect. " +
			"Remove it, or see the params each action reads in docs/playbook-authoring.md",
		"playbook": "reboot", "step": "verify", "action": "verify.node_health", "param": "quiet_window",
	}
	for key, value := range want {
		if record[key] != value {
			t.Errorf("%s = %v, want %v", key, record[key], value)
		}
	}
	if strings.Contains(out.String(), "a-value-nobody-logs") {
		t.Errorf("the log carries the param's value:\n%s", out.String())
	}
}
