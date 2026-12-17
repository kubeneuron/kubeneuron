// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
)

// controllerLease is the controller's Lease held by holder ("" for none,
// as on SQLite) with the schema mark value written by pod; no value leaves
// the mark out.
func controllerLease(holder, value, pod string) *coordinationv1.Lease {
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{
		Name: "kn-controller", Namespace: "kube-neuron",
		Annotations: map[string]string{"kubeneuron.io/store-generation": "4"},
	}}
	if holder != "" {
		lease.Spec.HolderIdentity = ptr.To(holder)
	}
	if value != "" {
		lease.Annotations[storeschema.Annotation] = value
		lease.Annotations[storeschema.PodAnnotation] = pod
	}
	return lease
}

// readinessWithLease runs controllerReplicasReady with the Lease read
// through the uncached reader, as the operator reads it.
func readinessWithLease(t *testing.T, installation *kubeneuronv1alpha1.KubeNeuron, deployment *appsv1.Deployment, lease *coordinationv1.Lease, pods ...*corev1.Pod) (bool, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{}
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	if lease != nil {
		objects = append(objects, lease)
	}
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &KubeNeuronReconciler{Client: cached, APIReader: live, Scheme: scheme}
	ready, message, err := r.controllerReplicasReady(context.Background(), installation, deployment, readinessNow)
	if err != nil {
		t.Fatal(err)
	}
	return ready, message
}

// The leader keeps the standby out while the workflow database has lost its
// schema; the Ready condition names that cause instead of the standby's
// reachability, whichever pods are ready.
func TestPostgresControllerPairNotReadyNamesAnUnusableStore(t *testing.T) {
	leader := controllerPod("kn-controller-a", true, nil)
	standby := controllerPod("kn-controller-b", false, nil)
	for mark, want := range map[string]string{
		storeschema.NoTables:                storeschema.ReadyMessage(storeschema.NoTables),
		storeschema.OtherVersion + "/40/41": storeschema.ReadyMessage(storeschema.OtherVersion + "/40/41"),
		// A newer controller's mark, or a damaged one: not usable, and the
		// value is not repeated.
		"tables-on-fire":                     storeschema.UnknownReadyMessage,
		storeschema.OtherVersion + "/x/41":   storeschema.UnknownReadyMessage,
		storeschema.OtherVersion + "/040/41": storeschema.UnknownReadyMessage,
		storeschema.OtherVersion:             storeschema.UnknownReadyMessage,
	} {
		if want == "" {
			t.Fatalf("no Ready message for %q", mark)
		}
		for _, readyPods := range []int32{1, 2} {
			ready, message := readinessWithLease(t, postgresInstallation(), controllerPairDeployment(readyPods), controllerLease("kn-controller-a", mark, "kn-controller-a"), leader, standby)
			if ready || message != want {
				t.Fatalf("%s with %d ready pods: ready=%v %q, want %q", mark, readyPods, ready, message, want)
			}
		}
	}
	if _, message := readinessWithLease(t, postgresInstallation(), controllerPairDeployment(2), controllerLease("kn-controller-a", storeschema.OtherVersion+"/40/41", "kn-controller-a"), leader, standby); !strings.Contains(message, " 40,") || !strings.Contains(message, " 41") {
		t.Fatalf("message without the versions: %q", message)
	}
}

// No mark, a mark of a Pod that is gone (an older controller image replaced
// the one that wrote it), a mark of a Pod that no longer holds the Lease (an
// older image took the lead), a Lease that does not exist and one that
// cannot be read leave the readiness as before.
func TestPostgresControllerPairIgnoresStaleOrMissingSchemaMarks(t *testing.T) {
	leader := controllerPod("kn-controller-a", true, nil)
	standby := controllerPod("kn-controller-b", false, nil)
	terminating := controllerPod("kn-controller-a", true, nil)
	terminating.DeletionTimestamp = ptr.To(metav1.NewTime(readinessNow))
	terminating.Finalizers = []string{"test"}
	for name, lease := range map[string]*coordinationv1.Lease{
		"no mark":      controllerLease("kn-controller-a", "", ""),
		"pod gone":     controllerLease("kn-controller-a", storeschema.NoTables, "kn-controller-old"),
		"no writer":    controllerLease("kn-controller-a", storeschema.NoTables, ""),
		"writer led":   controllerLease("kn-controller-b", storeschema.NoTables, "kn-controller-a"),
		"unknown, led": controllerLease("kn-controller-b", "tables-on-fire", "kn-controller-a"),
		"no lease":     nil,
	} {
		ready, message := readinessWithLease(t, postgresInstallation(), controllerPairDeployment(2), lease, leader, standby)
		if !ready {
			t.Errorf("%s: healthy pair not ready: %s", name, message)
		}
		ready, message = readinessWithLease(t, postgresInstallation(), controllerPairDeployment(1), lease, leader, standby)
		if ready || !strings.HasPrefix(message, "only 1 of 2 controller pods is ready.") {
			t.Errorf("%s: standby not ready: ready=%v %q", name, ready, message)
		}
	}
	// A Lease the reader cannot read, here a kind its scheme lacks.
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(leader, standby).Build()
	r := &KubeNeuronReconciler{Client: c, APIReader: c, Scheme: scheme}
	if ready, message, err := r.controllerReplicasReady(context.Background(), postgresInstallation(), controllerPairDeployment(2), readinessNow); !ready || err != nil {
		t.Fatalf("unreadable Lease: ready=%v %q %v", ready, message, err)
	}
	if message := r.storeSchemaMessage(context.Background(), postgresInstallation(), []corev1.Pod{*terminating}); message != "" {
		t.Fatalf("mark of a terminating Pod read as %q", message)
	}
}

// The single SQLite controller stays available on a store that lost its
// schema; the Ready condition says so.
func TestSQLiteControllerNotReadyNamesAnUnusableStore(t *testing.T) {
	installation := postgresInstallation()
	installation.Spec.WorkflowStore.Type = "SQLite"
	deployment := controllerPairDeployment(1)
	deployment.Spec.Replicas = ptr.To(int32(1))
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	pod := controllerPod("kn-controller-a", true, nil)
	ready, message := readinessWithLease(t, installation, deployment, controllerLease("", storeschema.NoTables, "kn-controller-a"), pod)
	if want := storeschema.ReadyMessage(storeschema.NoTables); ready || message != want {
		t.Fatalf("ready=%v %q, want %q", ready, message, want)
	}
	if ready, message := readinessWithLease(t, installation, deployment, controllerLease("", storeschema.NoTables, "kn-controller-z"), pod); !ready {
		t.Fatalf("stale mark: not ready: %s", message)
	}
	if ready, message := readinessWithLease(t, installation, deployment, controllerLease("", "", ""), pod); !ready {
		t.Fatalf("no mark: not ready: %s", message)
	}
}

// The agents lose their registration while the store is unusable, since the
// leader refuses their routes too; the Ready condition still names the store,
// not the agents, for a PostgreSQL pair (standby not ready, or both ready
// between two checks) and for the single SQLite controller.
func TestUnusableStoreIsNamedBeforeAgentsThatAreNotReady(t *testing.T) {
	for _, c := range []struct {
		storeType string
		ready     int32
	}{{"Postgres", 1}, {"Postgres", 2}, {"SQLite", 1}} {
		storeType := c.storeType
		installation := testKubeNeuron()
		installation.Name, installation.Spec.Namespace = "kn", "kube-neuron"
		installation.Spec.Safety.NodeLevelActions = false
		installation.Spec.WorkflowStore.Type = storeType
		owner := metav1.OwnerReference{
			APIVersion: kubeneuronv1alpha1.GroupVersion.String(), Kind: "KubeNeuron",
			Name: installation.Name, UID: installation.UID, Controller: ptr.To(true),
		}
		deployment := controllerPairDeployment(c.ready)
		pods := []client.Object{controllerPod("kn-controller-a", true, nil), controllerPod("kn-controller-b", false, nil)}
		if storeType == "SQLite" {
			deployment.Spec.Replicas = ptr.To(int32(1))
			deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
			pods = pods[:1]
		}
		deployment.OwnerReferences = []metav1.OwnerReference{owner}
		objects := append([]client.Object{deployment}, pods...)
		for _, wanted := range agentDaemonSets(installation, &Snapshot{}) {
			objects = append(objects, &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: installation.Spec.Namespace, Generation: 1, OwnerReferences: []metav1.OwnerReference{owner}},
				Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 2,
					CurrentNumberScheduled: 2, UpdatedNumberScheduled: 2, NumberAvailable: 0, NumberUnavailable: 2},
			})
		}
		holder := "kn-controller-a"
		if storeType == "SQLite" {
			holder = ""
		}
		for _, lease := range []*coordinationv1.Lease{controllerLease(holder, storeschema.NoTables, "kn-controller-a"), controllerLease(holder, "", "")} {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, coordinationv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, lease)...).Build()
			r := &KubeNeuronReconciler{Client: cached, APIReader: live, Scheme: scheme}
			ready, message, err := r.workloadsReady(context.Background(), installation)
			if err != nil {
				t.Fatal(err)
			}
			marked := lease.Annotations[storeschema.Annotation] != ""
			switch {
			case marked && (ready || message != storeschema.ReadyMessage(storeschema.NoTables)):
				t.Fatalf("%s, %d ready, store mark, agents not ready: ready=%v %q, want the store's message", storeType, c.ready, ready, message)
			case !marked && c.ready == 1 && storeType == "Postgres" && (ready || !strings.HasPrefix(message, "only 1 of 2 controller pods is ready.")):
				t.Fatalf("%s, no mark, standby not ready: ready=%v %q, want the standby's message", storeType, ready, message)
			case !marked && (storeType == "SQLite" || c.ready == 2) && (ready || !strings.HasPrefix(message, "agent daemonset ")):
				t.Fatalf("%s, %d ready, no mark, agents not ready: ready=%v %q, want the agents' message", storeType, c.ready, ready, message)
			}
		}
	}
}
