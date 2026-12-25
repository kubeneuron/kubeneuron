// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// writeLimit lets a number of writes through and refuses the rest, like the
// end of a process between two requests. No limit is a negative number.
type writeLimit struct {
	left, done int
}

func (w *writeLimit) take() error {
	if w.left == 0 {
		return context.Canceled
	}
	w.left--
	w.done++
	return nil
}

func (w *writeLimit) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := w.take(); err != nil {
				return err
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}
}

// interruptedFleet is an installation in a cluster whose operator can end
// between any two writes.
type interruptedFleet struct {
	api    client.Client
	writes writeLimit
	leader *KubeNeuronReconciler
}

func newInterruptedFleet(t *testing.T) *interruptedFleet {
	t.Helper()
	f := &interruptedFleet{writes: writeLimit{left: -1}}
	scheme := newOperatorScheme(t)
	installation := managedGrafana(managedObservability(testKubeNeuron()))
	installation.Generation = 1
	playbook, policy := reconcileConfiguration(installation)
	f.api = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, playbook, policy,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}).
		WithInterceptorFuncs(f.writes.funcs()).
		Build()
	f.nextLeads()
	return f
}

// nextLeads puts another operator process in charge: nothing that the last
// one kept in memory is left.
func (f *interruptedFleet) nextLeads() {
	f.leader = &KubeNeuronReconciler{Client: f.api, Scheme: f.api.Scheme(), AllowNodeLevelActions: true}
}

func (f *interruptedFleet) reconcile() error {
	_, err := f.leader.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "fleet"}})
	return err
}

func (f *interruptedFleet) settle(t *testing.T) {
	t.Helper()
	for range 4 {
		if err := f.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
}

// change edits what most of the objects are made from.
func (f *interruptedFleet) change(t *testing.T) {
	t.Helper()
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := f.api.Get(context.Background(), client.ObjectKey{Name: "fleet"}, &installation); err != nil {
		t.Fatal(err)
	}
	installation.Generation++
	installation.Spec.Controller.Image = "example/controller:v2"
	installation.Spec.Agent.Image = "example/agent:v2"
	if err := f.api.Update(context.Background(), &installation); err != nil {
		t.Fatal(err)
	}
	var playbook kubeneuronv1alpha1.GPUPlaybook
	if err := f.api.Get(context.Background(), client.ObjectKey{Name: "observe"}, &playbook); err != nil {
		t.Fatal(err)
	}
	playbook.Spec.Steps[0].Name = "watch"
	if err := f.api.Update(context.Background(), &playbook); err != nil {
		t.Fatal(err)
	}
}

// objects returns what the operator made, without what differs between any
// two installations: versions, times and generated secrets.
func (f *interruptedFleet) objects(t *testing.T) map[string]string {
	t.Helper()
	made := map[string]string{}
	for _, list := range []client.ObjectList{
		&corev1.SecretList{}, &corev1.ConfigMapList{}, &corev1.ServiceList{}, &corev1.ServiceAccountList{},
		&corev1.PersistentVolumeClaimList{}, &appsv1.DeploymentList{}, &appsv1.DaemonSetList{},
		&rbacv1.RoleList{}, &rbacv1.RoleBindingList{}, &rbacv1.ClusterRoleList{}, &rbacv1.ClusterRoleBindingList{},
		&networkingv1.NetworkPolicyList{}, &policyv1.PodDisruptionBudgetList{},
	} {
		if err := f.api.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		var items struct{ Items []map[string]any }
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatal(err)
		}
		for _, item := range items.Items {
			meta := item["metadata"].(map[string]any)
			delete(meta, "resourceVersion")
			if _, secret := list.(*corev1.SecretList); secret {
				item["data"] = slices.Sorted(maps.Keys(item["data"].(map[string]any)))
			}
			text, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			made[fmt.Sprintf("%T %v", list, meta["name"])] = string(text)
		}
	}
	return made
}

// An operator that loses the Lease can end between any two writes. The next
// one makes the rest: nobody has to repair anything by hand.
func TestNextLeaderFinishesAnInterruptedReconcile(t *testing.T) {
	for name, before := range map[string]func(*testing.T, *interruptedFleet){
		"a new installation": func(*testing.T, *interruptedFleet) {},
		"a changed installation": func(t *testing.T, f *interruptedFleet) {
			f.settle(t)
			f.change(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			whole := newInterruptedFleet(t)
			before(t, whole)
			whole.writes.done = 0
			if err := whole.reconcile(); err != nil {
				t.Fatal(err)
			}
			writes := whole.writes.done
			whole.settle(t)
			want := whole.objects(t)
			if writes < 5 || len(want) < 5 {
				t.Fatalf("%d writes in one pass and %d objects: nothing to interrupt", writes, len(want))
			}
			t.Logf("%d writes, %d objects", writes, len(want))
			for after := range writes {
				f := newInterruptedFleet(t)
				before(t, f)
				f.writes.left = after
				_ = f.reconcile()
				if f.writes.left != 0 {
					t.Fatalf("the pass was not cut after %d writes", after)
				}
				f.writes.left = -1
				f.nextLeads()
				f.settle(t)
				got := f.objects(t)
				for object := range want {
					if got[object] != want[object] {
						t.Errorf("cut after %d writes, %s:\n got %s\nwant %s", after, object, got[object], want[object])
					}
				}
				for object := range got {
					if _, ok := want[object]; !ok {
						t.Errorf("cut after %d writes, %s is left over", after, object)
					}
				}
			}
		})
	}
}
