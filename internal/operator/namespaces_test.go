// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

func TestParseNamespaces(t *testing.T) {
	got, err := ParseNamespaces(" kube-neuron,training,, kube-neuron ")
	if err != nil || !reflect.DeepEqual(got, []string{"kube-neuron", "training"}) {
		t.Fatalf("ParseNamespaces() = %v, %v", got, err)
	}
	if got, err := ParseNamespaces(""); err != nil || len(got) != 0 {
		t.Fatalf("ParseNamespaces(\"\") = %v, %v, want none", got, err)
	}
	if _, err := ParseNamespaces("kube-neuron,Training"); err == nil {
		t.Fatal("an invalid namespace name was accepted")
	}
}

// The cache watches objects of a namespace in the installation namespaces
// only, and Roles and RoleBindings also where the controller's grants for
// the autoscaler status and node events are.
func TestCacheWatchesOnlyTheInstallationNamespaces(t *testing.T) {
	options := CacheOptions([]string{"kube-neuron", "training"}, grantNamespaces)
	want := map[string]cache.Config{"kube-neuron": {}, "training": {}}
	if !reflect.DeepEqual(options.DefaultNamespaces, want) {
		t.Fatalf("DefaultNamespaces = %v, want %v", options.DefaultNamespaces, want)
	}
	scheme := newOperatorScheme(t)
	for object, by := range options.ByObject {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		switch object.(type) {
		case *rbacv1.Role, *rbacv1.RoleBinding:
			roles := map[string]cache.Config{"default": {}, "kube-neuron": {}, "kube-system": {}, "training": {}}
			if !reflect.DeepEqual(by.Namespaces, roles) {
				t.Errorf("%s is watched in %v, want %v", gvk.Kind, by.Namespaces, roles)
			}
		default:
			if by.Namespaces != nil {
				t.Errorf("%s is watched in %v, want the installation namespaces", gvk.Kind, by.Namespaces)
			}
		}
	}
}

// writeRecorder records every write that reaches the API server.
type writeRecorder struct {
	client.Client
	writes *[]string
}

func (w writeRecorder) record(verb string, object client.Object) {
	*w.writes = append(*w.writes, fmt.Sprintf("%s %T %s/%s", verb, object, object.GetNamespace(), object.GetName()))
}

func (w writeRecorder) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	w.record("create", object)
	return w.Client.Create(ctx, object, opts...)
}

func (w writeRecorder) Update(ctx context.Context, object client.Object, opts ...client.UpdateOption) error {
	w.record("update", object)
	return w.Client.Update(ctx, object, opts...)
}

func (w writeRecorder) Patch(ctx context.Context, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
	w.record("patch", object)
	return w.Client.Patch(ctx, object, patch, opts...)
}

func (w writeRecorder) Delete(ctx context.Context, object client.Object, opts ...client.DeleteOption) error {
	w.record("delete", object)
	return w.Client.Delete(ctx, object, opts...)
}

func (w writeRecorder) DeleteAllOf(ctx context.Context, object client.Object, opts ...client.DeleteAllOfOption) error {
	w.record("delete all of", object)
	return w.Client.DeleteAllOf(ctx, object, opts...)
}

func (w writeRecorder) Status() client.SubResourceWriter {
	return statusRecorder{SubResourceWriter: w.Client.Status(), w: w}
}

type statusRecorder struct {
	client.SubResourceWriter
	w writeRecorder
}

func (s statusRecorder) Create(ctx context.Context, object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	s.w.record("create status", object)
	return s.SubResourceWriter.Create(ctx, object, subResource, opts...)
}

func (s statusRecorder) Update(ctx context.Context, object client.Object, opts ...client.SubResourceUpdateOption) error {
	s.w.record("update status", object)
	return s.SubResourceWriter.Update(ctx, object, opts...)
}

func (s statusRecorder) Patch(ctx context.Context, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	s.w.record("patch status", object)
	return s.SubResourceWriter.Patch(ctx, object, patch, opts...)
}

// storedVersions are the resource versions of every object of the kinds the
// operator makes, by kind, namespace and name.
func storedVersions(t *testing.T, api client.Client) map[string]string {
	t.Helper()
	scheme := newOperatorScheme(t)
	versions := map[string]string{}
	for _, object := range append(ownedObjects(), UncachedObjects()...) {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		created, err := scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err != nil {
			t.Fatal(err)
		}
		list := created.(client.ObjectList)
		if err := api.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
		items, _ := meta.ExtractList(list)
		for _, item := range items {
			object := item.(client.Object)
			versions[gvk.Kind+" "+object.GetNamespace()+"/"+object.GetName()] = object.GetResourceVersion()
		}
	}
	return versions
}

// An installation in a namespace outside the operator's list, or in one of
// the list the operator found it may not work in when it started, is not
// reconciled: the operator reads and changes nothing there and deletes
// nothing, so its controller and agents run on as they are and keep the
// owner references that tie them to the KubeNeuron resource, which garbage
// collection follows. Its Ready condition says why and what to do. Once the
// operator may work there again, the next start reconciles it as before.
func TestInstallationOutsideTheNamespacesIsLeftAsItIs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		permitted []string
		unusable  map[string]string
		message   string
	}{
		{name: "outside the list", permitted: []string{"kube-neuron"},
			message: "The operator does not manage installations in namespace kube-neuron-system, so it changed nothing there: it manages them only in kube-neuron. " +
				"To add kube-neuron-system: with install.sh, run it again as for an upgrade, which adds the namespace of every KubeNeuron; " +
				"with Helm, add it to the value installationNamespaces and run helm upgrade; " +
				"with the install manifest, add it to the operator's --installation-namespaces, as docs/upgrade.md shows, and run: " +
				"kubectl -n kube-neuron-system create rolebinding kubeneuron-operator-namespace --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator"},
		{name: "in the list without the RoleBinding", permitted: []string{"kube-neuron-system"},
			unusable: map[string]string{"kube-neuron-system": "the operator may not list configmaps there"},
			message: "The operator does not manage the installation in namespace kube-neuron-system, so it changed nothing there: the operator does not have the permissions it needs there. " +
				"Create the RoleBinding kubeneuron-operator-namespace there, and the operator notices it within a minute: " +
				"with install.sh, run it again as for an upgrade, which makes it; with Helm, run helm upgrade; with the install manifest, run: " +
				"kubectl -n kube-neuron-system create rolebinding kubeneuron-operator-namespace --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testInstallationLeftAsItIs(t, tc.permitted, tc.unusable, tc.message)
		})
	}
}

func testInstallationLeftAsItIs(t *testing.T, permitted []string, unusable map[string]string, wantMessage string) {
	ctx := context.Background()
	kn := operatorIssued(managedObservability(testKubeNeuron()))
	api, start, live := cachedFixture(t, kn)
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	before := storedVersions(t, api)
	if len(before) < 10 {
		t.Fatalf("the first reconcile made %d objects", len(before))
	}
	var owner kubeneuronv1alpha1.KubeNeuron
	if err := api.Get(ctx, fleetRequest.NamespacedName, &owner); err != nil {
		t.Fatal(err)
	}

	// The operator starts again, with a list that leaves the namespace out
	// or where it may not work in the namespace.
	scheme := newOperatorScheme(t)
	var writes []string
	events := record.NewFakeRecorder(4)
	access := NamespaceAccess{Unusable: unusable}
	for _, namespace := range permitted {
		if _, ok := unusable[namespace]; !ok {
			access.Usable = append(access.Usable, namespace)
		}
	}
	restarted := &KubeNeuronReconciler{
		Client:                 newManagerClient(t, writeRecorder{Client: api, writes: &writes}, scheme, live, access.CacheNamespaces(permitted), grantNamespaces),
		APIReader:              apiReader{Reader: api, scheme: scheme, live: live},
		Scheme:                 scheme,
		Recorder:               events,
		InstallationNamespaces: permitted,
		UnusableNamespaces:     access.Unusable,
	}
	live.take()
	for range 2 {
		result, err := restarted.Reconcile(ctx, fleetRequest)
		if err != nil || result.RequeueAfter != 0 {
			t.Fatalf("Reconcile() = %+v, %v, want done", result, err)
		}
	}
	if want := []string{"patch status *v1alpha1.KubeNeuron /fleet"}; !reflect.DeepEqual(writes, want) {
		t.Errorf("writes = %q, want only the status, once", writes)
	}
	if reads := live.take(); len(reads) != 0 {
		t.Errorf("live reads = %v, want none", reads)
	}
	if after := storedVersions(t, api); !reflect.DeepEqual(after, before) {
		t.Errorf("objects changed:\nbefore %v\nafter  %v", before, after)
	}
	var got kubeneuronv1alpha1.KubeNeuron
	if err := api.Get(ctx, fleetRequest.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if got.UID != owner.UID || got.DeletionTimestamp != nil {
		t.Fatalf("the KubeNeuron resource changed: %+v", got.ObjectMeta)
	}
	ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if ready == nil || ready.Status != "False" || ready.Reason != namespaceNotPermitted || ready.Message != wantMessage || ready.ObservedGeneration != got.Generation {
		t.Errorf("Ready = %+v", ready)
	}
	if len(events.Events) != 1 || !strings.Contains(<-events.Events, "Warning NamespaceNotPermitted "+wantMessage) {
		t.Errorf("events: want one warning")
	}
	// Owner references are what garbage collection follows: each object made
	// for the installation still names the KubeNeuron resource that exists.
	for _, object := range []client.Object{&corev1.ConfigMap{}, &corev1.ServiceAccount{}} {
		gvk, _ := apiutil.GVKForObject(object, scheme)
		key := client.ObjectKey{Namespace: kn.Spec.Namespace, Name: "fleet-controller"}
		if gvk.Kind == "ConfigMap" {
			key.Name = "fleet" + RuntimeConfigSuffix
		}
		if err := api.Get(ctx, key, object); err != nil {
			t.Fatal(err)
		}
		if refs := object.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != got.UID {
			t.Errorf("%s %s owner references = %+v", gvk.Kind, key, refs)
		}
	}

	// Once the operator may work in the namespace, the next start reconciles
	// it.
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if err := api.Get(ctx, fleetRequest.NamespacedName, &got); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(got.Status.Conditions, "Ready"); ready == nil || ready.Reason == namespaceNotPermitted {
		t.Errorf("Ready after the namespace was added = %+v", ready)
	}
}

// rbacReader answers reads of Services and Pods as the API server does for
// an operator that may read them only in some namespaces, and records where
// they were.
type rbacReader struct {
	client.Client
	readable map[string]bool
	reads    *[]string
}

func (r rbacReader) allowed(kind string, namespace string) error {
	*r.reads = append(*r.reads, kind+" "+namespace)
	if r.readable[namespace] {
		return nil
	}
	return apierrors.NewForbidden(schema.GroupResource{Resource: strings.ToLower(kind) + "s"}, "", fmt.Errorf("not in %s", namespace))
}

func (r rbacReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*corev1.Service); ok {
		if err := r.allowed("Service", key.Namespace); err != nil {
			return err
		}
	}
	return r.Client.Get(ctx, key, object, opts...)
}

func (r rbacReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.PodList); ok {
		if err := r.allowed("Pod", (&client.ListOptions{}).ApplyOptions(opts).Namespace); err != nil {
			return err
		}
	}
	return r.Client.List(ctx, list, opts...)
}

// dcgm-exporter is looked for only in the namespaces the operator may read it
// in, and a configured namespace outside them is not read. The condition says
// where it looked, which namespace it may not read, and what to set. A
// namespace of the list that does not exist has no dcgm-exporter, and no
// RoleBinding to miss either.
func TestDCGMExporterIsLookedForOnlyWhereTheOperatorMayReadIt(t *testing.T) {
	const hint = " KubeNeuron does not install dcgm-exporter. If it runs in another namespace: " +
		"with install.sh, run it again as for an upgrade, which adds each namespace where it finds dcgm-exporter; " +
		"with Helm, add the namespace to the value dcgmExporterNamespaces and run helm upgrade; with the install manifest, add it to the operator's " +
		"--dcgm-exporter-namespaces, as docs/install.md shows. To find it, run: kubectl get services --all-namespaces --field-selector metadata.name=nvidia-dcgm-exporter"
	for _, tc := range []struct {
		name       string
		configured string
		permitted  []string
		readable   []string
		reads      []string
		reason     string
		message    string
	}{
		{name: "found in a namespace of the list", permitted: []string{"elsewhere", "gpu-operator"}, readable: []string{"elsewhere", "gpu-operator"},
			reads: []string{"Service elsewhere", "Service gpu-operator", "Pod gpu-operator"}, reason: "Scraping",
			message: "scraping 1 Ready dcgm-exporter pods behind gpu-operator/nvidia-dcgm-exporter"},
		{name: "not in the namespaces of the list", permitted: []string{"elsewhere"}, readable: []string{"elsewhere", "gpu-operator"},
			reads: []string{"Service elsewhere"}, reason: "NotFound",
			message: "no dcgm-exporter found: no Service nvidia-dcgm-exporter with a gpu-metrics port in namespace elsewhere." + hint},
		{name: "configured in the list", configured: "elsewhere", permitted: []string{"elsewhere", "gpu-operator"}, readable: []string{"elsewhere", "gpu-operator"},
			reads: []string{"Service elsewhere"}, reason: "NotFound",
			message: "no dcgm-exporter found: no Service nvidia-dcgm-exporter with a gpu-metrics port in namespace elsewhere." + hint},
		{name: "configured outside the list", configured: "gpu-operator", permitted: []string{"elsewhere"}, readable: []string{"elsewhere", "gpu-operator"},
			reason: namespaceNotPermitted,
			message: "spec.observability.collector.dcgmExporter.namespace is gpu-operator, and the operator may look for dcgm-exporter only in elsewhere. " +
				"To add gpu-operator: with install.sh, run it again as for an upgrade, which adds the namespace this field names and each namespace where it finds dcgm-exporter; " +
				"with Helm, add it to the value dcgmExporterNamespaces and run helm upgrade; " +
				"with the install manifest, add it to the operator's --dcgm-exporter-namespaces, as docs/install.md shows, and run: " +
				"kubectl -n gpu-operator create rolebinding kubeneuron-operator-dcgm-exporter --clusterrole=kubeneuron-operator-dcgm-exporter --serviceaccount=kubeneuron-operator:kubeneuron-operator"},
		{name: "no namespace in the list", readable: []string{"gpu-operator"}, reason: "NotFound",
			message: "no dcgm-exporter found: no Service nvidia-dcgm-exporter with a gpu-metrics port in no namespace: the operator may look for it in none." + hint},
		{name: "a namespace of the list it may not read", permitted: []string{"elsewhere", "gpu-operator"}, readable: []string{"elsewhere"},
			reads: []string{"Service elsewhere", "Service gpu-operator"}, reason: "NotFound",
			message: "no dcgm-exporter found: no Service nvidia-dcgm-exporter with a gpu-metrics port in namespaces elsewhere, gpu-operator. " +
				"The operator may not read namespace gpu-operator: the RoleBinding kubeneuron-operator-dcgm-exporter is missing there. " +
				"KubeNeuron does not install dcgm-exporter. To create the RoleBinding: with install.sh, run it again as for an upgrade, which makes it; with Helm, run helm upgrade; " +
				"with the install manifest, run: kubectl -n gpu-operator create rolebinding kubeneuron-operator-dcgm-exporter " +
				"--clusterrole=kubeneuron-operator-dcgm-exporter --serviceaccount=kubeneuron-operator:kubeneuron-operator"},
		{name: "a namespace of the list that does not exist", permitted: []string{"elsewhere", "removed"}, readable: []string{"elsewhere"},
			reads: []string{"Service elsewhere", "Service removed"}, reason: "NotFound",
			message: "no dcgm-exporter found: no Service nvidia-dcgm-exporter with a gpu-metrics port in namespaces elsewhere, removed." + hint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			kn := managedObservability(testKubeNeuron())
			if tc.configured != "" {
				kn.Spec.Observability.Collector.DCGMExporter = &kubeneuronv1alpha1.DCGMExporterScrapeSpec{Namespace: tc.configured}
			}
			existing := append(dcgmFixtureObjects("gpu-operator", "ng"),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"}}, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "gpu-operator"}})
			fakeClient, reconciler := reconcileObservabilityFixture(t, kn, existing...)
			var reads []string
			readable := map[string]bool{kn.Spec.Namespace: true}
			for _, namespace := range tc.readable {
				readable[namespace] = true
			}
			reconciler.Client = rbacReader{Client: fakeClient, readable: readable, reads: &reads}
			reconciler.DCGMExporterNamespaces = tc.permitted
			if _, err := reconciler.Reconcile(ctx, fleetRequest); err != nil {
				t.Fatal(err)
			}
			var got kubeneuronv1alpha1.KubeNeuron
			if err := fakeClient.Get(ctx, fleetRequest.NamespacedName, &got); err != nil {
				t.Fatal(err)
			}
			c := meta.FindStatusCondition(got.Status.Conditions, gpuMetricsCondition)
			if c == nil || c.Reason != tc.reason || c.Message != tc.message {
				t.Errorf("condition = %+v\nwant reason %s, message %q", c, tc.reason, tc.message)
			}
			var outside []string
			for _, read := range reads {
				if !strings.HasSuffix(read, " "+kn.Spec.Namespace) {
					outside = append(outside, read)
				}
			}
			if !reflect.DeepEqual(outside, tc.reads) {
				t.Errorf("reads outside the installation namespace = %q, want %q", outside, tc.reads)
			}
		})
	}
}
