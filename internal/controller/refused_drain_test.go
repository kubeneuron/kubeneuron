// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// refusingDrain refuses every drain because of one pod, in the platform's words.
type refusingDrain struct {
	stackPlatform
	pod string
}

func (p *refusingDrain) Drain(context.Context, string, platform.DrainOptions) error {
	return owntext.Errorf("1 pod(s) on the node have no controller and cannot be evicted (%s)", p.pod)
}

// The pods that stopped a drain are named in the details of the history, which
// need the diagnostics permission, and nowhere else.
func TestRefusedDrainNamesThePodsInTheDetailsOnly(t *testing.T) {
	const pod = "team-a/notebook"
	c, st, notifier := walkFixture(t, false)
	c.platform = &refusingDrain{pod: pod}
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{
		"drain": {Name: "drain", Target: "node", Steps: []playbook.Step{{Name: "drain", Action: "platform.drain"}}},
	}, []playbook.Policy{{Class: types.ClassECCDBE, Playbook: "drain"}})
	if err != nil {
		t.Fatal(err)
	}
	c.SetEngine(engine)
	id := openIncidentFor(t, c, types.ClassECCDBE)
	drive(t, c, st, id, types.StateNeedsHuman)
	entries := trail(t, st, id)
	if detail := failedDetail(t, entries); !strings.Contains(detail, pod) {
		t.Errorf("the failed step's detail does not name the pod: %q", detail)
	}
	for _, e := range entries {
		if strings.Contains(e.Result, pod) {
			t.Errorf("the result of %s names the pod: %q", e.Action, e.Result)
		}
	}
	for _, e := range types.WithholdDetails(entries) {
		if strings.Contains(fmt.Sprint(e.Result, e.Params), pod) {
			t.Errorf("a reader without the diagnostics permission gets the pod: %+v", e)
		}
	}
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if len(notifier.events) == 0 {
		t.Fatal("no notification was sent")
	}
	for _, ev := range notifier.events {
		body, err := json.Marshal(webhook.Payload{Version: 1, Kind: string(ev.Kind), Message: ev.Message, Incident: ev.Incident})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), pod) {
			t.Errorf("a notification names the pod: %s", body)
		}
	}
}
