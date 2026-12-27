// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/storeexit"
)

var readinessNow = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func postgresInstallation() *kubeneuronv1alpha1.KubeNeuron {
	return &kubeneuronv1alpha1.KubeNeuron{
		ObjectMeta: metav1.ObjectMeta{Name: "kn"},
		Spec: kubeneuronv1alpha1.KubeNeuronSpec{
			Namespace:     "kube-neuron",
			WorkflowStore: kubeneuronv1alpha1.WorkflowStoreSpec{Type: "Postgres"},
		},
	}
}

func controllerPairDeployment(ready int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "kn-controller", Namespace: "kube-neuron", Generation: 2},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/component": "controller"}},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration:  2,
			Replicas:            2,
			UpdatedReplicas:     2,
			ReadyReplicas:       ready,
			AvailableReplicas:   ready,
			UnavailableReplicas: 2 - ready,
		},
	}
}

// controllerPod is a running controller Pod; leader sets its Ready
// condition, and mutate adjusts the container status.
func controllerPod(name string, leader bool, mutate func(*corev1.ContainerStatus)) *corev1.Pod {
	ready := corev1.ConditionFalse
	if leader {
		ready = corev1.ConditionTrue
	}
	status := corev1.ContainerStatus{
		Name:    "controller",
		Ready:   leader,
		Started: ptr.To(true),
		State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(readinessNow.Add(-time.Hour))}},
	}
	if mutate != nil {
		mutate(&status)
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-neuron", Labels: map[string]string{"app.kubernetes.io/component": "controller"}},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}},
			ContainerStatuses: []corev1.ContainerStatus{status},
		},
	}
}

func restartedAgo(ago time.Duration) func(*corev1.ContainerStatus) {
	return func(status *corev1.ContainerStatus) {
		status.RestartCount = 1
		status.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   1,
			FinishedAt: metav1.NewTime(readinessNow.Add(-ago)),
		}
	}
}

func crashLooping(status *corev1.ContainerStatus) {
	restartedAgo(40 * time.Second)(status)
	status.RestartCount = 4
	status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
}

func controllerReplicasReadyFor(t *testing.T, installation *kubeneuronv1alpha1.KubeNeuron, deployment *appsv1.Deployment, now time.Time, pods ...*corev1.Pod) (bool, string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := make([]client.Object, 0, len(pods))
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	r := &KubeNeuronReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Scheme: scheme}
	ready, message, err := r.controllerReplicasReady(context.Background(), installation, deployment, now)
	if err != nil {
		t.Fatal(err)
	}
	return ready, message
}

func TestPostgresControllerPairReadyWithLeaderAndSettledStandby(t *testing.T) {
	ready, message := controllerReplicasReadyFor(t, postgresInstallation(), controllerPairDeployment(2), readinessNow,
		controllerPod("kn-controller-a", true, nil), controllerPod("kn-controller-b", false, restartedAgo(time.Hour)))
	if !ready {
		t.Fatalf("leader and settled standby: not ready: %s", message)
	}
}

// Both Pods run and have settled, but only the leader is ready: what a
// controller image older than the operator does, whose standby never passes
// its readiness probe and whose API port is closed.
func TestPostgresControllerPairNotReadyWithOnlyTheLeaderReady(t *testing.T) {
	ready, message := controllerReplicasReadyFor(t, postgresInstallation(), controllerPairDeployment(1), readinessNow,
		controllerPod("kn-controller-a", true, nil), controllerPod("kn-controller-b", false, restartedAgo(time.Hour)))
	if ready || !strings.HasPrefix(message, "only 1 of 2 controller pods is ready.") || !strings.Contains(message, "update spec.controller.image") ||
		!strings.HasSuffix(message, "Otherwise the standby pod kn-controller-b cannot reach PostgreSQL or the leader on port 9444, which a NetworkPolicy can block. Its log says which, run: kubectl -n "+controllerPairDeployment(1).Namespace+" logs kn-controller-b") {
		t.Fatalf("ready=%v message %q", ready, message)
	}
}

func evicted(name string) *corev1.Pod {
	pod := controllerPod(name, false, nil)
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Reason = "Evicted"
	pod.Status.Conditions = nil
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}
	return pod
}

func TestPostgresControllerPairIgnoresEvictedPods(t *testing.T) {
	// The kubelet evicted a controller Pod; it stays in the API until it is
	// garbage-collected, and its ReplicaSet has already replaced it.
	ready, message := controllerReplicasReadyFor(t, postgresInstallation(), controllerPairDeployment(2), readinessNow,
		controllerPod("kn-controller-a", true, nil), controllerPod("kn-controller-b", false, nil), evicted("kn-controller-c"))
	if !ready {
		t.Fatalf("healthy pair with an evicted Pod: not ready: %s", message)
	}
	finished := controllerPod("kn-controller-d", false, nil)
	finished.Status.Phase = corev1.PodSucceeded
	ready, message = controllerReplicasReadyFor(t, postgresInstallation(), controllerPairDeployment(2), readinessNow,
		controllerPod("kn-controller-a", true, nil), controllerPod("kn-controller-b", false, nil), finished)
	if !ready {
		t.Fatalf("healthy pair with a succeeded Pod: not ready: %s", message)
	}
	// No replacement yet: the evicted Pod does not stand in for the standby.
	ready, message = controllerReplicasReadyFor(t, postgresInstallation(), controllerPairDeployment(2), readinessNow,
		controllerPod("kn-controller-a", true, nil), evicted("kn-controller-c"))
	if ready || message != "the controller deployment has 1 of 2 pods" {
		t.Fatalf("evicted standby without replacement: ready=%v %q", ready, message)
	}
}

func TestPostgresControllerPairNotReady(t *testing.T) {
	leader := func() *corev1.Pod { return controllerPod("kn-controller-a", true, nil) }
	for _, tc := range []struct {
		name       string
		deployment *appsv1.Deployment
		pods       []*corev1.Pod
		want       string
	}{{
		name:       "no leader",
		deployment: controllerPairDeployment(0),
		pods:       []*corev1.Pod{controllerPod("kn-controller-a", false, nil), controllerPod("kn-controller-b", false, nil)},
		want:       "no controller pod is ready",
	}, {
		name: "pods of an old generation remain",
		deployment: func() *appsv1.Deployment {
			d := controllerPairDeployment(2)
			d.Status.UpdatedReplicas = 1
			return d
		}(),
		pods: []*corev1.Pod{leader(), controllerPod("kn-controller-b", false, nil)},
		want: "is still replacing its pods",
	}, {
		name:       "standby missing",
		deployment: controllerPairDeployment(2),
		pods:       []*corev1.Pod{leader()},
		want:       "has 1 of 2 pods",
	}, {
		name:       "standby crash-looping",
		deployment: controllerPairDeployment(2),
		pods:       []*corev1.Pod{leader(), controllerPod("kn-controller-b", false, crashLooping)},
		want:       "controller pod kn-controller-b is not running: container controller is waiting (CrashLoopBackOff)",
	}, {
		name:       "standby cannot pull its image",
		deployment: controllerPairDeployment(2),
		pods: []*corev1.Pod{leader(), controllerPod("kn-controller-b", false, func(s *corev1.ContainerStatus) {
			s.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
		})},
		want: "ImagePullBackOff",
	}, {
		name:       "standby restarted recently",
		deployment: controllerPairDeployment(2),
		pods:       []*corev1.Pod{leader(), controllerPod("kn-controller-b", false, restartedAgo(3*time.Minute))},
		want:       "controller pod kn-controller-b restarted 3m ago after its controller exited with status 1. The installation reports Ready after 10m without another restart",
	}, {
		name:       "standby not started",
		deployment: controllerPairDeployment(2),
		pods: []*corev1.Pod{leader(), controllerPod("kn-controller-b", false, func(s *corev1.ContainerStatus) {
			s.Started = ptr.To(false)
		})},
		want: "controller pod kn-controller-b is still starting",
	}, {
		name:       "standby pending",
		deployment: controllerPairDeployment(2),
		pods: []*corev1.Pod{leader(), func() *corev1.Pod {
			p := controllerPod("kn-controller-b", false, nil)
			p.Status.Phase = corev1.PodPending
			return p
		}()},
		want: "controller pod kn-controller-b is Pending",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			ready, message := controllerReplicasReadyFor(t, postgresInstallation(), tc.deployment, readinessNow, tc.pods...)
			if ready || !strings.Contains(message, tc.want) {
				t.Fatalf("ready=%v message %q, want not ready with %q", ready, message, tc.want)
			}
		})
	}
}

// A crash-looping container is Running for a moment between back-offs. Each
// moment must still read as not ready, so the condition does not flicker.
func TestPostgresControllerPairCrashLoopDoesNotFlicker(t *testing.T) {
	deployment := controllerPairDeployment(2)
	leader := controllerPod("kn-controller-a", true, nil)
	now := readinessNow
	backOff := 10 * time.Second
	for attempt := 1; attempt <= 8; attempt++ {
		// Waiting through the back-off after a crash.
		crashed := now
		waiting := controllerPod("kn-controller-b", false, func(s *corev1.ContainerStatus) {
			s.RestartCount = int32(attempt)
			s.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.NewTime(crashed)}
			s.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		})
		if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, now.Add(backOff/2), leader, waiting); ready {
			t.Fatalf("attempt %d, waiting: ready (%s)", attempt, message)
		}
		// Running again, just after the back-off, before the next crash.
		now = now.Add(backOff)
		running := controllerPod("kn-controller-b", false, func(s *corev1.ContainerStatus) {
			s.RestartCount = int32(attempt)
			s.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.NewTime(crashed)}
		})
		if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, now.Add(time.Second), leader, running); ready {
			t.Fatalf("attempt %d, running between crashes after a %s back-off: ready (%s)", attempt, backOff, message)
		}
		now = now.Add(5 * time.Second)
		backOff = min(2*backOff, 5*time.Minute)
	}
	// Once it stays up past the settling period, the pair is ready.
	settled := controllerPod("kn-controller-b", false, restartedAgo(controllerPodSettled+time.Second))
	if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, readinessNow, leader, settled); !ready {
		t.Fatalf("settled standby: not ready: %s", message)
	}
}

// SQLite keeps the plain availability rule: its one replica must be available.
func TestSQLiteControllerReadinessIsAvailability(t *testing.T) {
	installation := postgresInstallation()
	installation.Spec.WorkflowStore.Type = "SQLite"
	deployment := controllerPairDeployment(2)
	deployment.Spec.Replicas = ptr.To(int32(1))
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 0, UnavailableReplicas: 1}
	if ready, message := controllerReplicasReadyFor(t, installation, deployment, readinessNow); ready || !strings.Contains(message, "not fully available") {
		t.Fatalf("ready=%v message %q", ready, message)
	}
	deployment.Status.AvailableReplicas, deployment.Status.UnavailableReplicas = 1, 0
	if ready, message := controllerReplicasReadyFor(t, installation, deployment, readinessNow); !ready {
		t.Fatalf("available SQLite replica: not ready: %s", message)
	}
}

// A SQLite controller that cannot open its store says why in its termination
// message, and the Ready condition carries it. While the controller runs, as
// during a migration after the volume was enlarged, an earlier message is
// not repeated.
func TestSQLiteControllerNotReadySaysWhyItExited(t *testing.T) {
	installation := postgresInstallation()
	installation.Spec.WorkflowStore.Type = "SQLite"
	deployment := controllerPairDeployment(0)
	deployment.Spec.Replicas = ptr.To(int32(1))
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, UnavailableReplicas: 1}
	why := storeexit.NotEnoughSpace("1.3 GiB", "819 MiB", 41)
	refused := func(s *corev1.ContainerStatus) {
		crashLooping(s)
		s.LastTerminationState.Terminated.Message = why + "\n"
	}
	const plain = "controller deployment is not fully available at its current generation"
	const unrecognisedExit = "it wrote a reason the operator does not repeat; kubectl describe pod and kubectl logs --previous show why"
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		want string
	}{{
		name: "crash-looping",
		pod:  controllerPod("kn-controller-a", false, refused),
		want: plain + ". Controller pod kn-controller-a stopped: " + why,
	}, {
		name: "just exited",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			s.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: why}}
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + why,
	}, {
		name: "migrating after the cause was fixed",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			refused(s)
			s.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(readinessNow.Add(-time.Minute))}}
		}),
		want: plain,
	}, {
		name: "older image without a message",
		pod:  controllerPod("kn-controller-a", false, crashLooping),
		want: plain,
	}, {
		name: "message from another container",
		pod: func() *corev1.Pod {
			p := controllerPod("kn-controller-a", false, refused)
			p.Status.ContainerStatuses[0].Name = "sidecar"
			return p
		}(),
		want: plain,
	}, {
		name: "store did not open",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			crashLooping(s)
			s.LastTerminationState.Terminated.Message = storeexit.OpenFailed
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + storeexit.OpenFailed,
	}, {
		name: "failed build after earlier migrations committed",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			crashLooping(s)
			s.LastTerminationState.Terminated.Message = storeexit.RolledBack(48, 47)
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + storeexit.RolledBack(48, 47),
	}, {
		name: "refused restart after earlier migrations committed",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			crashLooping(s)
			s.LastTerminationState.Terminated.Message = storeexit.NotEnoughSpace("2.5 GiB", "1.0 GiB", 47)
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + storeexit.NotEnoughSpace("2.5 GiB", "1.0 GiB", 47),
	}, {
		// An older image put the cause of a failed open in its message.
		name: "older image with the cause in its message",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			crashLooping(s)
			s.LastTerminationState.Terminated.Message = "could not open the workflow store: dependency-marker-7f3a"
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + unrecognisedExit,
	}, {
		name: "space sentence with more after it",
		pod: controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
			crashLooping(s)
			s.LastTerminationState.Terminated.Message = why + " dependency-marker-7f3a"
		}),
		want: plain + ". Controller pod kn-controller-a stopped: " + unrecognisedExit,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			ready, message := controllerReplicasReadyFor(t, installation, deployment, readinessNow, tc.pod)
			if ready || message != tc.want {
				t.Fatalf("ready=%v message %q, want not ready with %q", ready, message, tc.want)
			}
		})
	}
	// Without a selector no Pod is read: an empty one matches every Pod in
	// the namespace.
	deployment.Spec.Selector = nil
	if ready, message := controllerReplicasReadyFor(t, installation, deployment, readinessNow, controllerPod("kn-controller-a", false, refused)); ready || message != plain {
		t.Fatalf("without a selector: ready=%v message %q, want not ready with %q", ready, message, plain)
	}
}

// A replica that loses the Lease exits 0 and restarts as the standby. That
// restart does not hold the pair back; a crash (non-zero exit) does.
func TestPostgresControllerPairFailoverRestartIsHealthy(t *testing.T) {
	deployment := controllerPairDeployment(2)
	newLeader := controllerPod("kn-controller-b", true, nil)
	formerLeader := controllerPod("kn-controller-a", false, func(s *corev1.ContainerStatus) {
		restartedAgo(20 * time.Second)(s)
		s.LastTerminationState.Terminated.ExitCode = 0
	})
	if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, readinessNow, newLeader, formerLeader); !ready {
		t.Fatalf("after a change of leader: not ready: %s", message)
	}
	crashed := controllerPod("kn-controller-a", false, restartedAgo(20*time.Second))
	if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, readinessNow, newLeader, crashed); ready ||
		!strings.Contains(message, "restarted 20s ago after its controller exited with status 1") {
		t.Fatalf("after a crash: ready=%v message %q", ready, message)
	}
	if ready, message := controllerReplicasReadyFor(t, postgresInstallation(), deployment, readinessNow.Add(controllerPodSettled), newLeader, crashed); !ready {
		t.Fatalf("10m after a crash: not ready: %s", message)
	}
}
