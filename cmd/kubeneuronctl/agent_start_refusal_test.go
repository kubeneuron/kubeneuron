// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// withoutCauses is body as an earlier controller sends it: with no cause of
// an agent that does not start.
func withoutCauses(body string) string {
	return regexp.MustCompile(`,"agent_start_refusal":"[A-Za-z]+"`).ReplaceAllString(body, "")
}

// The node list says, after the time of the agent's last report, why a
// node's agent does not start, from the cause that the controller names. A
// node from an earlier controller, which names no cause, and a cause this
// kubeneuronctl does not know print what they printed before.
func TestNodesSayWhyAnAgentDoesNotStart(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	body := `[
 {"name":"gpu-a","platform":"kubernetes","gpus":[{"uuid":"GPU-a"}],"agent_last_seen":"2026-12-02T11:59:30Z"},
 {"name":"gpu-b","platform":"kubernetes","gpus":[{"uuid":"GPU-b"}],"agent_last_seen":"2026-12-02T11:48:00Z","agent_start_refusal":"SMIMissing"},
 {"name":"gpu-c","platform":"kubernetes","agent_start_refusal":"DriverUnavailable"},
 {"name":"gpu-d","platform":"kubernetes","gpus":[{"uuid":"GPU-d"}],"agent_last_seen":"2026-12-02T11:00:00Z","agent_start_refusal":"SomethingNew"}]`
	for _, tc := range []struct{ name, body, golden string }{
		{"this controller", body, "nodes-agent-start.golden"},
		{"an earlier controller", withoutCauses(body), "nodes-earlier-controller.golden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []nodeRow
			if err := json.Unmarshal([]byte(tc.body), &rows); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			if err := printNodes(&out, rows, now); err != nil {
				t.Fatal(err)
			}
			checkGolden(t, tc.golden, []byte(out.String()))
		})
	}
	t.Run("the command", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/nodes" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, `[{"name":"gpu-c","platform":"kubernetes","agent_start_refusal":"DriverUnavailable"}]`)
		}))
		defer server.Close()
		got, err := runCommand(t, server.URL, "nodes")
		if err != nil {
			t.Fatal(err)
		}
		want := "NAME   PLATFORM    GPUS  PAUSED  AGENT LAST SEEN\n" +
			"gpu-c  kubernetes  0     false   never (agent does not start: nvidia-smi could not read the GPUs)\n"
		if got != want {
			t.Errorf("nodes output:\n%s\nwant:\n%s", got, want)
		}
	})
}

// The readiness table says, after the code of a node whose agent does not
// start, why, from the cause in its snapshot; the explanation under the table
// says it in full, with what to do, as for any decision. A node from an
// earlier controller, which names no cause, and a cause this kubeneuronctl
// does not know get no such text.
func TestReadinessSaysWhyAnAgentDoesNotStart(t *testing.T) {
	now := time.Now().UTC()
	var items []operations.Readiness
	// gpu-d is stopped by the global stop, which goes first: its decision
	// does not say that its agent does not start.
	for _, node := range []struct {
		name, cause string
		stopped     bool
	}{{"gpu-b", "SMIMissing", false}, {"gpu-c", "DriverUnavailable", false}, {"gpu-d", "SMIMissing", true}} {
		snapshot := decision.Snapshot{
			Version: decision.EvaluatorVersion, EvaluatedAt: now, Node: types.Node{Name: node.name, UID: "uid-" + node.name},
			Request: decision.Request{Class: decision.ActionObserve}, AgentStartRefusal: node.cause,
			GlobalPaused: node.stopped, EmergencyStop: node.stopped,
		}
		items = append(items, operations.Readiness{Node: node.name, Snapshot: snapshot, Decision: decision.Evaluate(snapshot)})
	}
	// A cause that a later controller may name, with its own explanation.
	newer := items[0]
	newer.Node, newer.Snapshot.AgentStartRefusal = "gpu-e", "SomethingNew"
	newer.Decision.Explanation = "the agent on this node does not start: a cause that a later controller names"
	newer.Decision.HumanSummary = "Blocked: AgentStartRefused — " + newer.Decision.Explanation
	items = append(items, newer)
	raw, err := json.Marshal(map[string][]operations.Readiness{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, `"agent_start_refusal":"SMIMissing"`) {
		t.Fatalf("the snapshot names no cause: %s", body)
	}
	// An earlier controller decides these nodes as nodes whose agent does
	// not report.
	var earlier []operations.Readiness
	for _, item := range items {
		item.Snapshot.AgentStartRefusal = ""
		item.Decision = decision.Evaluate(item.Snapshot)
		earlier = append(earlier, item)
	}
	raw, err = json.Marshal(map[string][]operations.Readiness{"items": earlier})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, body, golden string }{
		{"this controller", body, "readiness-agent-start.golden"},
		{"an earlier controller", string(raw), "readiness-agent-start-earlier.golden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/readiness" {
					http.NotFound(w, r)
					return
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			got, err := runCommand(t, server.URL, "readiness")
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, tc.golden, []byte(got))
		})
	}
}
