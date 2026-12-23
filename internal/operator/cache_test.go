// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// liveReads counts the reads that reach the API server, by kind.
type liveReads struct {
	mu    sync.Mutex
	reads map[string]int
}

func (l *liveReads) add(kind string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads[kind]++
}

func (l *liveReads) take() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.reads
	l.reads = map[string]int{}
	return taken
}

// managerClient reads as the manager's client does with CacheOptions and
// UncachedObjects, over a fake API server: a kind nothing watches fails, an
// object of a label-selected kind without the label is not found, a read in
// a namespace the cache does not watch fails, and an uncached kind is read
// from the API server, as a live read. Cached reads are served from store,
// the API server's objects as the informers hold them.
type managerClient struct {
	client.Client
	store      client.Reader
	scheme     *runtime.Scheme
	selectors  map[schema.GroupVersionKind]labels.Selector
	namespaces map[schema.GroupVersionKind]map[string]cache.Config
	watched    map[schema.GroupVersionKind]bool
	uncached   map[schema.GroupVersionKind]bool
	live       *liveReads
}

func newManagerClient(t *testing.T, api client.Client, scheme *runtime.Scheme, live *liveReads, installationNamespaces, grants []string) *managerClient {
	t.Helper()
	gvk := func(object runtime.Object) schema.GroupVersionKind {
		kind, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		return kind
	}
	c := &managerClient{Client: api, store: api, scheme: scheme, live: live, selectors: map[schema.GroupVersionKind]labels.Selector{},
		namespaces: map[schema.GroupVersionKind]map[string]cache.Config{},
		watched:    map[schema.GroupVersionKind]bool{}, uncached: map[schema.GroupVersionKind]bool{}}
	options := CacheOptions(installationNamespaces, grants)
	for object, by := range options.ByObject {
		c.selectors[gvk(object)] = by.Label
		// Namespaced kinds default to the cache's namespaces.
		namespaces := by.Namespaces
		if namespaces == nil {
			namespaces = options.DefaultNamespaces
		}
		if namespaces != nil {
			c.namespaces[gvk(object)] = namespaces
		}
	}
	for _, object := range UncachedObjects() {
		c.uncached[gvk(object)] = true
	}
	// What the two reconcilers watch has an informer.
	watched := []client.Object{&kubeneuronv1alpha1.KubeNeuron{}, &kubeneuronv1alpha1.GPUAutonomyPlan{}}
	for _, object := range append(append(watched, ownedObjects()...), configurationObjects()...) {
		c.watched[gvk(object)] = true
	}
	return c
}

func (c *managerClient) kind(object runtime.Object) (schema.GroupVersionKind, error) {
	gvk, err := apiutil.GVKForObject(object, c.scheme)
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	return gvk, err
}

func (c *managerClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	gvk, err := c.kind(obj)
	if err != nil {
		return err
	}
	switch {
	case c.uncached[gvk]:
		c.live.add(gvk.Kind)
		return c.Client.Get(ctx, key, obj, opts...)
	case !c.watched[gvk]:
		return fmt.Errorf("%s is not cached", gvk.Kind)
	}
	if namespaces, ok := c.namespaces[gvk]; ok {
		if _, ok := namespaces[key.Namespace]; !ok {
			return fmt.Errorf("unable to get: %v because of unknown namespace for the cache", key)
		}
	}
	// The cache leaves obj alone when it does not hold the object.
	stored, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("%T is not an object", obj)
	}
	if err := c.store.Get(ctx, key, stored, opts...); err != nil {
		return err
	}
	if selector := c.selectors[gvk]; selector != nil && !selector.Matches(labels.Set(stored.GetLabels())) {
		return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: strings.ToLower(gvk.Kind)}, key.Name)
	}
	return c.store.Get(ctx, key, obj, opts...)
}

func (c *managerClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	gvk, err := c.kind(list)
	if err != nil {
		return err
	}
	switch {
	case c.uncached[gvk]:
		c.live.add(gvk.Kind)
		return c.Client.List(ctx, list, opts...)
	case !c.watched[gvk]:
		return fmt.Errorf("%s is not cached", gvk.Kind)
	}
	namespaces, restricted := c.namespaces[gvk]
	if namespace := (&client.ListOptions{}).ApplyOptions(opts).Namespace; restricted && namespace != "" {
		if _, ok := namespaces[namespace]; !ok {
			return fmt.Errorf("unable to list: %v because of unknown namespace for the cache", namespace)
		}
	}
	if err := c.store.List(ctx, list, opts...); err != nil {
		return err
	}
	selector := c.selectors[gvk]
	if selector == nil && !restricted {
		return nil
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		return err
	}
	var kept []runtime.Object
	for _, item := range items {
		object, ok := item.(client.Object)
		if !ok || (selector != nil && !selector.Matches(labels.Set(object.GetLabels()))) {
			continue
		}
		if _, ok := namespaces[object.GetNamespace()]; restricted && !ok {
			continue
		}
		kept = append(kept, item)
	}
	return meta.SetList(list, kept)
}

// apiReader is the manager's API reader: every read is live.
type apiReader struct {
	client.Reader
	scheme *runtime.Scheme
	live   *liveReads
}

func (a apiReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if gvk, err := apiutil.GVKForObject(obj, a.scheme); err == nil {
		a.live.add(gvk.Kind)
	}
	return a.Reader.Get(ctx, key, obj, opts...)
}

func (a apiReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if gvk, err := apiutil.GVKForObject(list, a.scheme); err == nil {
		a.live.add(strings.TrimSuffix(gvk.Kind, "List"))
	}
	return a.Reader.List(ctx, list, opts...)
}

// cachedFixture is an installation on a fake API server, and an operator
// that reads it as the manager does. Each call of start is an operator
// started again, with an empty cache.
func cachedFixture(t *testing.T, kn *kubeneuronv1alpha1.KubeNeuron, extra ...client.Object) (client.Client, func() *KubeNeuronReconciler, *liveReads) {
	t.Helper()
	api, fixture := reconcileObservabilityFixture(t, kn, extra...)
	live := &liveReads{reads: map[string]int{}}
	namespaces := []string{kn.Spec.Namespace}
	start := func() *KubeNeuronReconciler {
		return &KubeNeuronReconciler{
			Client:                 newManagerClient(t, api, fixture.Scheme, live, namespaces, grantNamespaces),
			APIReader:              apiReader{Reader: api, scheme: fixture.Scheme, live: live},
			Scheme:                 fixture.Scheme,
			OperatorNamespace:      fixture.OperatorNamespace,
			InstallationNamespaces: namespaces,
			DCGMExporterNamespaces: fixture.DCGMExporterNamespaces,
		}
	}
	return api, start, live
}

func operatorIssued(kn *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.KubeNeuron {
	kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerOperator
	return kn
}

var fleetRequest = ctrl.Request{NamespacedName: types.NamespacedName{Name: "fleet"}}

func TestOperatorCachesOnlyItsOwnObjects(t *testing.T) {
	options := CacheOptions(nil, nil)
	if !options.ReaderFailOnMissingInformer {
		t.Error("a cached read of a kind the operator does not watch would start an informer for the whole cluster")
	}
	scheme := newOperatorScheme(t)
	cached := map[string]bool{}
	for object, by := range options.ByObject {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		cached[gvk.Kind] = true
		if by.Label == nil || by.Label.String() != "app.kubernetes.io/managed-by=kubeneuron-operator" {
			t.Errorf("%s is cached by %v", gvk.Kind, by.Label)
		}
	}
	for _, object := range ownedObjects() {
		gvk, _ := apiutil.GVKForObject(object, scheme)
		if !cached[gvk.Kind] {
			t.Errorf("%s is watched without the label selector", gvk.Kind)
		}
	}
	for _, object := range UncachedObjects() {
		gvk, _ := apiutil.GVKForObject(object, scheme)
		if cached[gvk.Kind] {
			t.Errorf("%s is cached", gvk.Kind)
		}
	}

	// Every object of a cached kind that the operator makes carries the
	// label, so its cache sees all of them.
	kn := operatorIssued(managedObservability(testKubeNeuron()))
	kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
	kn.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: "aws"}
	api, start, _ := cachedFixture(t, kn)
	if _, err := start().Reconcile(context.Background(), fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	selector := labels.SelectorFromSet(labels.Set{managedByLabel: managedBy})
	for _, object := range ownedObjects() {
		gvk, _ := apiutil.GVKForObject(object, scheme)
		created, err := scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err != nil {
			t.Fatal(err)
		}
		list := created.(client.ObjectList)
		if err := api.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
		items, _ := meta.ExtractList(list)
		if len(items) == 0 {
			t.Errorf("the reconcile made no %s to check", gvk.Kind)
		}
		for _, item := range items {
			if object := item.(client.Object); !selector.Matches(labels.Set(object.GetLabels())) {
				t.Errorf("%s %s/%s has no managed-by label", gvk.Kind, object.GetNamespace(), object.GetName())
			}
		}
	}
}

// An object with an installation's name that is not the installation's is
// not in the cache. The operator meets it when it creates its own, and
// refuses it as before: it changes nothing.
func TestOperatorRefusesAnObjectOfSomeoneElseItsCacheDoesNotSee(t *testing.T) {
	for _, tc := range []struct {
		name   string
		object client.Object
	}{
		{"runtime ConfigMap", &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fleet" + RuntimeConfigSuffix, Namespace: "kube-neuron-system"},
			Data: map[string]string{"owner": "someone else"}}},
		{"controller Deployment", &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller", Namespace: "kube-neuron-system",
			Labels: map[string]string{"app": "someone-else"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api, start, _ := cachedFixture(t, operatorIssued(testKubeNeuron()), tc.object)
			key := client.ObjectKeyFromObject(tc.object)
			before := tc.object.DeepCopyObject().(client.Object)
			if err := api.Get(ctx, key, before); err != nil {
				t.Fatal(err)
			}
			_, err := start().Reconcile(ctx, fleetRequest)
			if err == nil || !strings.Contains(err.Error(), "already exists and is not controlled by KubeNeuron") {
				t.Fatalf("Reconcile() error = %v, want the object refused", err)
			}
			after := tc.object.DeepCopyObject().(client.Object)
			if err := api.Get(ctx, key, after); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("the object changed:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

// An object of the installation whose managed-by label was removed is not in
// the cache. The operator meets it when it creates it, reads it from the API
// server and sets the label again.
func TestOperatorAdoptsItsObjectWithoutTheLabel(t *testing.T) {
	ctx := context.Background()
	kn := operatorIssued(testKubeNeuron())
	api, start, _ := cachedFixture(t, kn)
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	objects := []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "fleet" + RuntimeConfigSuffix, Namespace: kn.Spec.Namespace}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "fleet-controller", Namespace: kn.Spec.Namespace}},
	}
	for _, object := range objects {
		if err := api.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatal(err)
		}
		delete(object.GetLabels(), managedByLabel)
		if err := api.Update(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	for _, object := range objects {
		if err := api.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatal(err)
		}
		owner := metav1.GetControllerOf(object)
		if object.GetLabels()[managedByLabel] != managedBy || owner == nil || owner.UID != kn.UID {
			t.Errorf("%T %s: labels %v, controller %v", object, object.GetName(), object.GetLabels(), owner)
		}
	}
}

// The TLS Secrets the operator issues carry no managed-by label, so a cache
// selected by it would not hold them, and a restarted operator would issue
// a new CA and new certificates for every workload. They are read from the
// API server.
func TestOperatorFindsItsTLSSecretsAfterARestart(t *testing.T) {
	ctx := context.Background()
	kn := operatorIssued(testKubeNeuron())
	api, start, _ := cachedFixture(t, kn)
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	names := []string{"fleet-controller-server-ca", "fleet-agent-client-ca", "fleet-controller-tls", "fleet-agent-tls"}
	selector := labels.SelectorFromSet(labels.Set{managedByLabel: managedBy})
	issued := map[string]corev1.Secret{}
	for _, name := range names {
		var secret corev1.Secret
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: name}, &secret); err != nil {
			t.Fatal(err)
		}
		if selector.Matches(labels.Set(secret.Labels)) {
			t.Fatalf("Secret %s now carries the managed-by label: this test no longer shows that the Secrets are read uncached", name)
		}
		issued[name] = secret
	}
	if _, err := start().Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() after a restart error = %v", err)
	}
	for _, name := range names {
		var secret corev1.Secret
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: name}, &secret); err != nil {
			t.Fatal(err)
		}
		if secret.ResourceVersion != issued[name].ResourceVersion || !reflect.DeepEqual(secret.Data, issued[name].Data) {
			t.Errorf("Secret %s was issued again after a restart", name)
		}
	}
}

// A reconcile with nothing to change reads every Secret it uses from the API
// server: the four TLS Secrets and the signing keys of the two CAs, with
// Grafana its admin Secret, and with a public listener its key pair, which
// the metrics rules check for a CA as well. The periodic reconcile of a
// settled installation runs every 3 minutes, or 2 with a dcgm-exporter
// scrape.
func TestReconcileReadsItsSecretsLive(t *testing.T) {
	full := operatorIssued(managedObservability(testKubeNeuron()))
	full.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
	full.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	public := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fleet-public-tls", Namespace: "kube-neuron-system"},
		Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")}}
	for _, tc := range []struct {
		name    string
		kn      *kubeneuronv1alpha1.KubeNeuron
		extra   []client.Object
		secrets int
	}{
		{"default", operatorIssued(testKubeNeuron()), nil, 6},
		{"grafana and a public listener", full, []client.Object{public}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, start, live := cachedFixture(t, tc.kn, tc.extra...)
			operator := start()
			if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			live.take()
			if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("second Reconcile() error = %v", err)
			}
			reads := live.take()
			var kinds []string
			for kind, n := range reads {
				kinds = append(kinds, fmt.Sprintf("%s %d", kind, n))
			}
			sort.Strings(kinds)
			t.Logf("live reads in one reconcile: %s", strings.Join(kinds, ", "))
			if reads["Secret"] != tc.secrets {
				t.Errorf("%d live Secret reads, want %d", reads["Secret"], tc.secrets)
			}
		})
	}
}

// Material someone else issues, such as cert-manager, is renewed in place in
// Secrets that carry no label of the operator's cache, and the operator does
// not watch them. Its next reconcile reads them and rolls the workloads that
// mount the renewed one, and only those.
func TestReconcileRollsTheWorkloadsWhenTheirTLSMaterialIsRenewedInPlace(t *testing.T) {
	ctx := context.Background()
	kn := testKubeNeuron()
	kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
	material := func(name, generation string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kn.Spec.Namespace},
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte(name + " certificate " + generation),
				corev1.TLSPrivateKeyKey: []byte(name + " key " + generation),
				"ca.crt":                []byte(name + " authority"),
			}}
	}
	var secrets []client.Object
	for _, name := range []string{"fleet-controller-tls", "fleet-agent-tls", "fleet-controller-server-ca", "fleet-agent-client-ca"} {
		secrets = append(secrets, material(name, "1"))
	}
	api, start, _ := cachedFixture(t, kn, secrets...)
	operator := start()
	digests := func() (controller, agent string) {
		t.Helper()
		if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		var deployment appsv1.Deployment
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: "fleet-controller"}, &deployment); err != nil {
			t.Fatal(err)
		}
		var agents appsv1.DaemonSet
		if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: "fleet-agent"}, &agents); err != nil {
			t.Fatal(err)
		}
		return deployment.Spec.Template.Annotations["kubeneuron.io/tls-digest"], agents.Spec.Template.Annotations["kubeneuron.io/tls-digest"]
	}
	controller, agent := digests()
	if controller == "" || agent == "" {
		t.Fatalf("TLS digests %q and %q, want both", controller, agent)
	}
	for _, tc := range []struct {
		secret                      string
		rollsController, rollsAgent bool
	}{
		{"fleet-controller-tls", true, false},
		{"fleet-agent-tls", false, true},
	} {
		if err := api.Update(ctx, material(tc.secret, "2")); err != nil {
			t.Fatal(err)
		}
		renewedController, renewedAgent := digests()
		if rolled := renewedController != controller; rolled != tc.rollsController {
			t.Errorf("%s renewed: the controller rolled %v, want %v", tc.secret, rolled, tc.rollsController)
		}
		if rolled := renewedAgent != agent; rolled != tc.rollsAgent {
			t.Errorf("%s renewed: the agents rolled %v, want %v", tc.secret, rolled, tc.rollsAgent)
		}
		controller, agent = renewedController, renewedAgent
	}
}

// The mark of a restart, once on every workload the operator writes, is no
// difference to write back, and the operator's own rollouts go on beside it.
func TestReconcileKeepsTheRestartMarkAndStillRollsTheWorkloads(t *testing.T) {
	ctx := context.Background()
	const restartedAt = "2026-01-02T03:04:05Z"
	kn := managedObservability(testKubeNeuron())
	kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
	kn.Spec.TLS.Issuer = kubeneuronv1alpha1.TLSIssuerExternal
	material := func(name, generation string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kn.Spec.Namespace},
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte(name + " certificate " + generation),
				corev1.TLSPrivateKeyKey: []byte(name + " key " + generation),
				"ca.crt":                []byte(name + " authority"),
			}}
	}
	var secrets []client.Object
	for _, name := range []string{"fleet-controller-tls", "fleet-agent-tls", "fleet-controller-server-ca", "fleet-agent-client-ca"} {
		secrets = append(secrets, material(name, "1"))
	}
	api, start, _ := cachedFixture(t, kn, secrets...)
	operator := start()
	type workload struct {
		object   client.Object
		template *corev1.PodTemplateSpec
	}
	workloads := func() map[string]workload {
		t.Helper()
		found := map[string]workload{}
		var deployments appsv1.DeploymentList
		if err := api.List(ctx, &deployments, client.InNamespace(kn.Spec.Namespace)); err != nil {
			t.Fatal(err)
		}
		for i := range deployments.Items {
			found[deployments.Items[i].Name] = workload{&deployments.Items[i], &deployments.Items[i].Spec.Template}
		}
		var daemonSets appsv1.DaemonSetList
		if err := api.List(ctx, &daemonSets, client.InNamespace(kn.Spec.Namespace)); err != nil {
			t.Fatal(err)
		}
		for i := range daemonSets.Items {
			found[daemonSets.Items[i].Name] = workload{&daemonSets.Items[i], &daemonSets.Items[i].Spec.Template}
		}
		return found
	}
	reconcile := func() {
		t.Helper()
		if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}
	reconcile()
	reconcile()
	for _, w := range workloads() {
		metav1.SetMetaDataAnnotation(&w.template.ObjectMeta, "kubectl.kubernetes.io/restartedAt", restartedAt)
		if err := api.Update(ctx, w.object); err != nil {
			t.Fatal(err)
		}
	}
	before := workloads()
	for _, name := range []string{"fleet-controller", "fleet-agent", "fleet-otel-collector", "fleet-metrics-store", "fleet-metrics-rules", "fleet-grafana"} {
		if _, ok := before[name]; !ok {
			t.Errorf("no workload %s to restart", name)
		}
	}
	// changed reconciles and lists the workloads whose template is another one.
	changed := func() []string {
		t.Helper()
		reconcile()
		var names []string
		after := workloads()
		for name, w := range after {
			if got := w.template.Annotations["kubectl.kubernetes.io/restartedAt"]; got != restartedAt {
				t.Errorf("%s: the restart mark is %q, want %q", name, got, restartedAt)
			}
			if !reflect.DeepEqual(w.template, before[name].template) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		before = after
		return names
	}
	written := func() map[string]string {
		versions := map[string]string{}
		for name, w := range workloads() {
			versions[name] = w.object.GetResourceVersion()
		}
		return versions
	}
	marked := written()
	if names := changed(); len(names) != 0 {
		t.Errorf("the restart mark alone changed %v", names)
	}
	if again := written(); !reflect.DeepEqual(again, marked) {
		t.Errorf("a reconcile after the restart wrote workloads: versions %v, then %v", marked, again)
	}

	for _, secret := range []string{"controller", "agent"} {
		if err := api.Update(ctx, material("fleet-"+secret+"-tls", "2")); err != nil {
			t.Fatal(err)
		}
		if names := changed(); !slices.Contains(names, "fleet-"+secret) {
			t.Errorf("a renewed %s certificate changed %v", secret, names)
		}
	}
	var installation kubeneuronv1alpha1.KubeNeuron
	if err := api.Get(ctx, fleetRequest.NamespacedName, &installation); err != nil {
		t.Fatal(err)
	}
	installation.Spec.Observability.Store = &kubeneuronv1alpha1.MetricsStoreSpec{OTLPEndpointSpec: kubeneuronv1alpha1.OTLPEndpointSpec{
		Mode: kubeneuronv1alpha1.IntegrationModeExternal, Endpoint: "https://store.example/opentelemetry",
	}}
	installation.Spec.Observability.Grafana.Datasource = &kubeneuronv1alpha1.GrafanaDatasourceSpec{URL: "https://store.example/prometheus"}
	if err := api.Update(ctx, &installation); err != nil {
		t.Fatal(err)
	}
	names := changed()
	for _, name := range []string{"fleet-otel-collector", "fleet-grafana"} {
		if !slices.Contains(names, name) {
			t.Errorf("another configuration did not change %s, only %v", name, names)
		}
	}
}

// The copy of the public CA carries the managed-by label, so the operator's
// cache sees the ConfigMap it wrote: the next reconcile updates it in place,
// and removes it when ca.crt goes.
func TestOperatorCachesTheCopyOfThePublicCA(t *testing.T) {
	ctx := context.Background()
	kn := operatorIssued(managedObservability(testKubeNeuron()))
	kn.Spec.Notifications.WebhookToken = &kubeneuronv1alpha1.SecretReference{Name: "webhook-token"}
	kn.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	public := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fleet-public-tls", Namespace: "kube-neuron-system"},
		Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key"), "ca.crt": []byte(ca1)}}
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "webhook-token", Namespace: "kube-neuron-system"},
		Data: map[string][]byte{"token": []byte("t")}}
	api, start, _ := cachedFixture(t, kn, public, token)
	operator := start()
	copied := func() (*corev1.ConfigMap, error) {
		var cm corev1.ConfigMap
		err := operator.Get(ctx, client.ObjectKey{Namespace: "kube-neuron-system", Name: "fleet-metrics-rules-ca"}, &cm)
		return &cm, err
	}
	for _, ca := range []string{ca1, ca1 + ca2} {
		public.Data["ca.crt"] = []byte(ca)
		if err := api.Update(ctx, public); err != nil {
			t.Fatal(err)
		}
		if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
			t.Fatalf("Reconcile() with ca.crt %q error = %v", ca, err)
		}
		if cm, err := copied(); err != nil || cm.Data["ca.crt"] != ca {
			t.Fatalf("cached CA copy = %v (%v), want %q", cm.Data, err, ca)
		}
	}
	delete(public.Data, "ca.crt")
	if err := api.Update(ctx, public); err != nil {
		t.Fatal(err)
	}
	if _, err := operator.Reconcile(ctx, fleetRequest); err != nil {
		t.Fatalf("Reconcile() without ca.crt error = %v", err)
	}
	if _, err := copied(); !apierrors.IsNotFound(err) {
		t.Fatalf("the CA copy is still there without ca.crt: %v", err)
	}
}
