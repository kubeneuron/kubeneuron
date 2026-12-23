// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

// The pass that writes a condition before it renders the workloads renders
// them as every other pass does: without the node-level actions the operator
// does not allow, although the installation asks for them, and with the
// operator's default adapters. Each step makes one pass set or clear one
// condition.
func TestAConditionWriteKeepsTheRefusalForTheRestOfThePass(t *testing.T) {
	ctx := context.Background()
	installation := operatorIssued(testKubeNeuron())
	installation.Spec.Safety.NodeLevelActions = true
	installation.UID = "fleet-uid"
	namespace := installation.Spec.Namespace
	var objects []client.Object
	for _, role := range staticControllerClusterRoles(t) {
		objects = append(objects, role)
	}
	built, r := reconcileObservabilityFixture(t, installation, objects...)
	r.DefaultAgentAdapters = []kubeneuronv1alpha1.AgentAdapterSpec{{Vendor: "amd"}}
	r.AllowNodeLevelActions = false
	// between holds the conditions a pass wrote before it applied the first
	// agent DaemonSet.
	var between []string
	rendered := false
	conditions := func(object client.Object) map[string]metav1.Condition {
		all := map[string]metav1.Condition{}
		for _, condition := range object.(*kubeneuronv1alpha1.KubeNeuron).Status.Conditions {
			all[condition.Type+" "+condition.Reason] = condition
		}
		return all
	}
	api := interceptor.NewClient(built.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
			if _, ok := object.(*appsv1.DaemonSet); ok {
				rendered = true
			}
			return c.Get(ctx, key, object, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := object.(*kubeneuronv1alpha1.KubeNeuron); ok && !rendered {
				stored := &kubeneuronv1alpha1.KubeNeuron{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(object), stored); err != nil {
					return err
				}
				was, is := conditions(stored), conditions(object)
				for name := range is {
					if _, ok := was[name]; !ok {
						between = append(between, "+"+name)
					}
				}
				for name := range was {
					if _, ok := is[name]; !ok {
						between = append(between, "-"+name)
					}
				}
			}
			return c.SubResource(sub).Patch(ctx, object, patch, opts...)
		},
	})
	r.Client = api

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	change := func(edit func(*kubeneuronv1alpha1.KubeNeuron)) {
		t.Helper()
		current := &kubeneuronv1alpha1.KubeNeuron{}
		must(api.Get(ctx, client.ObjectKeyFromObject(installation), current))
		edit(current)
		current.Generation++
		must(api.Update(ctx, current))
	}
	earlier := func() *rbacv1.ClusterRoleBinding {
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "fleet-controller"},
		}
		must(controllerutil.SetControllerReference(installation, binding, r.Scheme))
		return binding
	}
	leafFromAnotherCA := func() {
		other, err := pki.NewAuthority("another-ca", time.Now())
		must(err)
		leaf, err := other.IssueServer("x", []string{"x.example.test"}, time.Now())
		must(err)
		must(api.Delete(ctx, storedSecret(ctx, t, api, namespace, "fleet-agent-tls")))
		must(api.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "fleet-agent-tls"},
			Data:       map[string][]byte{"tls.crt": leaf.CertPEM, "tls.key": leaf.KeyPEM},
		}))
	}

	for _, step := range []struct {
		name   string
		before func()
		want   []string
	}{
		{"first pass", func() {}, []string{"+NodeLevelActionsAllowed OperatorPermissionRequired"}},
		{"settled", func() {}, nil},
		{"an earlier operator's binding", func() { must(api.Create(ctx, earlier())) },
			[]string{"+LegacyControllerRole EarlierReleaseBinding"}},
		{"the binding deleted", func() { must(api.Delete(ctx, earlier())) },
			[]string{"-LegacyControllerRole EarlierReleaseBinding"}},
		{"a leaf of another CA", leafFromAnotherCA, []string{"+TLSMaterialValid LeafNotSignedByCA"}},
		{"the leaf deleted", func() { must(api.Delete(ctx, storedSecret(ctx, t, api, namespace, "fleet-agent-tls"))) },
			[]string{"-TLSMaterialValid LeafNotSignedByCA"}},
		{"issuer External", func() {
			change(func(kn *kubeneuronv1alpha1.KubeNeuron) { kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal })
		}, []string{"+SigningKeysRetained IssuerExternal"}},
		{"issuer Operator again", func() {
			change(func(kn *kubeneuronv1alpha1.KubeNeuron) { kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerOperator })
		}, []string{"-SigningKeysRetained IssuerExternal"}},
	} {
		step.before()
		between, rendered = nil, false
		if _, err := r.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		slices.Sort(between)
		if !slices.Equal(between, step.want) {
			t.Fatalf("%s: conditions written before the workloads = %q, want %q", step.name, between, step.want)
		}
		var agents appsv1.DaemonSet
		must(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "fleet-agent"}, &agents))
		pod := agents.Spec.Template.Spec
		args := strings.Join(pod.Containers[0].Args, " ")
		if security := pod.Containers[0].SecurityContext; pod.HostPID || security.Privileged == nil || *security.Privileged ||
			strings.Contains(args, "--enable-node-level-actions") {
			t.Errorf("%s: the agents run with node-level actions the operator does not allow: %s", step.name, args)
		}
		if !strings.Contains(args, "amd") {
			t.Errorf("%s: the agents run without the operator's default adapter: %s", step.name, args)
		}
		current := &kubeneuronv1alpha1.KubeNeuron{}
		must(api.Get(ctx, client.ObjectKeyFromObject(installation), current))
		if !current.Spec.Safety.NodeLevelActions || len(current.Spec.Agent.Adapters) != 0 {
			t.Fatalf("%s: the stored spec changed: %+v", step.name, current.Spec)
		}
		if log := meta.FindStatusCondition(current.Status.Conditions, "KernelLogSource"); log == nil || log.Reason != "JournalAccessUnverified" {
			t.Errorf("%s: KernelLogSource = %+v, want the one of agents without node-level actions", step.name, log)
		}
		// Another pass, with nothing to write in between, changes neither
		// workload.
		var controller, controllerAgain appsv1.Deployment
		var agentsAgain appsv1.DaemonSet
		must(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "fleet-controller"}, &controller))
		if _, err := r.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("%s: the next pass: %v", step.name, err)
		}
		must(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "fleet-controller"}, &controllerAgain))
		must(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "fleet-agent"}, &agentsAgain))
		if !reflect.DeepEqual(controller.Spec, controllerAgain.Spec) {
			t.Errorf("%s: the next pass renders another controller Deployment", step.name)
		}
		if !reflect.DeepEqual(agents.Spec, agentsAgain.Spec) {
			t.Errorf("%s: the next pass renders another agent DaemonSet", step.name)
		}
	}
}

// A status write takes nothing from the API server's answer but the version
// that it made, so that the pass can write again: not the stored spec.
func TestAStatusWriteLeavesTheObjectOfThePassAsItIs(t *testing.T) {
	ctx := context.Background()
	installation := testKubeNeuron()
	installation.Generation = 1
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	pass := &kubeneuronv1alpha1.KubeNeuron{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(installation), pass); err != nil {
		t.Fatal(err)
	}
	pass.Spec.Safety.NodeLevelActions = false
	for _, condition := range []string{"First", "Second"} {
		before := pass.DeepCopy()
		meta.SetStatusCondition(&pass.Status.Conditions, metav1.Condition{Type: condition, Status: metav1.ConditionTrue, Reason: "Test"})
		want := pass.DeepCopy()
		if err := r.Status().Patch(ctx, pass, client.MergeFrom(before)); err != nil {
			t.Fatalf("%s: %v", condition, err)
		}
		stored := &kubeneuronv1alpha1.KubeNeuron{}
		if err := api.Get(ctx, client.ObjectKeyFromObject(installation), stored); err != nil {
			t.Fatal(err)
		}
		want.ResourceVersion = stored.ResourceVersion
		if !reflect.DeepEqual(pass, want) {
			t.Errorf("%s: the object of the pass after the write = %+v\nwant %+v", condition, pass, want)
		}
		if meta.FindStatusCondition(stored.Status.Conditions, condition) == nil {
			t.Errorf("%s: the condition is not stored", condition)
		}
		if !stored.Spec.Safety.NodeLevelActions {
			t.Errorf("%s: the write changed the stored spec: %+v", condition, stored.Spec)
		}
	}
}

// A merge patch replaces the whole list of conditions, so a pass that read the
// installation before another write would drop what that one recorded. Its
// status write is refused instead, and changes neither object.
func TestAStatusWriteOfAStalePassIsRefused(t *testing.T) {
	ctx := context.Background()
	installation := testKubeNeuron()
	api, scheme := pkiAPI(t, installation, interceptor.Funcs{})
	r := &KubeNeuronReconciler{Client: api, Scheme: scheme}
	pass := &kubeneuronv1alpha1.KubeNeuron{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(installation), pass); err != nil {
		t.Fatal(err)
	}
	newer := pass.DeepCopy()
	meta.SetStatusCondition(&newer.Status.Conditions, metav1.Condition{Type: "Recorded", Status: metav1.ConditionTrue, Reason: "Test"})
	if err := api.Status().Update(ctx, newer); err != nil {
		t.Fatal(err)
	}
	before := pass.DeepCopy()
	meta.SetStatusCondition(&pass.Status.Conditions, metav1.Condition{Type: "Stale", Status: metav1.ConditionTrue, Reason: "Test"})
	want := pass.DeepCopy()
	if err := r.Status().Patch(ctx, pass, client.MergeFrom(before)); !apierrors.IsConflict(err) {
		t.Fatalf("error = %v, want a conflict", err)
	}
	if !reflect.DeepEqual(pass, want) {
		t.Errorf("the object of the pass after the write = %+v\nwant %+v", pass, want)
	}
	stored := &kubeneuronv1alpha1.KubeNeuron{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(installation), stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.Status, newer.Status) {
		t.Errorf("status = %+v, want %+v", stored.Status, newer.Status)
	}

	// Without a version the API server would take any write.
	pass.ResourceVersion = ""
	if err := r.Status().Patch(ctx, pass, client.MergeFrom(before)); err == nil {
		t.Error("a status write without a version is sent")
	}
}

// The writer above is the only way to a status in this package: nothing takes
// the embedded client's own writer, and nothing keeps a writer in a variable,
// where the other test would not see its use. With TestOnlyThePlanReconcilerUpdatesAStatus,
// which allows no status write of this reconciler but Patch, a new status
// write cannot put the stored spec back into the object of the pass.
func TestNothingGoesAroundTheStatusWriter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var around []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		// used holds each Status() of a Status().X, which that test reads.
		used := map[ast.Expr]bool{}
		ast.Inspect(file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if status, ok := call.Fun.(*ast.SelectorExpr); ok && status.Sel.Name == "Status" && len(call.Args) == 0 && !used[call] {
					around = append(around, path+": Status() without its use")
				}
				return true
			}
			selector, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			used[selector.X] = true
			switch selector.Sel.Name {
			case "SubResource":
				around = append(around, path+": SubResource")
			case "Status":
				if of, ok := selector.X.(*ast.SelectorExpr); ok && of.Sel.Name == "Client" {
					around = append(around, path+": Client.Status")
				}
			}
			return true
		})
	}
	if want := []string{"status_writer.go: Status() without its use", "status_writer.go: Client.Status"}; !slices.Equal(around, want) {
		t.Errorf("status writers taken from the client = %q, want %q", around, want)
	}
}
