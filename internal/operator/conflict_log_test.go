// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// A write conflict that lasts is logged once, after lastingConflictPasses
// passes in a row; a pass without one starts the count again, and another
// installation's passes do not touch it.
func TestLastingReconcileConflictIsLoggedOnce(t *testing.T) {
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	refuse := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&kubeneuronv1alpha1.KubeNeuron{}, &appsv1.Deployment{}, &appsv1.DaemonSet{}).
		WithObjects(installation, namespace).
		// The conflict comes with the first read of each pass, so every pass
		// meets it, also once the children exist and nothing is written.
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*kubeneuronv1alpha1.KubeNeuron); ok && refuse && key.Name == installation.Name {
					return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"},
						"fleet-controller", errConflictForTest)
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme}

	var mu sync.Mutex
	var lines []string
	ctx := ctrl.LoggerInto(context.Background(), funcr.New(func(prefix, args string) {
		if !strings.Contains(args, `"msg"="reconcile passes keep ending in a write conflict"`) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, args)
	}, funcr.Options{}))
	logged := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
	fleet := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}
	other := ctrl.Request{NamespacedName: types.NamespacedName{Name: "other"}}
	pass := func(req ctrl.Request) ctrl.Result {
		t.Helper()
		result, err := r.Reconcile(ctx, req)
		if err != nil {
			t.Fatalf("Reconcile(%s) = %v", req.Name, err)
		}
		return result
	}
	conflicts := func(n int) {
		t.Helper()
		for range n {
			if result := pass(fleet); result.RequeueAfter != time.Second {
				t.Fatalf("a conflicted pass requeues after %v, want a second", result.RequeueAfter)
			}
			pass(other)
		}
	}

	refuse = true
	conflicts(lastingConflictPasses - 1)
	if got := logged(); len(got) != 0 {
		t.Fatalf("logged before %d conflicts in a row: %q", lastingConflictPasses, got)
	}
	conflicts(1)
	got := logged()
	if len(got) != 1 {
		t.Fatalf("logged %q after %d conflicts in a row, want one line", got, lastingConflictPasses)
	}
	for _, want := range []string{`"msg"="reconcile passes keep ending in a write conflict"`,
		`"installation"="` + installation.Name + `"`, `"passes"=20`, errConflictForTest.Error()} {
		if !strings.Contains(got[0], want) {
			t.Fatalf("logged %q, want %s in it", got[0], want)
		}
	}
	conflicts(2 * lastingConflictPasses)
	if got := logged(); len(got) != 1 {
		t.Fatalf("the same run of conflicts logged again: %q", got)
	}

	refuse = false
	if result := pass(fleet); result.RequeueAfter == time.Second {
		t.Fatalf("a pass without a conflict requeues after a second")
	}
	refuse = true
	conflicts(lastingConflictPasses - 1)
	if got := logged(); len(got) != 1 {
		t.Fatalf("a new run of conflicts logged before %d passes: %q", lastingConflictPasses, got)
	}
	conflicts(1)
	if got := logged(); len(got) != 2 {
		t.Fatalf("a new run of %d conflicts logged %q, want a second line", lastingConflictPasses, got)
	}
}

var errConflictForTest = errors.New("the object has been modified")

func TestLastingReconcileConflictWarnsOncePerStreak(t *testing.T) {
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	conflict := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(installation).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
				if !conflict {
					return errConflictForTest // plain error, not a Conflict
				}
				return apierrors.NewConflict(schema.GroupResource{Resource: "kubeneurons"}, obj.GetName(), errConflictForTest)
			},
		}).Build()
	rec := record.NewFakeRecorder(10)
	r := &KubeNeuronReconciler{Client: c, Scheme: scheme, Recorder: rec}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)}
	for streak := range 2 {
		if streak > 0 {
			conflict = false
			if _, err := r.Reconcile(t.Context(), req); !errors.Is(err, errConflictForTest) {
				t.Fatalf("intervening pass returned %v", err)
			}
			conflict = true
		}
		for pass := 1; pass <= 40; pass++ {
			if result, err := r.Reconcile(t.Context(), req); err != nil || result.RequeueAfter != time.Second {
				t.Fatalf("pass %d = %v, %v", pass, result, err)
			}
			want := ""
			if pass == 20 {
				want = "Warning ReconcileConflict The operator could not apply a change because of a write conflict on 20 consecutive passes. It keeps retrying. Check the operator log for the last conflict."
			}
			got := ""
			select {
			case got = <-rec.Events:
			default:
			}
			if got != want || len(rec.Events) != 0 {
				t.Fatalf("pass %d event %q, want %q", pass, got, want)
			}
		}
	}
}

func TestConflictCountStartsOverOnNewUID(t *testing.T) {
	for _, first := range []int{19, 20} {
		scheme := newOperatorScheme(t)
		installation := testKubeNeuron()
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(installation).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return apierrors.NewConflict(schema.GroupResource{Resource: "kubeneurons"}, obj.GetName(), errConflictForTest)
				},
			}).Build()
		rec := record.NewFakeRecorder(10)
		r := &KubeNeuronReconciler{Client: c, Scheme: scheme, Recorder: rec}
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(installation)}
		pass := func(n int) []int {
			got := []int{}
			for i := 1; i <= n; i++ {
				if res, err := r.Reconcile(t.Context(), req); err != nil || res.RequeueAfter == 0 {
					t.Fatal(res, err)
				}
				select {
				case <-rec.Events:
					got = append(got, i)
				default:
				}
			}
			return got
		}
		old := pass(first)
		if err := c.Delete(t.Context(), installation); err != nil {
			t.Fatal(err)
		}
		replacement := testKubeNeuron()
		replacement.UID = "replacement-uid"
		if err := c.Create(t.Context(), replacement); err != nil {
			t.Fatal(err)
		}
		newEvents := pass(25)
		t.Logf("old UID passes=%d event at=%v, new UID passes=25 event at=%v", first, old, newEvents)
		if len(newEvents) != 1 || newEvents[0] != 20 {
			t.Error("expected one event on new UID at 20")
		}
	}
}
