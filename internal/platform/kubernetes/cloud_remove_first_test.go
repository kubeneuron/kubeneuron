// SPDX-License-Identifier: Apache-2.0
package kubernetes

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

type plannedRecycler struct {
	repairRecycler
	continued []cloud.RemoveFirstPhase
}

func (r *plannedRecycler) PlanRemoveFirst(_ context.Context, id, op string) (cloud.RemoveFirstPlan, error) {
	return cloud.RemoveFirstPlan{Operation: op, Instance: id, Phase: cloud.RemoveFirstPlanned}, nil
}

func (r *plannedRecycler) ContinueRemoveFirst(_ context.Context, plan cloud.RemoveFirstPlan) (cloud.RemoveFirstPlan, error) {
	r.continued = append(r.continued, plan.Phase)
	return plan, nil
}

// The step that commits to the delete repeats the guard against the pin;
// the steps after it act on a node that may be gone and do not.
func TestRemoveFirstGuardsOnlyTheCommit(t *testing.T) {
	ctx := context.Background()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "uid-old"}, Spec: corev1.NodeSpec{ProviderID: "cloud:///zone/i-old"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot-old"}}}
	rec := &plannedRecycler{repairRecycler: repairRecycler{mode: cloud.RepairOff, repair: cloud.RepairObservation{Known: true}}}
	p := &Platform{client: fake.NewSimpleClientset(n), recycler: rec}
	ref, err := p.CloudNode(ctx, n.Name)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.PlanRemoveFirst(ctx, ref.Identity, "op")
	if err != nil || plan.Instance != "i-old" {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	rec.repair.Active = true
	if _, err := p.ContinueRemoveFirst(ctx, ref.Identity, plan); err == nil || len(rec.continued) != 0 {
		t.Fatalf("committed under an active cloud repair: %v, %v", err, rec.continued)
	}
	plan.Phase = cloud.RemoveFirstDeleting
	if _, err := p.ContinueRemoveFirst(ctx, ref.Identity, plan); err != nil || len(rec.continued) != 1 {
		t.Fatalf("a committed plan was not continued: %v, %v", err, rec.continued)
	}
	other := ref.Identity
	other.InstanceID = "i-other"
	if _, err := p.ContinueRemoveFirst(ctx, other, plan); err == nil {
		t.Fatal("a plan of another instance was continued")
	}
	// A provider without plans says so, and the caller deletes only.
	if _, err := (&Platform{client: fake.NewSimpleClientset(n), recycler: &rec.repairRecycler}).PlanRemoveFirst(ctx, ref.Identity, "op"); !errors.Is(err, cloud.ErrRemoveFirstUnplanned) {
		t.Fatalf("unplanned provider: %v", err)
	}
}

type listedMachineRecycler struct {
	repairRecycler
	deletes int
}

func (r *listedMachineRecycler) DeleteListedMachine(_ context.Context, _, _, _ string, _ removefirst.Grow, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	r.deletes++
	return nil
}

func TestRetryListedMachineDeleteChecksLiveProviderID(t *testing.T) {
	rec := &listedMachineRecycler{}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}, Spec: corev1.NodeSpec{ProviderID: "cloud:///zone/i-new"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot"}}}
	p := &Platform{client: fake.NewSimpleClientset(node), recycler: rec}
	pin := cloud.NodeIdentity{Node: "worker", NodeUID: "original", BootID: "boot", InstanceID: "i-old", ProviderID: "cloud:///zone/i-old"}
	if err := p.RetryListedMachineDelete(t.Context(), pin, "gpu", "machine", removefirst.Grow{}, func() error { return nil }); !errors.Is(err, cloud.ErrIdentityChanged) || rec.deletes != 0 {
		t.Fatalf("changed provider ID: err=%v, deletes=%d", err, rec.deletes)
	}
}

// A changed pool can stop the retry after the Node was matched. Only
// the provider knows when its last check has passed.
type listedRetry struct {
	repairRecycler
	checked bool
}

func (r *listedRetry) DeleteListedMachine(_ context.Context, _, _, _ string, _ removefirst.Grow, record func() error) error {
	r.checked = true
	return record()
}

func TestListedRetryRecordsAfterProviderCheck(t *testing.T) {
	rec := &listedRetry{}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}, Spec: corev1.NodeSpec{ProviderID: "cloud:///zone/i-old"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: "boot"}}}
	p := &Platform{client: fake.NewSimpleClientset(node), recycler: rec}
	pin := cloud.NodeIdentity{Node: "worker", NodeUID: "original", BootID: "boot", InstanceID: "i-old", ProviderID: "cloud:///zone/i-old"}
	held := errors.New("held")
	calls := 0
	err := p.RetryListedMachineDelete(t.Context(), pin, "gpu", "machine", removefirst.Grow{}, func() error {
		if !rec.checked {
			t.Fatal("record before provider check")
		}
		calls++
		return held
	})
	if !errors.Is(err, held) || calls != 1 {
		t.Fatalf("records %d, err %v", calls, err)
	}
}
