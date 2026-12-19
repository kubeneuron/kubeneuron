// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// A stopped operator gives up its Lease: the replica that replaces it does
// not wait for the Lease to expire.
func TestStoppedLeaderReleasesLease(t *testing.T) {
	leases := fake.NewClientset()
	options := leaderElection(true, "kube-neuron")
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	options.LeaderElectionResourceLockInterface = &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: options.LeaderElectionID, Namespace: options.LeaderElectionNamespace},
		Client:     leases.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: "leaving"},
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	select {
	case <-mgr.Elected():
	case <-time.After(30 * time.Second):
		t.Fatal("the manager did not take the Lease")
	}
	if holder := leaseHolder(t, leases); holder != "leaving" {
		t.Fatalf("Lease holder while leading = %q, want leaving", holder)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the manager did not stop")
	}
	if holder := leaseHolder(t, leases); holder != "" {
		t.Fatalf("Lease holder after stop = %q, want none", holder)
	}
}

func leaseHolder(t *testing.T, leases *fake.Clientset) string {
	t.Helper()
	lease, err := leases.CoordinationV1().Leases("kube-neuron").Get(context.Background(), "kubeneuron-operator.kubeneuron.io", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}
