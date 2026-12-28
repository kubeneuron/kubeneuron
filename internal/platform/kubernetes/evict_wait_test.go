// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubeneuron/kubeneuron/internal/platform"
)

func withHostPath(p *corev1.Pod, path string) *corev1.Pod {
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
		Name:         "dev",
		VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path}},
	})
	return p
}

func TestNodeWorkloadsCountsHostPathDevicePods(t *testing.T) {
	cases := []struct {
		pod  *corev1.Pod
		want bool
	}{
		{withHostPath(pod("nvidia0", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/nvidia0"), true},
		{withHostPath(pod("nvidiactl", controllerRef("Job"), corev1.PodRunning, false), "/dev/nvidiactl"), true},
		{withHostPath(pod("whole-dev", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/"), true},
		{withHostPath(pod("amd", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/kfd"), true},
		{withHostPath(pod("dri", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/dri/renderD128"), true},
		{withHostPath(pod("neuron", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/neuron0"), true},
		{withHostPath(pod("bare", nil, corev1.PodRunning, false), "/dev/nvidia0"), true},
		{withHostPath(pod("device-plugin", controllerRef("DaemonSet"), corev1.PodRunning, false), "/dev/nvidia0"), false},
		{withHostPath(pod("static", nil, corev1.PodRunning, true), "/dev/nvidia0"), false},
		{withHostPath(pod("logs", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/var/log"), false},
		{withHostPath(pod("null", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/null"), false},
		{withHostPath(pod("dri-dir", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/dri"), true},
		{withHostPath(pod("accel", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/accel/accel0"), true},
		{withHostPath(pod("drive", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/drive0"), false},
		{withHostPath(pod("accelerometer", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/accelerometer"), false},
		{withHostPath(pod("kfd-like", controllerRef("ReplicaSet"), corev1.PodRunning, false), "/dev/kfdx"), false},
		{pod("web", controllerRef("ReplicaSet"), corev1.PodRunning, false), false},
	}
	objects := make([]runtime.Object, 0, len(cases))
	for _, c := range cases {
		objects = append(objects, c.pod)
	}
	p := &Platform{client: fake.NewSimpleClientset(objects...)}
	workloads, err := p.NodeWorkloads(context.Background(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, w := range workloads {
		got[w.Name] = w.UsesGPU
	}
	for _, c := range cases {
		if got[c.pod.Name] != c.want {
			t.Errorf("%s: UsesGPU = %v, want %v", c.pod.Name, got[c.pod.Name], c.want)
		}
	}
}

func TestWaitWorkloadsGone(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	evicted := platform.Workload{Name: "trainer", Namespace: "default", UID: "uid-1"}

	t.Run("no pod left", func(t *testing.T) {
		p := &Platform{client: fake.NewSimpleClientset()}
		if err := p.WaitWorkloadsGone(context.Background(), "n1", []platform.Workload{evicted}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("replacement with the same name", func(t *testing.T) {
		replacement := pod("trainer", controllerRef("StatefulSet"), corev1.PodRunning, false)
		replacement.UID = k8stypes.UID("uid-2")
		p := &Platform{client: fake.NewSimpleClientset(replacement)}
		if err := p.WaitWorkloadsGone(context.Background(), "n1", []platform.Workload{evicted}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("finished pod", func(t *testing.T) {
		done := pod("trainer", controllerRef("Job"), corev1.PodSucceeded, false)
		done.UID = k8stypes.UID("uid-1")
		p := &Platform{client: fake.NewSimpleClientset(done)}
		if err := p.WaitWorkloadsGone(context.Background(), "n1", []platform.Workload{evicted}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("pod that leaves during the wait", func(t *testing.T) {
		terminating := pod("trainer", controllerRef("ReplicaSet"), corev1.PodRunning, false)
		terminating.UID = k8stypes.UID("uid-1")
		client := fake.NewSimpleClientset(terminating)
		p := &Platform{client: client}
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = client.CoreV1().Pods("default").Delete(context.Background(), "trainer", metav1.DeleteOptions{})
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.WaitWorkloadsGone(ctx, "n1", []platform.Workload{evicted}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("deadline during a listing", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("client: secret-api-text")
		})
		p := &Platform{client: client}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := p.WaitWorkloadsGone(ctx, "n1", []platform.Workload{evicted})
		want := "evicted pods not known to have left n1: 1 (default/trainer); the pods of the node could not be listed: context canceled"
		if err == nil || err.Error() != want || !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})

	t.Run("deadline during a later listing", func(t *testing.T) {
		stays := pod("trainer", controllerRef("ReplicaSet"), corev1.PodRunning, false)
		stays.UID = k8stypes.UID("uid-1")
		client := fake.NewSimpleClientset(stays)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lists := 0
		client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if lists++; lists == 1 {
				return false, nil, nil
			}
			cancel()
			return true, nil, errors.New("client: secret-api-text")
		})
		left := platform.Workload{Name: "sidecar", Namespace: "default", UID: "uid-3"}
		err := (&Platform{client: client}).WaitWorkloadsGone(ctx, "n1", []platform.Workload{evicted, left})
		want := "evicted pods last seen on n1: 1 (default/trainer); the pods of the node could not be listed again: context canceled"
		if err == nil || err.Error() != want || !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})

	t.Run("pod that stays terminating", func(t *testing.T) {
		stuck := pod("trainer", controllerRef("ReplicaSet"), corev1.PodRunning, false)
		stuck.UID = k8stypes.UID("uid-1")
		now := metav1.Now()
		stuck.DeletionTimestamp = &now
		stuck.Finalizers = []string{"example.com/hold"}
		p := &Platform{client: fake.NewSimpleClientset(stuck)}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := p.WaitWorkloadsGone(ctx, "n1", []platform.Workload{evicted})
		if err == nil {
			t.Fatal("a pod that stays must fail the wait at the deadline")
		}
		if want := "evicted pods still on n1: 1 (default/trainer)"; !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to contain %q", err, want)
		}
	})
}

func TestWaitWorkloadsGoneNamesUpToFivePods(t *testing.T) {
	old := drainPollInterval
	drainPollInterval = 10 * time.Millisecond
	defer func() { drainPollInterval = old }()

	const five = "default/a, default/b, default/c, default/d, default/e"
	for _, tc := range []struct {
		name string
		// failedList is the listing during which the time ends and the API
		// gives an error, or 0 when the time ends and the listing succeeds.
		failedList int
		want       string
	}{
		{"last list succeeded", 0, "evicted pods still on n1: %s: context canceled"},
		{"later list failed", 2, "evicted pods last seen on n1: %s; the pods of the node could not be listed again: context canceled"},
		{"no list succeeded", 1, "evicted pods not known to have left n1: %s; the pods of the node could not be listed: context canceled"},
	} {
		for _, pods := range []struct {
			names []string
			want  string
		}{
			{[]string{"e", "d", "c", "b", "a"}, "5 (" + five + ")"},
			{[]string{"f", "e", "d", "c", "b", "a"}, "6 (" + five + ", …)"},
		} {
			t.Run(fmt.Sprintf("%s, %d pods", tc.name, len(pods.names)), func(t *testing.T) {
				var evicted []platform.Workload
				var objects []runtime.Object
				for _, name := range pods.names {
					stays := pod(name, controllerRef("ReplicaSet"), corev1.PodRunning, false)
					stays.UID = k8stypes.UID("uid-" + name)
					objects = append(objects, stays)
					evicted = append(evicted, platform.Workload{Name: name, Namespace: "default", UID: string(stays.UID)})
				}
				client := fake.NewSimpleClientset(objects...)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				lists := 0
				client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					lists++
					if tc.failedList == 0 {
						cancel()
						return false, nil, nil
					}
					if lists < tc.failedList {
						return false, nil, nil
					}
					cancel()
					return true, nil, errors.New("client: secret-api-text")
				})
				err := (&Platform{client: client}).WaitWorkloadsGone(ctx, "n1", evicted)
				want := fmt.Sprintf(tc.want, pods.want)
				if err == nil || err.Error() != want || !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want %q", err, want)
				}
			})
		}
	}
}
