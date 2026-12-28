// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func runCommand(t *testing.T, server string, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("server", server, "")
	root.PersistentFlags().String("token", "test-token", "")
	root.PersistentFlags().String("token-file", "", "")
	root.AddCommand(cmdPools(), cmdStatus(), cmdNodes(), cmdIncidents(), cmdApprove(), cmdReject(), cmdAcknowledge(), cmdResolve(), cmdRemediate(), cmdPause(), cmdResume(), cmdReadiness())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestIncidentsListAndApprove(t *testing.T) {
	var approved struct {
		Actor string `json:"actor"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode([]*types.Incident{{
				ID: "ecc-dbe-n1-abc", State: types.StateAwaitingApproval,
				Class: types.ClassECCDBE, Target: types.Target{Node: "n1", GPUUUID: "GPU-1"},
				Playbook: "drain-and-reset", SignalSeen: 2,
			}})
		case r.Method == "POST" && r.URL.Path == "/api/v1/incidents/ecc-dbe-n1-abc/approve":
			_ = json.NewDecoder(r.Body).Decode(&approved)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	out, err := runCommand(t, server.URL, "incidents", "--state", "awaiting_approval")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ecc-dbe-n1-abc") || !strings.Contains(out, "drain-and-reset") {
		t.Fatalf("incidents output = %q", out)
	}

	out, err = runCommand(t, server.URL, "approve", "ecc-dbe-n1-abc", "--actor", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if approved.Actor != "alice" {
		t.Fatalf("approved actor = %q", approved.Actor)
	}
	if out != "approve: ecc-dbe-n1-abc\nApproval recorded. The controller will check the step again before it runs it.\n" {
		t.Fatalf("approve output = %q", out)
	}
}

func TestUnauthorizedGivesActionableError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "operator authentication failed", http.StatusUnauthorized)
	}))
	defer server.Close()

	_, err := runCommand(t, server.URL, "nodes")
	if err == nil || !strings.Contains(err.Error(), "KUBENEURONCTL_TOKEN") {
		t.Fatalf("err = %v, want hint about token configuration", err)
	}
}

func TestSuccessorLinesShowTheOverlap(t *testing.T) {
	ready := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	ended := ready.Add(25 * time.Minute)
	s := &types.SuccessorRecord{Node: "gpu-7", NodeUID: "uid", ReadyAt: &ready, EndedAt: &ended, Outcome: types.SuccessorReplaced}
	s.Operation, s.Pool, s.Phase = "inc-a0", "train", cloud.SuccessorCreated
	got := strings.Join(successorLines(s, ready.Add(time.Hour), nil), "\n")
	for _, want := range []string{"gpu-7 in pool train", "replaced", "two nodes ran for 25m0s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("successor lines %q lack %q", got, want)
		}
	}
	if successorLines(nil, ready, nil) != nil {
		t.Fatal("no successor, no lines")
	}
}

// incidents show says whether the notice of a hand-over whose incident had
// ended was sent, and prints no such line for an incident without one.
func TestIncidentShowPrintsTheRemoveFirstNotice(t *testing.T) {
	record := &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, NoticeState: types.SuccessorNoticePending}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "inc", State: types.StateExpired, RemoveFirst: record}})
	}))
	defer server.Close()
	for state, want := range map[string]int{types.SuccessorNoticePending: 1, "": 0} {
		record.NoticeState = state
		out, err := runCommand(t, server.URL, "incidents", "show", "inc")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(out, "\nnotice:    remove-first hand-over, pending\n") != want || strings.Count(out, "notice:") != want {
			t.Fatalf("notice state %q:\n%s", state, out)
		}
	}
}

// A notification points to incidents show --details for what it leaves out:
// the plain show prints the record's own sentences and says that text was
// left out and how to read it; --details reads the diagnostics route and
// prints the full error the audit keeps.
func TestIncidentShowPrintsTheCauseANotificationLeavesOut(t *testing.T) {
	const cause = "operation on aws:///us-east-1a/i-0abc failed: the replacement needs an operator"
	s := &types.SuccessorRecord{Node: "gpu-7", Outcome: types.SuccessorHandedOver, Reason: "the replacement was handed to an operator: the cloud left the replacement in a state that KubeNeuron does not change on its own"}
	s.Operation, s.Pool = "inc-a0", "train"
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		audit := []types.AuditEntry{
			{Action: "escalate", Result: "step replace failed; escalating a -> b (attempt 1)", Params: map[string]string{types.AuditDetailParam: "step replace failed: " + cause}},
			{Action: "successor-" + types.SuccessorHandedOver, Result: "operation inc-a0 ended needs-operator: the replacement was handed to an operator", Params: map[string]string{types.AuditDetailParam: cause}},
		}
		if !strings.HasSuffix(r.URL.Path, "/diagnostics") {
			audit = nil
			for _, e := range types.WithholdDetails([]*types.AuditEntry{
				{Action: "escalate", Result: "step replace failed; escalating a -> b (attempt 1)", Params: map[string]string{types.AuditDetailParam: "step replace failed: " + cause}},
				{Action: "successor-" + types.SuccessorHandedOver, Result: "operation inc-a0 ended needs-operator: the replacement was handed to an operator", Params: map[string]string{types.AuditDetailParam: cause}},
			}) {
				audit = append(audit, *e)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "inc", State: types.StateNeedsHuman, Successor: s}, "audit": audit})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "inc")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "why:       "+s.Reason) || strings.Contains(out, cause) ||
		!strings.Contains(out, "kubeneuronctl incidents show inc --details") || !strings.Contains(out, "kubeneurons/diagnostics") {
		t.Fatalf("incidents show:\n%s", out)
	}
	out, err = runCommand(t, server.URL, "incidents", "show", "inc", "--details")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, cause) != 2 || strings.Contains(out, "--details") {
		t.Fatalf("incidents show --details:\n%s", out)
	}
	if len(paths) != 2 || paths[0] != "/api/v1/incidents/inc" || paths[1] != "/api/v1/incidents/inc/diagnostics" {
		t.Fatalf("paths = %v", paths)
	}
}

// Without the diagnostics right, --details names the rule to grant.
func TestIncidentShowDetailsRefusedNamesTheRule(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "operator authorization failed: reading an incident's details needs "+httpapi.DiagnosticsRuleHint, http.StatusForbidden)
	}))
	defer server.Close()
	_, err := runCommand(t, server.URL, "incidents", "show", "inc", "--details")
	if err == nil || !strings.Contains(err.Error(), `resources: ["kubeneurons/diagnostics"]`) {
		t.Fatalf("err = %v", err)
	}
}

// The controller cannot tell a node that was deleted from one that never
// existed, such as the quickstart's, and a node-scoped incident has no GPU
// to show.
func TestIncidentShowNodeNotFoundInTheCluster(t *testing.T) {
	for _, tc := range []struct {
		target types.Target
		gpu    string
	}{
		{types.Target{Node: "quickstart-demo"}, ""},
		{types.Target{Node: "gpu-node-1", GPUUUID: "GPU-1"}, "gpu:       GPU-1\n"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"incident": types.Incident{ID: "inc-1", State: types.StateObserving, Class: types.ClassXIDApp, Target: tc.target,
					Playbook: "observe", OpenedAt: time.Date(2026, 11, 20, 15, 40, 0, 0, time.UTC)},
				"node_conditions_unavailable": "NodeNotFound",
			})
		}))
		out, err := runCommand(t, server.URL, "incidents", "show", "inc-1")
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := "id:        inc-1\nstate:     OBSERVING\nclass:     xid-app\nnode:      " + tc.target.Node + "\n" + tc.gpu + "playbook:  observe"
		if !strings.HasPrefix(out, want) || !strings.Contains(out, "\nNode conditions: node not found in the cluster\n") {
			t.Fatalf("incidents show:\n%s\nwant it to start with:\n%s", out, want)
		}
	}
}

// An incident a metric alert opened names that alert under the time it
// opened, read from the open entry of its trail; one the agent opened names
// none, whatever entries came after. A playbook step can be called open too.
func TestIncidentShowNamesTheAlertThatOpenedIt(t *testing.T) {
	const opened = "opened:    2026-11-20T15:40:00Z\n"
	for _, tc := range []struct {
		open map[string]string
		want string
	}{
		{map[string]string{"alertname": "GpuDoubleBitEccAggregate", "summary": "Aggregate DBE count high on n1 GPU 3"},
			opened + "opened by: alert GpuDoubleBitEccAggregate\n"},
		{map[string]string{"xid": "48"}, opened},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"incident": types.Incident{ID: "inc-1", State: types.StateAwaitingApproval, Class: types.ClassECCDBE,
					Target: types.Target{Node: "n1", GPUUUID: "GPU-1"}, OpenedAt: time.Date(2026, 11, 20, 15, 40, 0, 0, time.UTC)},
				"audit": []types.AuditEntry{
					{Action: "open", FromState: types.StateEvaluating, ToState: types.StateExecuting, Actor: "system",
						Result: "executing platform.drain", Params: map[string]string{"alertname": "of a step"}},
					{Action: "open", Params: tc.open},
					{Action: "node-health-signal", Params: map[string]string{"alertname": "GpuDoubleBitEccVolatile"}},
				},
			})
		}))
		out, err := runCommand(t, server.URL, "incidents", "show", "inc-1")
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(out, "audit trail:")
		if !strings.Contains(header, tc.want) || strings.Count(header, "opened by:") != strings.Count(tc.want, "opened by:") {
			t.Fatalf("incidents show:\n%s\nwant it to contain:\n%s", header, tc.want)
		}
	}
}

// An incident without a playbook, such as one of a class that no policy
// binds, has none in the list and in incidents show, with no step or attempt;
// one with a playbook is named, and show adds its step and attempt.
func TestIncidentWithoutAPlaybookSaysNone(t *testing.T) {
	opened := time.Now().Add(-90 * time.Minute)
	incidents := []*types.Incident{
		{ID: "inc-none", State: types.StateObserving, Class: types.ClassECCDBEHistory, Target: types.Target{Node: "gpu-7", GPUUUID: "GPU-a"}, SignalSeen: 1, OpenedAt: opened},
		{ID: "inc-book", State: types.StateExecuting, Class: types.ClassECCDBE, Target: types.Target{Node: "gpu-7", GPUUUID: "GPU-b"}, Playbook: "drain-and-reset", StepIndex: 2, Attempt: 1, SignalSeen: 3, OpenedAt: opened},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/incidents" {
			_ = json.NewEncoder(w).Encode(incidents)
			return
		}
		for _, inc := range incidents {
			if r.URL.Path == "/api/v1/incidents/"+inc.ID {
				_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents")
	if err != nil {
		t.Fatal(err)
	}
	want := `ID        STATE      CLASS            NODE   GPU    PLAYBOOK         SIGNALS  AGE  Step mode so far
inc-none  OBSERVING  ecc-dbe-history  gpu-7  GPU-a  none             1        AGE  not recorded · Mode at open · live
inc-book  EXECUTING  ecc-dbe          gpu-7  GPU-b  drain-and-reset  3        AGE  not recorded · Mode at open · live
`
	if got := regexp.MustCompile(`(?:AGE|1h30m[0-9]+s) +`).ReplaceAllString(out, "AGE  "); got != want {
		t.Errorf("incidents printed:\n%s\nwant:\n%s", out, want)
	}
	for id, want := range map[string]string{
		"inc-none": "\nplaybook:  none\nStep mode so far · not recorded\nMode at open · live\n",
		"inc-book": "\nplaybook:  drain-and-reset (step 2, attempt 1)\nStep mode so far · not recorded\nMode at open · live\n",
	} {
		out, err := runCommand(t, server.URL, "incidents", "show", id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, want) || strings.Count(out, "playbook:") != 1 {
			t.Errorf("incidents show %s:\n%s\nwant it to contain:\n%s", id, out, want)
		}
	}
}

func TestIncidentShowPolicyHoldAndRecovery(t *testing.T) {
	const reason = "node group spans several zones; use a single-zone node group, or set RemoveFirst in the remediation policy that applies to these nodes"
	for _, tc := range []struct {
		name, action, result, status string
	}{
		{"awaiting recovery", "notified", "", "unavailable"},
		{"pool corrected", "recovery-available-again", "pool eligible", "eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/v1/incidents/held" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "held", State: types.StateEvaluating}, "audit": []types.AuditEntry{{Action: "recovery-unavailable", Result: reason}, {Action: tc.action, Result: tc.result}}})
			}))
			defer server.Close()
			output, err := runCommand(t, server.URL, "incidents", "show", "held")
			if err != nil {
				t.Fatal(err)
			}
			header, _, _ := strings.Cut(output, "audit trail:")
			wantReason := reason
			if tc.status == "eligible" {
				wantReason = tc.result
			}
			if !strings.Contains(header, "recovery:  "+tc.status+" [policy]") || !strings.Contains(header, "reason:    "+wantReason+"\n") {
				t.Fatalf("incident details: %s", header)
			}
		})
	}
}

// Without a notification channel the round an approve binds to is read here;
// incidents impact is named only when the round has a preview to read.
func TestIncidentShowApprovalRound(t *testing.T) {
	const (
		withPreview = "approval:  round 3 (use --round 3 with approve, reject and incidents impact)\n"
		unavailable = "approval:  round 3 (use --round 3 with approve and reject; no impact preview for this round: WorkloadListingTimeout)\n"
		off         = "approval:  round 3 (use --round 3 with approve and reject; impact preview is off — set spec.safety.impactPreview.enabled to see what this step affects)\n"
	)
	for _, tc := range []struct {
		name    string
		state   types.IncidentState
		preview map[string]any
		want    string
	}{
		{"preview", types.StateAwaitingApproval, map[string]any{"impact_preview_digest": "sha256:abc"}, withPreview},
		{"unavailable preview", types.StateAwaitingApproval, map[string]any{"impact_preview_unavailable": "WorkloadListingTimeout"}, unavailable},
		{"previews off", types.StateAwaitingApproval, nil, off},
		{"not parked", types.StateExecuting, map[string]any{"impact_preview_digest": "sha256:abc"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				body := map[string]any{"incident": types.Incident{ID: "parked", State: tc.state, ApprovalEpoch: 3}}
				body["approval_step"] = "drain"
				body["approval_deadline"] = "2026-11-23T19:13:00Z"
				for k, v := range tc.preview {
					body[k] = v
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "incidents", "show", "parked")
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, line := range strings.SplitAfter(out, "\n") {
				if strings.HasPrefix(line, "approval:") {
					got = line
				}
			}
			for _, phrase := range []string{"Step drain does not run", "Without a decision by 2026-11-23T19:13:00Z, the step will not run.", "kubeneuronctl approve parked --round 3", "kubeneuronctl reject parked --round 3"} {
				if strings.Contains(out, phrase) != (tc.state == types.StateAwaitingApproval) {
					t.Fatalf("unexpected presence of %q in %s", phrase, out)
				}
			}
			if got != tc.want {
				t.Fatalf("approval line %q, want %q:\n%s", got, tc.want, out)
			}
		})
	}
}

// The audit result carries the controller or provider hold reason.
func TestIncidentShowProviderHold(t *testing.T) {
	at := time.Date(2026, 11, 20, 15, 41, 0, 0, time.UTC)
	for _, tc := range []struct{ golden, action, reason string }{
		{"incident-hold-no-provider.golden", "provider-recovery-unavailable", "no cloud provider is configured, so this node cannot be replaced — set spec.cloud.provider (see docs/install.md)"},
		{"incident-hold-unmatched.golden", "provider-recovery-unavailable", "KubeNeuron could not match this node to a cloud instance, so it cannot be replaced — the incident has no record of which instance belonged to the node when it opened; check that the node has a provider ID and that the controller can read the Kubernetes node (see docs/cloud-aws.md), then resolve this incident with kubeneuronctl resolve inc-held --actor <who> so that the next fault opens a new one"},
		{"incident-hold-match-pending.golden", "provider-recovery-unavailable", "KubeNeuron could not match this node to a cloud instance yet, so it cannot be replaced — the cloud instance could not be identified when the incident opened; KubeNeuron checks again in about a minute, or later when checks for other incidents come first"},
		{"incident-hold-node-recreated.golden", "provider-recovery-unavailable", "KubeNeuron could not match this node to a cloud instance, so it cannot be replaced — the node was re-created under the same name after the incident opened, so it is no longer the node the fault was seen on; resolve this incident with kubeneuronctl resolve inc-held --actor <who>"},
		{"incident-late-cloud-match.golden", "cloud-instance-matched", "cloud instance matched after the incident opened: the Kubernetes node is the same object (same UID) as when the incident opened; boot ID recorded at match time"},
		{"incident-hold-native-repair.golden", "provider-recovery-unavailable", "EKS node auto repair is enabled for node group gpu, so KubeNeuron does not replace its nodes. Leave repairs of this group to EKS, or turn EKS node auto repair off for this group: aws eks update-nodegroup-config --cluster-name training --nodegroup-name gpu --node-repair-config enabled=false. EKS then no longer repairs nodes in this group. KubeNeuron checks again in about a minute, or later when checks for other incidents come first."},
		{"incident-hold-recent-change.golden", "provider-recovery-unavailable", "Node group gpu changed at 2026-11-20T15:30:00Z (EKS update: NodeRepairEnabled). KubeNeuron waits 30 minutes after a change and checks again at 2026-11-20T16:00:00Z."},
		{"incident-hold-read-denied.golden", "provider-recovery-unavailable", "KubeNeuron could not read node group gpu: eks:ListUpdates was denied. Allow eks:ListUpdates in the controller's IAM role. KubeNeuron tries again in about a minute, or later when checks for other incidents come first."},
	} {
		t.Run(tc.golden, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/v1/incidents/inc-held" {
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"incident": types.Incident{ID: "inc-held", State: types.StateEvaluating, Class: "xid-79", Target: types.Target{Node: "gpu-node-1"}, Playbook: "gpu-replace", OpenedAt: at.Add(-time.Minute)},
					"audit":    []types.AuditEntry{{Time: at, Actor: "system", Action: tc.action, Result: tc.reason}}})
			}))
			defer server.Close()
			got, err := runCommand(t, server.URL, "incidents", "show", "inc-held")
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile("testdata/" + tc.golden)
			if os.Getenv("UPDATE_GOLDEN") != "" {
				err = os.WriteFile("testdata/"+tc.golden, []byte(got), 0o644)
			} else if got != string(want) {
				t.Fatalf("incidents show:\n%s", got)
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestResolveCloudSettlementHint(t *testing.T) {
	for _, golden := range []string{"cloud-settlement.golden", "cloud-settlement-remove-first.golden"} {
		t.Run(golden, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/api/v1/incidents/inc-owner/resolve" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				incident := types.Incident{ID: "inc-owner", State: types.StateResolved, Target: types.Target{Node: "worker"}, CloudIdentity: &cloud.NodeIdentity{ProviderID: "aws:///zone/i-old"}, Successor: &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Successor: cloud.Successor{Operation: "op-1", Pool: "training", RequestedAt: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}}}
				if strings.Contains(golden, "remove-first") {
					s := incident.Successor
					incident.Successor = nil
					incident.CloudIdentity.ProviderID = "gce://project/zone/node"
					incident.RemoveFirst = &types.RemoveFirstRecord{Outcome: types.RemoveFirstNeedsOperator, RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: s.Operation, Pool: s.Pool, PlannedAt: s.RequestedAt}}
				}
				_ = json.NewEncoder(w).Encode(incident)
			}))
			defer server.Close()
			got, err := runCommand(t, server.URL, "resolve", "inc-owner")
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile("testdata/" + golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("resolve output:\n%s", got)
			}
		})
	}
}

// incidents show names the node that replaced the target, from the
// resolution's evidence, and how it was found.
func TestReplacementLineNamesTheNewNode(t *testing.T) {
	resolve := func(correlation string) *types.AuditEntry {
		return &types.AuditEntry{FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve",
			Params: map[string]string{"infrastructure_evidence": "verified_replacement_node", "replacement_node": "n9",
				"replacement_node_uid": "uid-n9", "replacement_correlation": correlation}}
	}
	if got, want := replacementLine([]*types.AuditEntry{resolve("successor")}), "replaced:  node n9 (uid uid-n9), named by the cloud operation"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := replacementLine([]*types.AuditEntry{resolve("pool")}), "replaced:  node n9 (uid uid-n9), the only node that joined its pool after the removal"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := replacementLine([]*types.AuditEntry{resolve("resize-diff")}), "replaced:  node n9 (uid uid-n9), the only instance that joined the pool during the resize"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A signal recorded on the incident once it ended is no transition.
	recorded := &types.AuditEntry{FromState: types.StateResolved, ToState: types.StateResolved, Actor: "system", Action: "replaced-node-signal"}
	if got, want := replacementLine([]*types.AuditEntry{resolve("successor"), recorded}), "replaced:  node n9 (uid uid-n9), named by the cloud operation"; got != want {
		t.Fatalf("got %q after a recorded signal, want %q", got, want)
	}
	reopened := &types.AuditEntry{FromState: types.StateResolved, ToState: types.StateOpen, Action: "reopen"}
	if got := replacementLine([]*types.AuditEntry{resolve("pool"), reopened}); got != "" {
		t.Fatalf("a later transition must hide the line, got %q", got)
	}
}

// A remove-first replacement whose node the pool's members singled out.
func TestIncidentShowResizeDiffReplacement(t *testing.T) {
	at := time.Date(2026, 11, 20, 15, 41, 0, 0, time.UTC)
	const node = "gke-training-gpu-a-0003"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"incident": types.Incident{ID: "inc-resize", State: types.StateResolved, Class: "xid-79", Target: types.Target{Node: "gke-training-gpu-a-0001"}, Playbook: "gpu-replace", OpenedAt: at.Add(-time.Minute)},
			"audit": []types.AuditEntry{
				{Time: at, Actor: "system", Action: "remove-first-done", Result: "operation inc-resize-a0: done"},
				{Time: at.Add(time.Minute), FromState: types.StateVerifying, ToState: types.StateResolved, Actor: "system", Action: "resolve",
					Result: "Replaced by node " + node + ", the only instance that joined pool gpu during the resize. Verification used Kubernetes node readiness and advertised accelerator capacity.",
					Params: map[string]string{"infrastructure_evidence": "verified_replacement_node", "replacement_node": node, "replacement_node_uid": "uid-0003",
						"replacement_correlation": "resize-diff", "replacement_provider_id": "gce://ml-project/us-central1-a/" + node}},
			},
		})
	}))
	defer server.Close()
	got, err := runCommand(t, server.URL, "incidents", "show", "inc-resize")
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/incident-resize-diff.golden"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil || got != string(want) {
		t.Fatalf("incidents show (%v):\n%s", err, got)
	}
}

func TestIncidentShowCrossZoneSuccessor(t *testing.T) {
	at := time.Date(2026, 11, 20, 15, 41, 0, 0, time.UTC)
	const placement = "Successor worker-b is in zone zone-b; worker-a was in zone zone-a (policy allows any zone of the pool)."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"incident": types.Incident{ID: "inc-zones", State: types.StateResolved, Class: "xid-79", Target: types.Target{Node: "worker-a"}, Playbook: "gpu-replace", OpenedAt: at.Add(-time.Minute)},
			"audit": []types.AuditEntry{
				{Time: at, Actor: "system", Action: "successor-ready", Result: "operation op: successor worker-b is Ready with its accelerators; two nodes run until worker-a is removed. " + placement},
				{Time: at.Add(time.Minute), Actor: "system", Action: "resolve", Result: "Replaced by node worker-b, named by the cloud operation. " + placement + " Verification used Kubernetes node readiness and advertised accelerator capacity."},
			},
		})
	}))
	defer server.Close()
	got, err := runCommand(t, server.URL, "incidents", "show", "inc-zones")
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/incident-cross-zone.golden"
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil || got != string(want) {
		t.Fatalf("incidents show (%v):\n%s", err, got)
	}
}

func TestStatusSaysTheStoreIsOther(t *testing.T) {
	for _, tc := range []struct {
		pause string
		want  bool
	}{
		{`{"paused":true,"store_other":true}`, true},
		{`{"paused":true,"store_older":true,"store_other":true}`, true},
		{`{"paused":true,"store_older":true}`, false},
		{`{"paused":false,"store_other":true}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				_, _ = io.WriteString(w, `{"version":""}`)
			case "/api/v1/incidents":
				_, _ = io.WriteString(w, "[]")
			case "/api/v1/pause":
				_, _ = io.WriteString(w, tc.pause)
			default:
				http.NotFound(w, r)
			}
		}))
		out, err := runCommand(t, server.URL, "status")
		server.Close()
		want := "Automation was paused by the controller: this is not the workflow store this controller last used (the store's ID differs from the one recorded on the controller's Lease). This store may not hold the incidents, approval decisions, pause and cooldowns of the store used before. Check which database or file the controller is configured to use. Then check the incidents waiting for approval and the cordons on your nodes: kubeneuronctl incidents --state AWAITING_APPROVAL\n" +
			"When you have checked them, resume automation: kubeneuronctl resume\n"
		if err != nil || strings.Contains(out, want) != tc.want || strings.Contains(out, "not the workflow store") != tc.want {
			t.Fatalf("pause %s: status %q, %v", tc.pause, out, err)
		}
	}
}

func TestStatusSaysTheStoreIsOlder(t *testing.T) {
	for _, tc := range []struct {
		pause string
		want  bool
	}{
		{`{"paused":true,"store_older":true}`, true},
		{`{"paused":true}`, false},
		{`{"paused":false}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				_, _ = io.WriteString(w, `{"version":""}`)
			case "/api/v1/incidents":
				_, _ = io.WriteString(w, "[]")
			case "/api/v1/pause":
				_, _ = io.WriteString(w, tc.pause)
			default:
				http.NotFound(w, r)
			}
		}))
		out, err := runCommand(t, server.URL, "status")
		server.Close()
		want := "automation paused: true\n" +
			"Automation was paused by the controller: the workflow store is older than the one this controller last used (restored from a backup or replaced). A pause and approval decisions made after that point are not in this store. Check the incidents waiting for approval and the cordons on your nodes: kubeneuronctl incidents --state AWAITING_APPROVAL\n" +
			"When you have checked them, resume automation: kubeneuronctl resume\n"
		if err != nil || strings.Contains(out, want) != tc.want || strings.Contains(out, "workflow store is older") != tc.want {
			t.Fatalf("pause %s: status %q, %v", tc.pause, out, err)
		}
	}
}

// status says who paused automation and when, so a person can tell why it
// stands, such as after a failover with executionMode Paused. A controller
// that does not say, and automation that runs, print no such line.
func TestStatusSaysWhoPausedAndWhen(t *testing.T) {
	for _, tc := range []struct {
		pause, want string
	}{
		{`{"paused":true,"actor":"startup","changed_at":"2026-11-30T10:00:05.5+01:00"}`, "automation paused: true\n  paused by startup at 2026-11-30T09:00:05Z\n"},
		{`{"paused":true,"changed_at":"2026-11-30T09:00:05Z"}`, "automation paused: true\n  paused at 2026-11-30T09:00:05Z\n"},
		{`{"paused":false,"actor":"token:bob","changed_at":"2026-11-30T09:00:05Z"}`, "automation paused: false\nincidents: 0 total\n"},
		{`{"paused":true}`, "automation paused: true\nincidents: 0 total\n"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				_, _ = io.WriteString(w, `{"version":""}`)
			case "/api/v1/incidents":
				_, _ = io.WriteString(w, "[]")
			case "/api/v1/pause":
				_, _ = io.WriteString(w, tc.pause)
			default:
				http.NotFound(w, r)
			}
		}))
		out, err := runCommand(t, server.URL, "status")
		server.Close()
		if err != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("pause %s: status %q, %v; want %q", tc.pause, out, err, tc.want)
		}
	}
}

func TestStatusContinuesAfterEmptyVersion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			_, _ = io.WriteString(w, `{"version":""}`)
		case "/api/v1/incidents":
			_, _ = io.WriteString(w, "[]")
		case "/api/v1/pause":
			_, _ = io.WriteString(w, `{"paused":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil || !strings.HasPrefix(out, "controller: version not reported\nautomation paused: true\n") {
		t.Fatalf("status: %q, %v", out, err)
	}
}

func TestStatusInventoryGolden(t *testing.T) {
	for _, tc := range []struct {
		name        string
		gpus, nodes int
		mode        inventory.ActionMode
		// nodes that advertise an accelerator, and those of them outside
		// the agent selector
		advertised, unselected int
	}{
		{"disabled", 1, 2, inventory.ActionsDisabled, 0, 0}, {"enabled", 2, 1, inventory.ActionsEnabled, 0, 0}, {"legacy", 1, 1, "", 0, 0},
		{"unselected", 2, 1, inventory.ActionsDisabled, 3, 2}, {"all-unselected", 0, 0, inventory.ActionsDisabled, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			summary := inventory.Summary{ObservedAt: now, LastReportAt: now, ReportingNodes: tc.nodes, GPUs: tc.gpus, NodeLevelActions: tc.mode,
				AdvertisedNodes: tc.advertised, UnselectedNodes: tc.unselected}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					if tc.name == "legacy" {
						http.NotFound(w, r)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"version": "v1.0.0-rc.3"})
				case "/api/v1/incidents":
					_ = json.NewEncoder(w).Encode([]types.Incident{})
				case "/api/v1/pause":
					_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
				case "/api/v1/inventory-summary":
					_ = json.NewEncoder(w).Encode(summary.Data())
				case "/api/v1/store-retention":
					if tc.name == "legacy" {
						http.NotFound(w, r)
						return
					}
					_, _ = io.WriteString(w, `{"incidents":{"configured_seconds":0,"applied_seconds":0},"events":{"configured_seconds":7776000,"applied_seconds":7776000},"floor_seconds":86400,"floor_reason":"training reports go to the incidents of the last 24h"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "status")
			if err != nil {
				t.Fatal(err)
			}
			checkGolden(t, "status-inventory-"+tc.name+".golden", []byte(out))
		})
	}
}

// A replacement whose pool size is held is a line of its own, from the
// incident record.
func TestStatusHeldResize(t *testing.T) {
	inc := types.Incident{ID: "inc-1", State: types.StateExecuting, Target: types.Target{Node: "n1", GPUIndex: -1},
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Pool: "gpu", Phase: cloud.RemoveFirstResizing, State: map[string]string{
			types.RemoveFirstHeldFor: "the operator (policy auto is in Approval mode)", types.RemoveFirstHeldCurrent: "3", types.RemoveFirstHeldPlanned: "4"}}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode([]types.Incident{inc})
		case "/api/v1/incidents/inc-1":
			_ = json.NewEncoder(w).Encode(httpapi.IncidentDetail{Incident: &inc})
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "status-held-resize.golden", []byte(out))
}

// A closed incident whose plan waits for an operator is a line of its own:
// it still refuses a new replacement in its pool.
func TestStatusUnsettledRemoveFirst(t *testing.T) {
	inc := types.Incident{ID: "inc-1", State: types.StateResolved, Target: types.Target{Node: "n1", GPUIndex: -1},
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "inc-1-a1", Pool: "gpu", Phase: cloud.RemoveFirstResizing},
			Outcome: types.RemoveFirstNeedsOperator}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode([]types.Incident{inc})
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "status-unsettled-remove-first.golden", []byte(out))
}

// An incident handed to an operator with its pool short prints the held line
// and, after it, the line with the settlement command.
func TestStatusUnsettledRemoveFirstNeedsHuman(t *testing.T) {
	inc := types.Incident{ID: "inc-1", State: types.StateNeedsHuman, Target: types.Target{Node: "n1", GPUIndex: -1},
		RemoveFirst: &types.RemoveFirstRecord{RemoveFirstPlan: cloud.RemoveFirstPlan{Operation: "inc-1-a1", Pool: "gpu", Phase: cloud.RemoveFirstResizing, State: map[string]string{
			types.RemoveFirstHeldFor: types.RemoveFirstHeldForOperator, types.RemoveFirstHeldCurrent: "3", types.RemoveFirstHeldPlanned: "4"}},
			Outcome: types.RemoveFirstNeedsOperator}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode([]types.Incident{inc})
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "status-unsettled-remove-first-needs-human.golden", []byte(out))
}

// status leaves an observed incident that only records a GPU's lifetime count
// out of the incident counts and says on one line how many GPUs have one. In
// another state such an incident counts as any other.
func TestStatusCountsLifetimeCountsOnALineOfTheirOwn(t *testing.T) {
	history := func(id, gpu string, state types.IncidentState) types.Incident {
		return types.Incident{ID: id, Class: types.ClassECCDBEHistory, State: state, Target: types.Target{Node: "n1", GPUUUID: gpu}}
	}
	incidents := []types.Incident{
		history("h1", "GPU-1", types.StateObserving),
		history("h2", "GPU-2", types.StateObserving),
		history("h3", "GPU-3", types.StateNeedsHuman),
		history("h4", "GPU-4", types.StateResolved),
		{ID: "fault", Class: types.ClassECCDBE, State: types.StateObserving, Target: types.Target{Node: "n1", GPUUUID: "GPU-1"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode(incidents)
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "status-lifetime-counts.golden", []byte(out))
}

func TestShowMissingGPUIdentity(t *testing.T) {
	inc := types.Incident{ID: "inc-amd", OpenedAt: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), SignalSeen: 1, Vendor: "amd", Class: types.ClassDriverHang, State: types.StateNeedsHuman, Playbook: "gpu-reset", Target: types.Target{Node: "n1", GPUIndex: -1, PCIAddr: "0000:c3:00"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents/inc-amd" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "incident-amd-no-uuid.golden", []byte(out))
}

func TestIncidentShowHandoverCause(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "inc-cause", State: types.StateNeedsHuman}, "audit": []types.AuditEntry{{Action: "verify-evidence", Result: "operator guidance", Params: map[string]string{"cause": "agent heartbeat is stale", "private": "undisplayed value"}}}})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "inc-cause")
	if err != nil || !strings.Contains(out, "operator guidance\n  cause: agent heartbeat is stale\n") || strings.Contains(out, "undisplayed value") {
		t.Fatalf("show: %v\n%s", err, out)
	}
}

func TestIncidentShowHistoricalHandover(t *testing.T) {
	const old = "parked step no longer exists"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "old", State: types.StateNeedsHuman}, "audit": []types.AuditEntry{{Action: "quarantine", Result: old}}})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "old")
	if err != nil || !strings.Contains(out, old) || strings.Contains(out, "cause:") {
		t.Fatalf("show: %v\n%s", err, out)
	}
}

func TestVersionDiffersLine(t *testing.T) {
	for _, tc := range []struct {
		cli, controller string
		reported        bool
		want            string
	}{
		{"v1.0.0-rc.2", "v1.0.0-rc.2", true, ""},
		{"v1.0.0-rc.2", "v1.0.0-rc.1", true, "This kubeneuronctl is v1.0.0-rc.2, the controller is v1.0.0-rc.1. Commands and their output can differ between versions. Use the kubeneuronctl of the controller's version: https://github.com/kubeneuron/kubeneuron/releases/tag/v1.0.0-rc.1"},
		{"v1.0.0", "v1.0.0-rc.2-4-gabc1234", true, "This kubeneuronctl is v1.0.0, the controller is v1.0.0-rc.2-4-gabc1234. Commands and their output can differ between versions"},
		{"v1.0.0", "v1.0.0/../../evil", true, "This kubeneuronctl is v1.0.0, the controller is v1.0.0/../../evil. Commands and their output can differ between versions"},
		{"v1.0.0", "version not reported", false, ""},
		{"dev", "v1.0.0", true, ""},
		{"", "v1.0.0", true, ""},
	} {
		if got := versionDiffersLine(tc.cli, tc.controller, tc.reported); got != tc.want {
			t.Errorf("%s vs %s: %q, want %q", tc.cli, tc.controller, got, tc.want)
		}
	}
}

// hostRecorder records the host of every request the CLI makes through the
// default transport.
type hostRecorder struct {
	next  http.RoundTripper
	hosts []string
}

func (h *hostRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	h.hosts = append(h.hosts, r.URL.Host)
	return h.next.RoundTrip(r)
}

// status prints the version line after the controller's version, keeps the
// rest of its output, and asks nothing of any host but --server.
func TestStatusSaysWhenVersionsDiffer(t *testing.T) {
	for _, tc := range []struct {
		name, cli, body string
		code            int
		line            bool
	}{
		{"differ", "v1.0.0-rc.2", `{"version":"v1.0.0-rc.1"}`, 200, true},
		{"equal", "v1.0.0-rc.1", `{"version":"v1.0.0-rc.1"}`, 200, false},
		{"no version endpoint", "v1.0.0-rc.2", "", 404, false},
		{"dev build", "dev", `{"version":"v1.0.0-rc.1"}`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/version":
					if tc.code != 200 {
						http.NotFound(w, r)
						return
					}
					_, _ = io.WriteString(w, tc.body)
				case "/api/v1/incidents":
					_, _ = io.WriteString(w, "[]")
				case "/api/v1/pause":
					_, _ = io.WriteString(w, `{"paused":false}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			recorder := &hostRecorder{next: http.DefaultTransport}
			http.DefaultTransport = recorder
			defer func() { http.DefaultTransport = recorder.next }()
			saved := version
			version = tc.cli
			defer func() { version = saved }()

			out, err := runCommand(t, server.URL, "status")
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(out, "\n")
			differs := strings.HasPrefix(lines[1], "This kubeneuronctl is ")
			if differs != tc.line || !strings.HasPrefix(lines[0], "controller: ") || !strings.Contains(out, "automation paused: false\nincidents: 0 total\n") {
				t.Fatalf("status:\n%s", out)
			}
			host := strings.TrimPrefix(server.URL, "http://")
			for _, h := range recorder.hosts {
				if h != host {
					t.Fatalf("status contacted %s; only %s is the server", h, host)
				}
			}
			if len(recorder.hosts) == 0 {
				t.Fatal("no request went through the recorded transport")
			}
		})
	}
}

// incidents show says what became of the notice of a kept successor.
func TestIncidentShowPrintsTheSuccessorNotice(t *testing.T) {
	at := time.Date(2026, 11, 26, 1, 2, 3, 0, time.UTC)
	for _, tc := range []struct {
		state string
		at    *time.Time
		want  string
	}{
		{types.SuccessorNoticePending, nil, "notice:    pending"},
		{types.SuccessorNoticeSent, &at, "notice:    sent 2026-11-26T01:02:03Z"},
		{types.SuccessorNoticeSkipped, &at, "notice:    not sent (no notification channel)"},
		{types.SuccessorNoticeDropped, &at, "notice:    not sent (the operation was settled first)"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			s := &types.SuccessorRecord{Outcome: types.SuccessorHandedOver, Notice: "KubeNeuron kept it", NoticeState: tc.state, NoticeAt: tc.at}
			s.Operation, s.Pool = "inc-a0", "train"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "inc", State: types.StateResolved, Successor: s}, "audit": []types.AuditEntry{}})
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "incidents", "show", "inc")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, tc.want+"\n") {
				t.Fatalf("incidents show:\n%s\nwant %q", out, tc.want)
			}
		})
	}
}

// A settlement of an incident that expired says the incident keeps its state.
func TestResolveSettledOnAnExpiredIncident(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(types.Incident{ID: "inc", State: types.StateExpired})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "resolve", "inc", "--cloud-operation-settled", "--reason", "removed the extra machine")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Recorded: the cloud operation of incident inc is settled. The incident stays EXPIRED.\n"; out != want {
		t.Fatalf("resolve printed %q, want %q", out, want)
	}
}

// incidents --node asks the controller for the incidents of one node, with
// --state as well when given; --class keeps the incidents of one class from
// what the controller sends. A list with nothing left says so.
func TestIncidentsFiltersByNodeAndClass(t *testing.T) {
	opened := time.Now().Add(-90 * time.Minute)
	all := []*types.Incident{
		{ID: "inc-a", State: types.StateObserving, Class: types.ProblemClass("ecc-dbe-history"), Target: types.Target{Node: "gpu-7", GPUUUID: "GPU-a"}, Playbook: "observe", SignalSeen: 3, OpenedAt: opened},
		{ID: "inc-b", State: types.StateNeedsHuman, Class: types.ClassECCDBE, Target: types.Target{Node: "gpu-7", GPUUUID: "GPU-b"}, Playbook: "drain-and-reset", SignalSeen: 1, OpenedAt: opened},
		{ID: "inc-c", State: types.StateObserving, Class: types.ProblemClass("ecc-dbe-history"), Target: types.Target{Node: "gpu-9", GPUUUID: "GPU-c"}, Playbook: "observe", SignalSeen: 1, OpenedAt: opened},
	}
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		node, states := r.URL.Query().Get("node"), r.URL.Query().Get("state")
		out := []*types.Incident{}
		for _, inc := range all {
			if (node == "" || inc.Target.Node == node) && (states == "" || strings.Contains(","+states+",", ","+string(inc.State)+",")) {
				out = append(out, inc)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer server.Close()
	age := regexp.MustCompile(`(?:AGE|1h30m[0-9]+s) +`)
	for _, tc := range []struct {
		args  []string
		query string
		want  string
	}{
		{[]string{"--node", "gpu-7"}, "node=gpu-7", `ID     STATE        CLASS            NODE   GPU    PLAYBOOK         SIGNALS  AGE  Step mode so far
inc-a  OBSERVING    ecc-dbe-history  gpu-7  GPU-a  observe          3        AGE  not recorded · Mode at open · live
inc-b  NEEDS_HUMAN  ecc-dbe          gpu-7  GPU-b  drain-and-reset  1        AGE  not recorded · Mode at open · live
`},
		{[]string{"--class", "ecc-dbe-history"}, "", `ID     STATE      CLASS            NODE   GPU    PLAYBOOK  SIGNALS  AGE  Step mode so far
inc-a  OBSERVING  ecc-dbe-history  gpu-7  GPU-a  observe   3        AGE  not recorded · Mode at open · live
inc-c  OBSERVING  ecc-dbe-history  gpu-9  GPU-c  observe   1        AGE  not recorded · Mode at open · live
`},
		{[]string{"--node", "gpu-7", "--class", "ecc-dbe-history", "--state", "observing,needs_human"}, "node=gpu-7&state=OBSERVING%2CNEEDS_HUMAN", `ID     STATE      CLASS            NODE   GPU    PLAYBOOK  SIGNALS  AGE  Step mode so far
inc-a  OBSERVING  ecc-dbe-history  gpu-7  GPU-a  observe   3        AGE  not recorded · Mode at open · live
`},
		{[]string{"--node", "gpu-7", "--state", "needs_human"}, "node=gpu-7&state=NEEDS_HUMAN", `ID     STATE        CLASS    NODE   GPU    PLAYBOOK         SIGNALS  AGE  Step mode so far
inc-b  NEEDS_HUMAN  ecc-dbe  gpu-7  GPU-b  drain-and-reset  1        AGE  not recorded · Mode at open · live
`},
		{[]string{"--node", "no-such-node"}, "node=no-such-node", "No incidents for node no-such-node.\n"},
		{[]string{"--node", "gpu-9", "--class", "ecc-dbe"}, "node=gpu-9", "No incidents of class ecc-dbe for node gpu-9.\n"},
		{[]string{"--class", "no-such-class", "--state", "observing"}, "state=OBSERVING", "No incidents of class no-such-class in state OBSERVING.\n"},
		{[]string{"--node", "gpu 7&state=RESOLVED"}, "node=gpu+7%26state%3DRESOLVED", "No incidents for node gpu 7&state=RESOLVED.\n"},
	} {
		queries = nil
		out, err := runCommand(t, server.URL, append([]string{"incidents"}, tc.args...)...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if got := age.ReplaceAllString(out, "AGE  "); got != tc.want || len(queries) != 1 || queries[0] != tc.query {
			t.Errorf("%v: queries %q, printed:\n%s\nwant query %q and:\n%s", tc.args, queries, out, tc.query, tc.want)
		}
	}
	for _, flag := range []string{"--node", "--class"} {
		if _, err := runCommand(t, server.URL, "incidents", "--kept-machines", flag, "x"); err == nil || !strings.Contains(err.Error(), "kept-machines") {
			t.Errorf("--kept-machines with %s: %v", flag, err)
		}
	}
}

// incidents --kept-machines prints one line per kept machine, what is known
// of it and where the operator reads what to do, and says so when there is
// none.
func TestIncidentsListsKeptMachines(t *testing.T) {
	since := time.Date(2026, 11, 26, 1, 2, 3, 0, time.UTC)
	sent := since.Add(time.Minute)
	var kept []types.KeptIncident
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("limit") {
			http.Error(w, "unsupported filter combination", http.StatusBadRequest)
			return
		}
		query = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(kept)
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "--kept-machines")
	if err != nil {
		t.Fatal(err)
	}
	if query != "kept_machines=true" || out != "No kept machines.\n" {
		t.Fatalf("query %q, printed %q", query, out)
	}
	kept = []types.KeptIncident{
		{Incident: "inc-a", State: types.StateNeedsHuman, KeptMachine: types.KeptMachine{Node: "gpu-7", Pool: "train", Since: &since}},
		{Incident: "inc-b", State: types.StateResolved, KeptMachine: types.KeptMachine{Machine: "i-0abc", Pool: "train", Since: &since, Notice: types.SuccessorNoticeSent, NoticeAt: &sent}},
		{Incident: "inc-c", State: types.StateExpired, KeptMachine: types.KeptMachine{Pool: "infer", Since: &since, Notice: types.SuccessorNoticePending}},
		{Incident: "inc-d", State: types.StateSuperseded, KeptMachine: types.KeptMachine{Node: "gpu-9", Pool: "infer", Since: &since, Notice: types.SuccessorNoticeSkipped, NoticeAt: &sent}},
	}
	out, err = runCommand(t, server.URL, "incidents", "--kept-machines")
	if err != nil {
		t.Fatal(err)
	}
	want := `INCIDENT  STATE        MACHINE                 POOL   SINCE                 NOTICE
inc-a     NEEDS_HUMAN  node gpu-7              train  2026-11-26T01:02:03Z  in the incident (NEEDS_HUMAN)
inc-b     RESOLVED     machine i-0abc          train  2026-11-26T01:02:03Z  sent 2026-11-26T01:03:03Z
inc-c     EXPIRED      machine not identified  infer  2026-11-26T01:02:03Z  pending
inc-d     SUPERSEDED   node gpu-9              infer  2026-11-26T01:02:03Z  not sent (no notification channel)
To see what to do with a machine, run kubeneuronctl incidents show <id>
`
	if out != want {
		t.Fatalf("incidents --kept-machines:\n%s\nwant:\n%s", out, want)
	}
}

// A withdrawn round asks no one: show says so instead of the approve and
// reject hint, with why the policy holds the step, and the trail names who
// confirmed the fault.
func TestShowWithdrawnRound(t *testing.T) {
	at := time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)
	inc := types.Incident{ID: "inc-alert", OpenedAt: at, SignalSeen: 2, Class: types.ClassECCDBE, State: types.StateAwaitingApproval,
		ApprovalEpoch: 1, Playbook: "cloud-replace", StepIndex: 1, Target: types.Target{Node: "n1", GPUUUID: "GPU-n1", GPUIndex: -1}}
	audit := []types.AuditEntry{
		{Time: at, FromState: types.StateEvaluating, ToState: types.StateAwaitingApproval, Actor: "system", Action: "drain",
			Result: "Automatic replacement did not run: only a metric alert reported this fault, and neither the agent nor the node's health profile has confirmed it on this node. Check whether the node's GPU has the fault: if it does, approve this step; if not, reject it. To see the alert and any report from the agent, run kubeneuronctl incidents show inc-alert"},
		{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "node-confirmed",
			Result: "The node reported the class of this incident itself."},
		{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "approval-withdrawn",
			Result: "The approval request for step drain of incident inc-alert is withdrawn: the agent confirmed the fault on node n1, so the Automatic policy decides the step again."},
		{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "system", Action: "recovery-held",
			Result: "drain held by policy auto: the policy is already recovering 1 node(s), its limit"},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents/inc-alert" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc, "audit": audit, "decision": "withdrawn"})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "incident-withdrawn-round.golden", []byte(out))
}

// A decided round asks no one: show names the decision, who made it and how,
// and leaves out the request's deadline and the approve and reject commands,
// which still apply only to a round no one has decided.
func TestShowDecidedRound(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	request := []string{"Step reboot does not run until someone approves it.", "kubeneuronctl approve held --round 2", "kubeneuronctl reject held --round 2"}
	for _, tc := range []struct {
		name, decision, channel, want string
		request                       bool
	}{
		{"approved", "approved", "cli", "approval:  round 2 approved by human via cli at 2026-12-09T10:01:00Z; the step has not started yet. Another approve or reject is refused. To end the repair instead of waiting, run kubeneuronctl resolve held\n", false},
		{"rejected by an older controller", "rejected", "", "approval:  round 2 rejected by human at 2026-12-09T10:01:00Z; the controller has not acted on the rejection yet. Another approve or reject is refused. To end the repair instead of waiting, run kubeneuronctl resolve held\n", false},
		{"undecided", "", "", "approval:  round 2 (use --round 2 with approve and reject; impact preview is off — set spec.safety.impactPreview.enabled to see what this step affects)\n", true},
		{"withdrawn", "withdrawn", types.ApprovalChannelProviderUnavailable, "approval:  round 2 withdrawn: the step cannot run while the incident waits for its cloud provider (the reason is below); no decision is needed, and a new request follows when the step can run if it still needs approval\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audit := []types.AuditEntry{{Time: at, FromState: types.StateEvaluating, ToState: types.StateAwaitingApproval, Actor: "system", Action: "reboot", Result: "approval required"}}
			if tc.decision != "" {
				audit = append(audit, types.AuditEntry{Time: at.Add(time.Minute), FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Actor: "human",
					Action: "approval-" + tc.decision, Result: "round 2 " + tc.decision + " via cli"})
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				body := map[string]any{
					"incident": types.Incident{ID: "held", State: types.StateAwaitingApproval, ApprovalEpoch: 2, Playbook: "pb", StateChangedAt: at},
					"audit":    audit,
					"decision": tc.decision, "decision_channel": tc.channel,
				}
				// The controller reads a pending request for an approved or
				// rejected round as well; only a withdrawn round has none.
				if tc.decision != "withdrawn" {
					body["approval_step"], body["approval_deadline"] = "reboot", at.Add(-time.Hour)
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "incidents", "show", "held")
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, line := range strings.SplitAfter(out, "\n") {
				if strings.HasPrefix(line, "approval:") {
					got = line
				}
			}
			if got != tc.want {
				t.Fatalf("approval line %q, want %q:\n%s", got, tc.want, out)
			}
			for _, phrase := range append(request, "Without a decision by") {
				if strings.Contains(out, phrase) != tc.request {
					t.Fatalf("unexpected presence of %q:\n%s", phrase, out)
				}
			}
		})
	}
}

// The handler can read the trail before the vote, then the decision after it.
// Only the vote for the request in the incident can supply a name and time.
func TestShowDecidedRoundAttribution(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	const wait = types.StateAwaitingApproval
	for _, decision := range []string{"approved", "rejected"} {
		action := "approval-" + decision
		request := types.AuditEntry{Time: at, FromState: types.StateEvaluating, ToState: wait,
			Actor: "system", Action: action, Result: "step requires human approval"}
		again := types.AuditEntry{Time: at.Add(time.Minute), FromState: wait, ToState: wait,
			Actor: "system", Action: action, Result: "not executing approved step: the step changed"}
		ordinary := again
		ordinary.Action = "drain"
		hidden := again
		hidden.Action, hidden.Result, hidden.DetailsWithheld = "escalate", types.AuditDetailsWithheld, true
		mismatch := again
		mismatch.Params = map[string]string{"approval_round": "3"}
		prior := types.AuditEntry{Time: at.Add(time.Second), FromState: wait, ToState: wait,
			Actor: "Pat", Action: "approval-approved"}
		// A person's reason can start like a request. Clocks can disagree.
		vote := types.AuditEntry{Time: at.Add(-time.Second), FromState: wait, ToState: wait,
			Actor: "Sam", Action: action, Result: "step requires human approval"}
		// A person can be called like the controller.
		namesake := vote
		namesake.Actor, namesake.Params = "system", map[string]string{"node_conditions": "{}"}
		marked, unmarked := namesake, namesake
		marked.Params, unmarked.Params = map[string]string{"approval_decision": decision}, nil
		for _, tc := range []struct {
			name      string
			round     int
			trail     []types.AuditEntry
			wantActor bool
		}{
			{"vote of a person called system", 2, []types.AuditEntry{request, prior, again, namesake}, true},
			{"the same, naming its decision", 2, []types.AuditEntry{request, prior, again, marked}, true},
			{"the same without a parameter", 2, []types.AuditEntry{request, prior, again, unmarked}, false},
			{"request only", 1, []types.AuditEntry{request}, false},
			{"repeated request", 2, []types.AuditEntry{request, prior, again}, false},
			{"previous vote", 2, []types.AuditEntry{request, prior, ordinary}, false},
			{"current vote", 2, []types.AuditEntry{request, prior, again, vote}, true},
			{"later round", 1, []types.AuditEntry{request, ordinary, vote}, false},
			{"hidden request", 2, []types.AuditEntry{request, prior, hidden}, false},
			{"hidden request with vote", 2, []types.AuditEntry{request, prior, hidden, vote}, true},
			{"different round number", 2, []types.AuditEntry{mismatch, vote}, false},
			{"ambiguous stamp", 2, []types.AuditEntry{again, vote, ordinary}, false},
			{"missing request", 2, []types.AuditEntry{vote}, false},
			{"missing stamp", 2, []types.AuditEntry{again, vote}, false},
			{"moved on", 2, []types.AuditEntry{again, vote}, false},
			{"closed", 2, []types.AuditEntry{again, vote}, false},
		} {
			t.Run(decision+"/"+tc.name, func(t *testing.T) {
				inc := types.Incident{ID: "held", State: wait, ApprovalEpoch: tc.round, StateChangedAt: at.Add(time.Duration(tc.round-1) * time.Minute)}
				switch tc.name {
				case "missing stamp":
					inc.StateChangedAt = time.Time{}
				case "moved on":
					inc.State, inc.StateChangedAt = types.StateExecuting, at.Add(2*time.Minute)
				case "closed":
					inc.State, inc.StateChangedAt = types.StateResolved, at.Add(3*time.Minute)
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc, "audit": tc.trail, "decision": decision, "decision_channel": "cli"})
				}))
				defer server.Close()
				out, err := runCommand(t, server.URL, "incidents", "show", "held")
				if err != nil {
					t.Fatal(err)
				}
				if inc.State != wait {
					// The wait line goes away. The vote remains in the audit trail.
					trail := strings.Join(strings.Fields(out), " ")
					if strings.Contains(out, "approval:  round") || !strings.Contains(trail, "2026-12-09T09:59:59Z AWAITING_APPROVAL AWAITING_APPROVAL Sam "+action) {
						t.Errorf("want only the recorded vote in %s", out)
					}
					return
				}
				want := fmt.Sprintf("approval:  round %d %s via cli;", tc.round, decision)
				if tc.wantActor {
					want = "approval:  round 2 " + decision + " by " + tc.trail[len(tc.trail)-1].Actor + " via cli at 2026-12-09T09:59:59Z;"
				}
				if !strings.Contains(out, want) {
					t.Errorf("want %q in %s", want, out)
				}
			})
		}
	}
}

// show names the hold recorded for the step the incident waits at, once, with
// the time it was recorded: in OPEN, in EVALUATING and in a round that was not
// rejected, so that a person who decides sees the wait too, from rows written
// since the last state change or decision only.
func TestShowNamesTheCurrentHold(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	const (
		old    = "cordon held: KubeNeuron is paused for all nodes. This hold ends when the pause is lifted, for example with kubeneuronctl resume."
		window = "cordon held: maintenance window weekly is open for this node. This hold ends when the window closes or no longer covers this node."
		// The incident waits for approval but carries no round number.
		noRound       = "awaiting approval without a round"
		legacyPreview = "waiting for the first numbered round"
	)
	row := func(minute int, from, to types.IncidentState, action, result string) types.AuditEntry {
		return types.AuditEntry{Time: at.Add(time.Duration(minute) * time.Minute), FromState: from, ToState: to, Actor: "system", Action: action, Result: result}
	}
	evaluating := []types.AuditEntry{
		row(0, types.StateObserving, types.StateEvaluating, "evaluate", "playbook prot"),
		row(1, types.StateEvaluating, types.StateEvaluating, "recovery-held", old),
		row(2, types.StateEvaluating, types.StateEvaluating, "recovery-held", window),
	}
	round := func(decision string) []types.AuditEntry {
		return []types.AuditEntry{
			row(0, types.StateEvaluating, types.StateEvaluating, "recovery-held", old),
			row(1, types.StateEvaluating, types.StateAwaitingApproval, "reboot", "approval required"),
			row(2, types.StateAwaitingApproval, types.StateAwaitingApproval, "recovery-held", window),
			row(3, types.StateAwaitingApproval, types.StateAwaitingApproval, "approval-"+decision, "round 2 "+decision+" via cli"),
		}
	}
	for _, tc := range []struct {
		name     string
		state    types.IncidentState
		decision string
		audit    []types.AuditEntry
		want     string
	}{
		{"evaluating", types.StateEvaluating, "", evaluating, "waits:     " + window + " (recorded 2026-12-09T10:02:00Z)\n"},
		{"open", types.StateOpen, "", []types.AuditEntry{row(0, types.StateOpen, types.StateOpen, "open", "ecc_dbe"),
			row(1, types.StateOpen, types.StateOpen, "recovery-held", window)}, "waits:     " + window + " (recorded 2026-12-09T10:01:00Z)\n"},
		{"evaluating after a state change", types.StateEvaluating, "", append(append([]types.AuditEntry{}, evaluating...),
			row(3, types.StateEvaluating, types.StateExecuting, "cordon", "started"),
			row(4, types.StateVerifying, types.StateEvaluating, "verify", "next step")), ""},
		{"approved round", types.StateAwaitingApproval, "approved", append(round("approved"),
			row(4, types.StateAwaitingApproval, types.StateAwaitingApproval, "recovery-held", old)), "waits:     " + old + " (recorded 2026-12-09T10:04:00Z)\n"},
		{"approved round, no hold since the decision", types.StateAwaitingApproval, "approved", round("approved"), ""},
		{"withdrawn round", types.StateAwaitingApproval, "withdrawn", append(round("withdrawn"),
			row(4, types.StateAwaitingApproval, types.StateAwaitingApproval, "recovery-held", window)), "waits:     " + window + " (recorded 2026-12-09T10:04:00Z)\n"},
		{"undecided round", types.StateAwaitingApproval, "", round("approved")[:3], "waits:     " + window + " (recorded 2026-12-09T10:02:00Z)\n"},
		{"undecided round, no hold since the request", types.StateAwaitingApproval, "", round("approved")[:2], ""},
		{"evaluating, waiting for the repair of another incident", types.StateEvaluating, "", append(append([]types.AuditEntry{}, evaluating...),
			row(3, types.StateEvaluating, types.StateEvaluating, "wait-for-node-repair", "waiting for the repair of the node by another incident")), ""},
		{"rejected round", types.StateAwaitingApproval, "rejected", append(round("rejected"),
			row(4, types.StateAwaitingApproval, types.StateAwaitingApproval, "recovery-held", window)), ""},
		{"preview before a fresh request", types.StateAwaitingApproval, "", []types.AuditEntry{{Time: at, FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Action: "recovery-held", Params: map[string]string{types.HeldForParam: types.HeldForImpactPreview}, Result: "preview"}}, ""},
		{legacyPreview, types.StateAwaitingApproval, "", []types.AuditEntry{{Time: at, FromState: types.StateAwaitingApproval, ToState: types.StateAwaitingApproval, Action: "recovery-held", Params: map[string]string{types.HeldForParam: types.HeldForImpactPreview}, Result: "preview"}}, "waits:     preview (recorded 2026-12-09T10:00:00Z)\n"},
		{noRound, types.StateAwaitingApproval, "", round("approved")[:3], ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			epoch := 2
			if tc.name == noRound || tc.name == legacyPreview {
				epoch = 0
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"incident": types.Incident{ID: "held", State: tc.state, ApprovalEpoch: epoch, Playbook: "prot"},
					"audit":    tc.audit,
					"decision": tc.decision, "decision_channel": "cli",
				})
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "incidents", "show", "held")
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, line := range strings.SplitAfter(out, "\n") {
				if strings.HasPrefix(line, "waits:") {
					got += line
				}
			}
			if got != tc.want {
				t.Fatalf("waits %q, want %q:\n%s", got, tc.want, out)
			}
		})
	}
}

func TestClosedIncidentCommands(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		state   types.IncidentState
		success bool
	}{
		{[]string{"resolve", "inc"}, types.StateResolved, true},
		{[]string{"resolve", "inc", "--reason", "checked"}, types.StateResolved, false},
		{[]string{"resolve", "inc", "--cloud-operation-settled", "--reason", "checked"}, types.StateResolved, false},
		{[]string{"resolve", "inc"}, types.StateExpired, false},
		{[]string{"approve", "inc"}, types.StateSuperseded, false},
		{[]string{"reject", "inc"}, types.StateResolved, false},
	} {
		t.Run(strings.Join(tc.args, " ")+string(tc.state), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Incident-Terminal-State", string(tc.state))
				http.Error(w, "old response body", http.StatusConflict)
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, tc.args...)
			if tc.success != (err == nil) {
				t.Fatalf("output %q, err %v", out, err)
			}
			if err != nil {
				out = err.Error()
			}
			if want := "Incident inc is already " + string(tc.state) + ". Nothing was changed."; strings.TrimSpace(out) != want {
				t.Fatalf("got %q, want %q", out, want)
			}
		})
	}
}

func TestStatusNamesIncidentsAndTheirCurrentHolds(t *testing.T) {
	var incidents []*types.Incident
	details := map[string]httpapi.IncidentDetail{}
	for _, id := range []string{"open", "evaluating", "approved", "withdrawn", "pending", "legacy", "rejected", "old", "changed", "unavailable", "executing", "repeat"} {
		inc := &types.Incident{ID: id, State: types.StateAwaitingApproval, ApprovalEpoch: 2}
		d := httpapi.IncidentDetail{Incident: inc, Audit: []*types.AuditEntry{{Action: "recovery-held", Result: "reason for " + id}}}
		switch id {
		case "approved", "withdrawn", "rejected":
			d.Decision = id
		case "old":
			d.Decision = "approved"
			d.Audit = append(d.Audit, &types.AuditEntry{Action: "approval-approved"})
		case "legacy":
			inc.ApprovalEpoch = 0
			d.Audit[0].Params = map[string]string{types.HeldForParam: types.HeldForImpactPreview}
		case "changed":
			d.Incident = &types.Incident{ID: id, State: types.StateAwaitingApproval, ApprovalEpoch: 3}
			d.Decision = "approved"
		case "open":
			inc.State = types.StateOpen
		case "evaluating":
			inc.State = types.StateEvaluating
		case "executing":
			inc.State = types.StateExecuting
		case "repeat":
			inc.State = types.StateExecuting
			inc.RemoveFirst = &types.RemoveFirstRecord{}
			d.Audit[0].FromState, d.Audit[0].ToState = inc.State, inc.State
			d.Audit[0].Params = map[string]string{types.HeldForParam: types.HeldForRepeatReadiness}
		}
		incidents = append(incidents, inc)
		details[id] = d
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			_ = json.NewEncoder(w).Encode(incidents)
		case "/api/v1/pause":
			_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
		case "/api/v1/incidents/executing":
			t.Error("read detail for an executing incident")
		case "/api/v1/incidents/unavailable":
			http.NotFound(w, r)
		default:
			if d, ok := details[strings.TrimPrefix(r.URL.Path, "/api/v1/incidents/")]; ok {
				_ = json.NewEncoder(w).Encode(d)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "status")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "wait reasons of ") != 1 || !strings.Contains(out, "wait reasons of 1 incident could not be read; run kubeneuronctl incidents show <id> for one of them\n") {
		t.Errorf("want one unreadable detail, got %s", out)
	}
	want := []string{"open", "evaluating", "approved", "withdrawn", "pending", "legacy", "repeat"}
	if strings.Count(out, " waits: ") != len(want) {
		t.Fatalf("want only %d current holds, got %s", len(want), out)
	}
	for _, id := range want {
		if !strings.Contains(out, "incident "+id+" waits: reason for "+id+"\n") {
			t.Errorf("missing hold for %s in %s", id, out)
		}
	}
}

func TestStatusCountsUnreadableWaitReasons(t *testing.T) {
	for _, failures := range []bool{false, true} {
		ids := []string{"pending", "changed", "no-hold"}
		if failures {
			ids = append(ids, "unavailable", "forbidden", "malformed")
		}
		var list []*types.Incident
		for _, id := range ids {
			list = append(list, &types.Incident{ID: id, State: types.StateAwaitingApproval, ApprovalEpoch: 1})
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/incidents":
				_ = json.NewEncoder(w).Encode(list)
			case "/api/v1/pause":
				_ = json.NewEncoder(w).Encode(map[string]bool{"paused": false})
			case "/api/v1/incidents/unavailable":
				http.Error(w, "lookup failed", http.StatusServiceUnavailable)
			case "/api/v1/incidents/forbidden":
				http.Error(w, "lookup failed", http.StatusForbidden)
			case "/api/v1/incidents/malformed":
				_, _ = w.Write([]byte("{"))
			case "/api/v1/incidents/pending", "/api/v1/incidents/changed", "/api/v1/incidents/no-hold":
				id := strings.TrimPrefix(r.URL.Path, "/api/v1/incidents/")
				d := httpapi.IncidentDetail{Incident: &types.Incident{ID: id, State: types.StateAwaitingApproval, ApprovalEpoch: 1}, Decision: "approved"}
				if id == "changed" {
					d.Incident.ApprovalEpoch++
				}
				if id == "pending" {
					d.Decision = ""
				}
				if id == "changed" {
					d.Audit = []*types.AuditEntry{{Action: "recovery-held", Result: "stale"}}
				}
				_ = json.NewEncoder(w).Encode(d)
			default:
				http.NotFound(w, r)
			}
		}))
		out, err := runCommand(t, server.URL, "status")
		server.Close()
		if err != nil || strings.Contains(out, " waits: ") || strings.Contains(out, "lookup failed") {
			t.Fatalf("status %q, error %v", out, err)
		}
		count := strings.Count(out, "wait reasons of ")
		if failures && (count != 1 || !strings.Contains(out, "wait reasons of 3 incidents could not be read; run kubeneuronctl incidents show <id> for one of them\n")) || !failures && count != 0 {
			t.Errorf("failed reads %v, got %s", failures, out)
		}
	}
}

func TestStatusRequiresOneIncidentDetail(t *testing.T) {
	const detail = `{"incident":{"id":"held","state":"EVALUATING"},"audit":[{"action":"recovery-held","result":"waiting for the pool"}]}`
	for _, tc := range []struct {
		name, suffix string
		readable     bool
	}{
		{"whitespace", " \t\r\n", true},
		{"trailing garbage", "garbage", false},
		{"second object", " {}", false},
		{"second null", "\nnull", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/incidents":
					_, _ = w.Write([]byte(`[{"id":"held","state":"EVALUATING"}]`))
				case "/api/v1/incidents/held":
					_, _ = w.Write([]byte(detail + tc.suffix))
				case "/api/v1/pause":
					_, _ = w.Write([]byte(`{"paused":false}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			out, err := runCommand(t, server.URL, "status")
			shown := strings.Contains(out, "incident held waits: waiting for the pool")
			unread := strings.Contains(out, "wait reasons of 1 incident could not be read")
			if err != nil || shown != tc.readable || unread == tc.readable {
				t.Fatalf("status %q, error %v", out, err)
			}
		})
	}
}

func TestWithheldAssessmentShowsUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trail := []*types.AuditEntry{{Action: "recovery-available-again"}, {FromState: types.StateEvaluating, ToState: types.StateEvaluating, Action: "recovery-unavailable", Result: "older denial"}}
		if !strings.HasSuffix(r.URL.Path, "/diagnostics") {
			trail = types.WithholdDetails(trail)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"incident": types.Incident{ID: "held", State: types.StateEvaluating}, "audit": trail})
	}))
	defer server.Close()
	out, err := runCommand(t, server.URL, "incidents", "show", "held")
	if err != nil || !strings.Contains(out, "recovery:  unknown\n") || strings.Contains(out, "reason:    ") || !strings.Contains(out, "--details") {
		t.Errorf("ordinary: %v\n%s", err, out)
	}
	out, err = runCommand(t, server.URL, "incidents", "show", "held", "--details")
	if err != nil || !strings.Contains(out, "recovery:  unavailable [policy]") || !strings.Contains(out, "reason:    older denial") || strings.Contains(out, "recovery:  unknown") {
		t.Errorf("details: %v\n%s", err, out)
	}
}

func TestRepeatReadinessHold(t *testing.T) {
	for _, kind := range []string{types.HeldForRepeatReadiness, types.HeldForReplacementRepeat} {
		x := types.StateExecuting
		inc := &types.Incident{State: x}
		h := &types.AuditEntry{FromState: x, ToState: x, Action: "recovery-held"}
		if currentHold(inc, "", []*types.AuditEntry{h}) != nil {
			t.Fatal("unrelated hold shown while executing")
		}
		h.Params = map[string]string{types.HeldForParam: kind}
		if currentHold(inc, "", []*types.AuditEntry{h}) != h {
			t.Fatal("missing repeat wait")
		}
		for _, action := range []string{"add-first-delete-intent", "remove-first-delete-repeated", "remove-first-resizing", "remove-first-done"} {
			if currentHold(inc, "", []*types.AuditEntry{h, {FromState: x, ToState: x, Action: action}}) != nil {
				t.Errorf("wait after %s", action)
			}
		}
		inc.State = types.StateEvaluating
		if currentHold(inc, "", []*types.AuditEntry{h, {FromState: x, ToState: inc.State, Action: "recover", Result: "controller restarted mid-step; re-evaluating (idempotent action IDs)"}}) != h {
			t.Fatal("restart lost the repeat hold")
		}
	}
}

func TestIncidentsStepMode(t *testing.T) {
	for _, tc := range []struct {
		mode               types.StepMode
		label              string
		openDry, unchecked bool
	}{
		{"", "not recorded", true, false},
		{types.StepNotRecorded, "not recorded", false, false},
		{types.StepLive, "live", true, false},
		{types.StepDryRun, "dry run", false, true},
		{types.StepMixed, "partly dry run", false, false},
		{types.StepUnreadable, "could not be read", true, false},
		{"future", "future", false, false},
		{"next\nrow", `"next\nrow"`, false, false},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			inc := &types.Incident{ID: "inc-mode", State: types.StateResolved, StepMode: tc.mode, DryRun: tc.openDry, RecoveryNotChecked: tc.unchecked, OpenedAt: time.Now()}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/incidents" {
					_ = json.NewEncoder(w).Encode([]*types.Incident{inc})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"incident": inc})
			}))
			defer server.Close()
			open := "live"
			if tc.openDry {
				open = "dry run"
			}
			for _, args := range [][]string{{"incidents"}, {"incidents", "show", inc.ID}} {
				out, err := runCommand(t, server.URL, args...)
				if err != nil {
					t.Fatal(err)
				}
				list := len(args) == 1
				label := "Step mode so far · " + tc.label
				showOpen := tc.mode != types.StepUnreadable
				if list {
					label = "  " + tc.label
					showOpen = tc.label == "not recorded"
				}
				if !strings.Contains(out, "Step mode so far") || !strings.Contains(out, label) || strings.Contains(out, "Mode at open") != showOpen ||
					showOpen && !strings.Contains(out, "Mode at open · "+open) || strings.Contains(out, "Recovery not checked") != tc.unchecked ||
					strings.Contains(out, "dry-run:") {
					t.Errorf("%v: unexpected mode display\n%s", args, out)
				}
			}
		})
	}
}
