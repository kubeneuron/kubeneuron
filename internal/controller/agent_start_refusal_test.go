// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// agentDaemonSets are the agent DaemonSets of the installation fleet, as the
// controller's --agent-daemonset flag lists them.
var agentDaemonSets = []string{"fleet-agent", "fleet-agent-detect", "fleet-agent-detect-journal-var", "fleet-agent-detect-journal-run"}

// refusalDaemonSet is an agent DaemonSet that the installation with owner
// owns.
func refusalDaemonSet(name, uid, owner string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-neuron", UID: apitypes.UID(uid), OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "kubeneuron.io/v1alpha1", Kind: "KubeNeuron", Name: "fleet", UID: apitypes.UID(owner), Controller: ptr.To(true)}}},
		Spec: appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "agent"}}},
	}
}

// refusalPod is an agent Pod on node that the DaemonSet with uid dsUID
// controls, its agent container in status.
func refusalPod(name, node, dsName, dsUID string, status corev1.ContainerStatus) *corev1.Pod {
	status.Name = "agent"
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-neuron", Labels: map[string]string{"app": "agent"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: dsName, UID: apitypes.UID(dsUID), Controller: ptr.To(true)}}},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{status}},
	}
}

// exited is a container that the kubelet has not restarted yet after it
// exited with code; restarting is one it waits to restart.
func exited(code int32, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}}
}

func restarting(code int32, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}},
	}
}

// running is a container, not ready, that the kubelet started at started
// after restarts earlier ones, the last of which exited with code.
func running(started time.Time, restarts, code int32) corev1.ContainerStatus {
	status := corev1.ContainerStatus{RestartCount: restarts,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}}}
	if restarts > 0 {
		status.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: code}
	}
	return status
}

// Each node whose agent Pod last exited with 78 or 79 is named with its
// cause, whichever agent DaemonSet of the installation runs it, journal
// variants included, and whatever the agent wrote as its termination
// message: the agents of rc.1 and rc.2 write none. So is one whose restarted
// agent runs, not ready yet, for less than a minute: it may be about to exit
// again. A node whose agent is ready, has run longer, or exited otherwise,
// is not named, nor one of Pods that are going away or that the installation
// does not own.
func TestAgentStartRefusalsPerNode(t *testing.T) {
	// The exit codes of agents that refuse to start, the same since rc.1.
	if inventory.ExitSMIMissing != 78 || inventory.ExitDriverUnavailable != 79 {
		t.Fatalf("exit codes = %d, %d; agents since rc.1 exit with 78 and 79", inventory.ExitSMIMissing, inventory.ExitDriverUnavailable)
	}
	now := time.Now()
	ready := running(now.Add(-time.Hour), 3, 79)
	ready.Ready = true
	leaving := refusalPod("leaving", "n7", "fleet-agent", "uid-ds", exited(78, ""))
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.Now()), []string{"example.com/hold"}
	unscheduled := refusalPod("unscheduled", "", "fleet-agent", "uid-ds", exited(78, ""))
	orphan := refusalPod("orphan", "n10", "fleet-agent", "uid-ds", exited(78, ""))
	orphan.OwnerReferences = nil
	sidecar := refusalPod("sidecar", "n11", "fleet-agent", "uid-ds", running(now, 0, 0))
	sidecar.Status.ContainerStatuses = append(sidecar.Status.ContainerStatuses, corev1.ContainerStatus{Name: "proxy",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 78}}})
	client := fake.NewClientset(
		refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
		refusalDaemonSet("fleet-agent-detect-journal-var", "uid-journal", "uid-a"),
		// A DaemonSet by a listed name that another installation owns.
		refusalDaemonSet("fleet-agent-detect", "uid-other", "uid-b"),
		// An agent of rc.1 or rc.2: no termination message.
		refusalPod("a1", "n1", "fleet-agent", "uid-ds", exited(78, "")),
		refusalPod("a2", "n2", "fleet-agent", "uid-ds", restarting(79, "")),
		// An agent that writes a termination message, of the journal variant.
		refusalPod("j3", "n3", "fleet-agent-detect-journal-var", "uid-journal",
			restarting(78, "SMIMissing: the agent does not start: it could not find nvidia-smi")),
		// The cause is its exit code, not what the agent wrote.
		refusalPod("a12", "n12", "fleet-agent", "uid-ds", restarting(79, "SMIMissing: something else")),
		// Restarted and running, not ready yet: between the back-off and
		// its next exit.
		refusalPod("a13", "n13", "fleet-agent", "uid-ds", running(now.Add(-5*time.Second), 3, 79)),
		// Recovered: ready again, or running for an hour, not ready for
		// another cause.
		refusalPod("a4", "n4", "fleet-agent", "uid-ds", ready),
		refusalPod("a14", "n14", "fleet-agent", "uid-ds", running(now.Add(-time.Hour), 3, 78)),
		// Started for the first time and not ready yet.
		refusalPod("a5", "n5", "fleet-agent", "uid-ds", running(now.Add(-5*time.Second), 0, 0)),
		// Another exit.
		refusalPod("a6", "n6", "fleet-agent", "uid-ds", restarting(1, "")),
		refusalPod("a15", "n15", "fleet-agent", "uid-ds", running(now.Add(-5*time.Second), 3, 1)),
		leaving, unscheduled, orphan, sidecar,
		// An agent of another variant has started on the node.
		refusalPod("j8", "n8", "fleet-agent-detect-journal-var", "uid-journal", restarting(78, "")),
		refusalPod("a8", "n8", "fleet-agent", "uid-ds", ready),
		refusalPod("o9", "n9", "fleet-agent-detect", "uid-other", exited(78, "")),
	)
	c := &Controller{}
	c.ConfigureAgentStartRefusals(client, "kube-neuron", "uid-a", agentDaemonSets)
	got, err := c.agentStartRefusals(t.Context())
	want := map[string]string{"n1": "SMIMissing", "n2": "DriverUnavailable", "n3": "SMIMissing", "n12": "DriverUnavailable", "n13": "DriverUnavailable"}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("refusals = %v, %v; want %v", got, err, want)
	}
}

// A ready agent container names no refusal, however recently it started
// again after one, for the inventory diagnostic as for readiness.
func TestAReadyAgentContainerNamesNoRefusal(t *testing.T) {
	now := time.Now()
	ready := running(now.Add(-5*time.Second), 3, 78)
	if got := agentContainerRefusal(ready, now); got != "SMIMissing" {
		t.Fatalf("not ready yet: %q, want SMIMissing", got)
	}
	ready.Ready = true
	if got := agentContainerRefusal(ready, now); got != "" {
		t.Fatalf("ready: %q", got)
	}
}

// The Pods of all nodes are read once per inventory interval, for readiness
// and the summary alike; a reading from before the interval, or from a
// clock that has since gone back, is read again.
func TestAgentStartRefusedNodesReadOncePerInterval(t *testing.T) {
	reads := 0
	c := &Controller{agentStartRefusals: func(context.Context) (map[string]string, error) {
		reads++
		return map[string]string{"n1": "SMIMissing"}, nil
	}}
	for range 3 {
		if got := c.agentStartRefusedNodes(t.Context())["n1"]; got != "SMIMissing" || reads != 1 {
			t.Fatalf("refusal = %q after %d reads, want SMIMissing after 1", got, reads)
		}
	}
	for _, at := range []time.Time{time.Now().Add(-inventory.Interval), time.Now().Add(time.Hour)} {
		c.startRefusals.at = at
		before := reads
		if got := c.agentStartRefusedNodes(t.Context())["n1"]; got != "SMIMissing" || reads != before+1 {
			t.Fatalf("reading of %s: refusal = %q after %d reads, want a new read", at, got, reads-before)
		}
	}
	if got := (&Controller{}).agentStartRefusedNodes(t.Context()); got != nil {
		t.Fatalf("without Pods to read: %v", got)
	}
}

// Requests that come while the agent Pods are read wait for that reading
// and use it, rather than read them too: readiness for a fleet, asked all
// at once when the reading is out of date, reads them once.
func TestConcurrentRequestsReadTheAgentPodsOnce(t *testing.T) {
	const requests = 20
	var reads atomic.Int32
	c := &Controller{agentStartRefusals: func(context.Context) (map[string]string, error) {
		reads.Add(1)
		// A slow read: the other requests come while it lasts.
		time.Sleep(50 * time.Millisecond)
		return map[string]string{"n1": "SMIMissing"}, nil
	}}
	got := make([]string, requests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			<-start
			got[i] = c.agentStartRefusedNodes(t.Context())["n1"]
		})
	}
	close(start)
	wg.Wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d requests read the agent Pods %d times, want once", requests, n)
	}
	for i, refusal := range got {
		if refusal != "SMIMissing" {
			t.Fatalf("request %d: refusal = %q, want SMIMissing", i, refusal)
		}
	}
}

// A read that fails because its request went away names no node for that
// request only: the next request reads again.
func TestAReadItsRequestGaveUpIsLeftToTheNext(t *testing.T) {
	reads := 0
	c := &Controller{agentStartRefusals: func(ctx context.Context) (map[string]string, error) {
		reads++
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return map[string]string{"n1": "SMIMissing"}, nil
	}}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got := c.agentStartRefusedNodes(gone); got != nil || reads != 1 {
		t.Fatalf("request that went away: %v after %d reads", got, reads)
	}
	if got := c.agentStartRefusedNodes(t.Context())["n1"]; got != "SMIMissing" || reads != 2 {
		t.Fatalf("next request: refusal = %q after %d reads, want SMIMissing after 2", got, reads)
	}
}

// A failed read names no node, even one an earlier reading named, and is not
// repeated within the interval: neither the DaemonSet nor its Pods.
func TestAFailedAgentPodReadNamesNoNode(t *testing.T) {
	for _, tc := range []struct{ verb, resource string }{{"get", "daemonsets"}, {"list", "pods"}} {
		t.Run(tc.verb+" "+tc.resource, func(t *testing.T) {
			client := fake.NewClientset(refusalDaemonSet("fleet-agent", "uid-ds", "uid-a"),
				refusalPod("a1", "n1", "fleet-agent", "uid-ds", restarting(78, "")))
			fail, calls := false, 0
			client.PrependReactor(tc.verb, tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				calls++
				if fail {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: tc.resource}, "", errors.New("denied"))
				}
				return false, nil, nil
			})
			c := &Controller{log: slog.New(slog.DiscardHandler)}
			c.ConfigureAgentStartRefusals(client, "kube-neuron", "uid-a", agentDaemonSets[:1])
			if got := c.agentStartRefusedNodes(t.Context())["n1"]; got != "SMIMissing" || calls != 1 {
				t.Fatalf("refusal = %q after %d calls", got, calls)
			}
			c.startRefusals.at = c.startRefusals.at.Add(-inventory.Interval)
			fail = true
			for range 3 {
				if got := c.agentStartRefusedNodes(t.Context()); got != nil || calls != 2 {
					t.Fatalf("after a failed read: %v after %d calls, want none after 2", got, calls)
				}
			}
			snapshot, err := refusalSnapshotController(t, c).BuildDecisionSnapshot(t.Context(), "n1", decision.Request{Class: decision.ActionObserve})
			if err != nil || snapshot.AgentStartRefusal != "" {
				t.Fatalf("snapshot = %q, %v", snapshot.AgentStartRefusal, err)
			}
		})
	}
}

// refusalSnapshotController is c with a store that has nodes n1 and n2,
// whose agents never registered, so that a snapshot can be built for them.
func refusalSnapshotController(t *testing.T, c *Controller) *Controller {
	t.Helper()
	built, st := newIngestTestController(t)
	for _, node := range []string{"n1", "n2"} {
		if err := st.UpsertNode(t.Context(), &types.Node{Name: node, UID: node + "-uid"}); err != nil {
			t.Fatal(err)
		}
	}
	built.agentStartRefusals = c.agentStartRefusals
	built.startRefusals = c.startRefusals
	return built
}

// Readiness of a node whose agent does not start names why, also for a
// health check, a simulation and an autonomy plan; the controller's own
// reset admission is captured as before, without reading the agent Pods.
func TestReadinessSnapshotNamesWhyTheAgentDoesNotStart(t *testing.T) {
	reads := 0
	c := refusalSnapshotController(t, &Controller{agentStartRefusals: func(context.Context) (map[string]string, error) {
		reads++
		return map[string]string{"n1": "DriverUnavailable"}, nil
	}})
	snapshot, err := c.BuildDecisionSnapshot(t.Context(), "n1", decision.Request{Class: decision.ActionRemediate})
	if err != nil || snapshot.AgentStartRefusal != "" || reads != 0 {
		t.Fatalf("reset admission: refusal %q, %v, %d reads", snapshot.AgentStartRefusal, err, reads)
	}
	for _, class := range []decision.ActionClass{decision.ActionDiagnostic, decision.ActionSimulate, decision.ActionAutonomous} {
		snapshot, err := c.BuildDecisionSnapshot(t.Context(), "n1", decision.Request{Class: class})
		if err != nil || snapshot.AgentStartRefusal != "DriverUnavailable" {
			t.Fatalf("%s: refusal %q, %v", class, snapshot.AgentStartRefusal, err)
		}
		// The test gate is in DryRun, which blocks a health check first.
		got := decision.Evaluate(snapshot)
		if got.Permitted() || slices.Contains(got.ReasonCodes, decision.ReasonAgentStartRefused) ||
			!strings.HasPrefix(got.Explanation, "the agent on this node does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it. ") {
			t.Fatalf("%s: %s %v %q", class, got.State, got.ReasonCodes, got.Explanation)
		}
	}
	for node, want := range map[string]decision.ReasonCode{"n1": decision.ReasonAgentStartRefused, "n2": decision.ReasonNoHealthyAgent} {
		snapshot, err := c.BuildDecisionSnapshot(t.Context(), node, decision.Request{Class: decision.ActionObserve})
		if err != nil {
			t.Fatal(err)
		}
		if got := decision.Evaluate(snapshot); len(got.ReasonCodes) != 1 || got.ReasonCodes[0] != want {
			t.Fatalf("%s: %s %v, want %s", node, got.State, got.ReasonCodes, want)
		}
	}
	if reads != 1 {
		t.Fatalf("readiness of two nodes read the agent Pods %d times", reads)
	}
}

// Agents that do not start are named in the inventory summary with the
// number of their nodes, while others report GPUs or none does; with both
// causes, SMIMissing is named. A failed read leaves the summary as it was.
func TestInventorySummaryNamesAgentsThatDoNotStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		refused   map[string]string
		err       error
		reporting bool
		want      string
		nodes     int
	}{
		{"part of the fleet", map[string]string{"n2": "SMIMissing", "n3": "SMIMissing"}, nil, true, "SMIMissing", 2},
		{"a driver that does not answer", map[string]string{"n2": "DriverUnavailable"}, nil, true, "DriverUnavailable", 1},
		{"both causes", map[string]string{"n2": "DriverUnavailable", "n3": "DriverUnavailable", "n4": "SMIMissing"}, nil, true, "SMIMissing", 1},
		{"the whole fleet", map[string]string{"n1": "SMIMissing", "n2": "SMIMissing"}, nil, false, "SMIMissing", 2},
		{"none", map[string]string{}, nil, true, "", 0},
		{"failed read", nil, errors.New("denied"), true, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := storesqlite.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			s := &fleetSummaryStore{Store: st}
			if tc.reporting {
				s.nodes = []*types.Node{{Name: "n1", UID: "uid-1", AgentLastSeen: time.Now(), GPUs: []types.GPUInfo{{UUID: "GPU-a"}}}}
			}
			p := &fleetSummaryPlatform{topoObservingPlatform: wholeDeviceTopologyPlatform(), nodes: []types.Node{{Name: "n1", UID: "uid-1"}}}
			c := New(s, nil, nil, nil, nil, p, nil, nil, slog.Default())
			c.agentStartRefusals = func(context.Context) (map[string]string, error) { return tc.refused, tc.err }
			got, err := c.InventorySummary(t.Context())
			if err != nil || got.Diagnostic != tc.want || got.DiagnosticNodes != tc.nodes {
				t.Fatalf("summary = %+v, %v; want %q on %d nodes", got, err, tc.want, tc.nodes)
			}
			if tc.want == "" {
				return
			}
			parsed, err := inventory.Parse(inventory.Merge(nil, got), time.Now())
			if err != nil || parsed.Diagnostic != tc.want || parsed.DiagnosticNodes != tc.nodes {
				t.Fatalf("parsed = %+v, %v", parsed, err)
			}
		})
	}
}
