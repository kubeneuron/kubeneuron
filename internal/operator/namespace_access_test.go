// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// namespacesAPI is an API server with these namespaces and nothing else.
func namespacesAPI(t *testing.T, names ...string) *fake.ClientBuilder {
	t.Helper()
	scheme := newOperatorScheme(t)
	builder := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(testrestmapper.TestOnlyStaticRESTMapper(scheme))
	for _, name := range names {
		builder = builder.WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	return builder
}

// unavailableAPI fails every read and every create, as an API server that
// does not answer.
func unavailableAPI(t *testing.T) client.Client {
	t.Helper()
	unavailable := apierrors.NewServiceUnavailable("the API server does not answer")
	return namespacesAPI(t).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unavailable
		},
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return unavailable
		},
	}).Build()
}

// The operator works in an installation namespace only if the namespace
// exists and config/rbac, with the RoleBinding kubeneuron-operator-namespace
// there, lets it list and watch every kind it caches. It makes the
// controller's grants in default and kube-system only where config/rbac lets
// it list and watch Roles and RoleBindings. It asks the API server, and lists
// nothing to find out; when the API server does not answer, the check fails.
func TestCheckNamespaces(t *testing.T) {
	ctx := context.Background()
	api := namespacesAPI(t, "default", "kube-neuron", "kube-system", "research", "training").Build()
	var denied []string
	// research has the RoleBinding, as the chart and install.sh make it, and
	// training has none.
	checked := authorizedClient{Client: api, rbac: loadOperatorRBAC(t, []string{"kube-neuron", "research"}, nil), denied: &denied}
	access, err := CheckNamespaces(ctx, checked, []string{"kube-neuron", "removed", "research", "training"})
	if err != nil {
		t.Fatal(err)
	}
	want := NamespaceAccess{Usable: []string{"kube-neuron", "research"}, Unusable: map[string]string{
		"removed": "the namespace does not exist", "training": "the operator may not list configmaps there",
	}, GrantUsable: []string{"default", "kube-system"}, GrantUnusable: map[string]string{}}
	if !reflect.DeepEqual(access, want) {
		t.Errorf("CheckNamespaces() = %+v\nwant %+v", access, want)
	}
	// Someone deleted the RoleBinding kubeneuron-operator-autoscaler-status
	// in kube-system.
	delete(checked.rbac.namespaced, metav1.NamespaceSystem)
	if access, err = CheckNamespaces(ctx, checked, []string{"kube-neuron"}); err != nil {
		t.Fatal(err)
	}
	want = NamespaceAccess{Usable: []string{"kube-neuron"}, Unusable: map[string]string{},
		GrantUsable: []string{"default"}, GrantUnusable: map[string]string{"kube-system": "the operator may not list roles there"}}
	if !reflect.DeepEqual(access, want) {
		t.Errorf("without the RoleBinding in kube-system, CheckNamespaces() = %+v\nwant %+v", access, want)
	}
	if len(denied) != 0 {
		t.Errorf("the check asked for what config/rbac does not allow: %q", denied)
	}
	if access, err := CheckNamespaces(ctx, unavailableAPI(t), []string{"kube-neuron"}); err == nil {
		t.Errorf("CheckNamespaces() = %+v with an API server that does not answer, want an error", access)
	}
}

// Every minute the operator checks the installation namespaces again. While
// those it may work in stay the same, and while the check fails, it runs
// on. When they changed, it stops, to be started again with a cache for
// them: here a RoleBinding is made in training, then the RoleBinding of
// research is deleted while the operator runs, then the namespace training,
// then the RoleBinding of the operator in kube-system, which is then made
// again.
func TestNamespaceWatchStopsWhenTheUsableNamespacesChange(t *testing.T) {
	api := namespacesAPI(t, "default", "kube-neuron", "kube-system", "research", "training").Build()
	namespaces := []string{"kube-neuron", "research", "training"}
	var denied []string
	checked := authorizedClient{Client: api, rbac: loadOperatorRBAC(t, []string{"kube-neuron", "research"}, nil), denied: &denied}
	watch := func(c client.Client, access NamespaceAccess) error {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		return (&NamespaceWatch{Client: c, Namespaces: namespaces, Usable: access.Usable, GrantUsable: access.GrantUsable,
			Interval: time.Millisecond}).Start(ctx)
	}
	restart := func() NamespaceAccess {
		t.Helper()
		access, err := CheckNamespaces(context.Background(), checked, namespaces)
		if err != nil {
			t.Fatal(err)
		}
		return access
	}

	access := restart()
	if err := watch(checked, access); err != nil {
		t.Fatalf("with the namespaces as they were, Start() = %v, want to run on", err)
	}
	if err := watch(unavailableAPI(t), access); err != nil {
		t.Fatalf("with a check that fails, Start() = %v, want to run on", err)
	}

	checked.rbac = loadOperatorRBAC(t, namespaces, nil)
	if err := watch(checked, access); !errors.Is(err, ErrNamespacesChanged) {
		t.Fatalf("after a RoleBinding was made in training, Start() = %v, want ErrNamespacesChanged", err)
	}
	if access = restart(); !reflect.DeepEqual(access.Usable, namespaces) {
		t.Fatalf("after the restart, usable = %v", access.Usable)
	}

	delete(checked.rbac.namespaced, "research")
	if err := watch(checked, access); !errors.Is(err, ErrNamespacesChanged) {
		t.Fatalf("after the RoleBinding of research was deleted, Start() = %v, want ErrNamespacesChanged", err)
	}
	if access = restart(); access.Unusable["research"] != "the operator may not list configmaps there" {
		t.Fatalf("after the restart, research: %+v", access)
	}

	if err := api.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "training"}}); err != nil {
		t.Fatal(err)
	}
	if err := watch(checked, access); !errors.Is(err, ErrNamespacesChanged) {
		t.Fatalf("after the namespace training was deleted, Start() = %v, want ErrNamespacesChanged", err)
	}
	if access = restart(); !reflect.DeepEqual(access.Usable, []string{"kube-neuron"}) || access.Unusable["training"] != namespaceMissing {
		t.Fatalf("after the restart: %+v", access)
	}

	inKubeSystem := checked.rbac.namespaced[metav1.NamespaceSystem]
	delete(checked.rbac.namespaced, metav1.NamespaceSystem)
	if err := watch(checked, access); !errors.Is(err, ErrNamespacesChanged) {
		t.Fatalf("after the RoleBinding in kube-system was deleted, Start() = %v, want ErrNamespacesChanged", err)
	}
	if access = restart(); !reflect.DeepEqual(access.GrantUsable, []string{"default"}) ||
		access.GrantUnusable["kube-system"] != "the operator may not list roles there" {
		t.Fatalf("after the restart: %+v", access)
	}
	checked.rbac.namespaced[metav1.NamespaceSystem] = inKubeSystem
	if err := watch(checked, access); !errors.Is(err, ErrNamespacesChanged) {
		t.Fatalf("after the RoleBinding in kube-system was made again, Start() = %v, want ErrNamespacesChanged", err)
	}
	if access = restart(); !reflect.DeepEqual(access.GrantUsable, grantNamespaces) {
		t.Fatalf("after the restart: %+v", access)
	}
	if len(denied) != 0 {
		t.Errorf("the check asked for what config/rbac does not allow: %q", denied)
	}
}

// apiRequest is one request to the fake API server.
type apiRequest struct {
	verb, namespace, resource, name, subresource string
}

// fakeAPIServer is enough of an API server for the operator's manager: it
// serves lists of the kinds it is given, with installations and nothing
// else, watches that send nothing, status patches of installations and
// events, and records every request. It refuses every list and watch in the
// namespaces of forbidden, as RBAC does where the operator has no
// RoleBinding.
type fakeAPIServer struct {
	scheme        *runtime.Scheme
	kinds         map[schema.GroupVersionResource]schema.GroupVersionKind
	installations []kubeneuronv1alpha1.KubeNeuron
	forbidden     map[string]bool
	stop          chan struct{}
	patched       chan string
	refusePatches bool

	mu       sync.Mutex
	requests []apiRequest
}

func newFakeAPIServer(t *testing.T, scheme *runtime.Scheme, mapper meta.RESTMapper, installations ...kubeneuronv1alpha1.KubeNeuron) *fakeAPIServer {
	t.Helper()
	s := &fakeAPIServer{scheme: scheme, kinds: map[schema.GroupVersionResource]schema.GroupVersionKind{},
		installations: installations, forbidden: map[string]bool{}, stop: make(chan struct{}), patched: make(chan string, 16)}
	for gvk := range scheme.AllKnownTypes() {
		if mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err == nil {
			s.kinds[mapping.Resource] = gvk
		}
	}
	return s
}

// apiPath splits the path of a request to the API server.
func apiPath(path string) (schema.GroupVersion, apiRequest) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	var gv schema.GroupVersion
	switch {
	case len(parts) >= 2 && parts[0] == "api":
		gv, parts = schema.GroupVersion{Version: parts[1]}, parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		gv, parts = schema.GroupVersion{Group: parts[1], Version: parts[2]}, parts[3:]
	default:
		return gv, apiRequest{resource: path}
	}
	var request apiRequest
	if len(parts) >= 3 && parts[0] == "namespaces" {
		request.namespace, parts = parts[1], parts[2:]
	}
	if len(parts) > 0 {
		request.resource = parts[0]
	}
	if len(parts) > 1 {
		request.name = parts[1]
	}
	if len(parts) > 2 {
		request.subresource = parts[2]
	}
	return gv, request
}

func (s *fakeAPIServer) write(w http.ResponseWriter, status int, object any) {
	data, err := json.Marshal(object)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (s *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	gv, request := apiPath(r.URL.Path)
	request.verb = strings.ToLower(r.Method)
	if r.Method == http.MethodGet && request.name == "" {
		request.verb = "list"
		if r.URL.Query().Get("watch") == "true" {
			request.verb = "watch"
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, request)
	s.mu.Unlock()
	gvk, served := s.kinds[gv.WithResource(request.resource)]
	switch {
	case (request.verb == "list" || request.verb == "watch") && s.forbidden[request.namespace]:
		s.write(w, http.StatusForbidden, apierrors.NewForbidden(schema.GroupResource{Group: gv.Group, Resource: request.resource}, "",
			errors.New("no RoleBinding of the operator here")).Status())
	case request.verb == "watch" && served:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.URL.Query().Get("sendInitialEvents") == "true" {
			s.writeInitialEvents(w, gvk)
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-s.stop:
		}
	case request.verb == "list" && served:
		listGVK := gvk.GroupVersion().WithKind(gvk.Kind + "List")
		list, err := s.scheme.New(listGVK)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if gvk.Kind == "KubeNeuron" {
			var items []runtime.Object
			for i := range s.installations {
				items = append(items, &s.installations[i])
			}
			_ = meta.SetList(list, items)
		}
		accessor, _ := meta.ListAccessor(list)
		accessor.SetResourceVersion("1")
		list.GetObjectKind().SetGroupVersionKind(listGVK)
		s.write(w, http.StatusOK, list)
	case request.verb == "patch" && s.refusePatches:
		s.write(w, http.StatusForbidden, apierrors.NewForbidden(schema.GroupResource{Resource: request.resource}, request.name, errors.New("not now")).Status())
	case request.verb == "patch" && request.resource == "kubeneurons" && request.subresource == "status":
		for _, installation := range s.installations {
			if installation.Name == request.name {
				installation.SetGroupVersionKind(gvk)
				s.write(w, http.StatusOK, &installation)
				s.patched <- request.name + " " + string(body)
				return
			}
		}
		s.write(w, http.StatusNotFound, apierrors.NewNotFound(schema.GroupResource{Resource: request.resource}, request.name).Status())
	case request.resource == "events":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	default:
		s.write(w, http.StatusNotFound, apierrors.NewNotFound(schema.GroupResource{Group: gv.Group, Resource: request.resource}, request.name).Status())
	}
}

// writeInitialEvents answers a watch that asks for the initial state, as
// client-go's reflectors do by default from v0.35: an ADDED event for each
// object, then the bookmark that ends them.
func (s *fakeAPIServer) writeInitialEvents(w http.ResponseWriter, gvk schema.GroupVersionKind) {
	enc := json.NewEncoder(w)
	if gvk.Kind == "KubeNeuron" {
		for i := range s.installations {
			installation := s.installations[i]
			installation.SetGroupVersionKind(gvk)
			installation.ResourceVersion = "1"
			_ = enc.Encode(map[string]any{"type": "ADDED", "object": &installation})
		}
	}
	_ = enc.Encode(map[string]any{"type": "BOOKMARK", "object": map[string]any{
		"apiVersion": gvk.GroupVersion().String(), "kind": gvk.Kind,
		"metadata": map[string]any{"resourceVersion": "1", "annotations": map[string]string{metav1.InitialEventsAnnotationKey: "true"}},
	}})
}

// listed are the resources listed or watched, each with the namespace, or
// "*" for the whole cluster.
func (s *fakeAPIServer) listed(namespaced map[string]bool) (cluster []string, ofANamespace []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, request := range s.requests {
		if request.verb != "list" && request.verb != "watch" {
			continue
		}
		switch {
		case !namespaced[request.resource]:
			cluster = append(cluster, request.resource)
		case request.namespace == "":
			ofANamespace = append(ofANamespace, request.resource+" in *")
		default:
			ofANamespace = append(ofANamespace, request.resource+" in "+request.namespace)
		}
	}
	slices.Sort(cluster)
	slices.Sort(ofANamespace)
	return slices.Compact(cluster), slices.Compact(ofANamespace)
}

// An installation namespace the operator may not work in is left out of its
// cache, so that it cannot keep the cache of the others from syncing. With
// none it may work in, the operator watches nothing of a namespace, neither
// there nor in the whole cluster: it is Ready, and marks each installation
// NamespaceNotPermitted with the reason and the fix. So is kube-system, or
// default, where it may not list Roles: one Role informer that may not list
// would keep the whole cache from syncing, as the last case shows. The real
// manager and cache run here against a fake API server.
func TestOperatorWithoutAUsableNamespaceListsNothingOfANamespace(t *testing.T) {
	scheme := newOperatorScheme(t)
	mapper := meta.NewDefaultRESTMapper(nil)
	namespaced := map[string]bool{}
	for _, object := range ownedObjects() {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		mapper.Add(gvk, meta.RESTScopeNamespace)
		plural, _ := meta.UnsafeGuessKindToResource(gvk)
		namespaced[plural.Resource] = true
	}
	for _, object := range append(configurationObjects(), &kubeneuronv1alpha1.KubeNeuron{}) {
		gvk, err := apiutil.GVKForObject(object, scheme)
		if err != nil {
			t.Fatal(err)
		}
		mapper.Add(gvk, meta.RESTScopeRoot)
	}
	cluster := []string{"acceleratorruntimeprofiles", "gpumaintenancewindows", "gpunodeconfigs", "gpuplaybooks",
		"gpuremediationpolicies", "gpusignalmappings", "kubeneurons"}
	var inKubeNeuron []string
	for resource := range namespaced {
		inKubeNeuron = append(inKubeNeuron, resource+" in kube-neuron")
	}
	inKubeNeuron = append(inKubeNeuron, "rolebindings in default", "rolebindings in kube-system", "roles in default", "roles in kube-system")
	slices.Sort(inKubeNeuron)
	var notInKubeSystem []string
	for _, listed := range inKubeNeuron {
		if !strings.HasSuffix(listed, " in kube-system") {
			notInKubeSystem = append(notInKubeSystem, listed)
		}
	}
	const lab = "The operator does not manage the installation in namespace training, so it changed nothing there: the operator does not have the permissions it needs there. " +
		"Create the RoleBinding kubeneuron-operator-namespace there, and the operator notices it within a minute: " +
		"with install.sh, run it again as for an upgrade, which makes it; with Helm, run helm upgrade; with the install manifest, run: " +
		"kubectl -n training create rolebinding kubeneuron-operator-namespace --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator"

	installation := func(name, namespace string) kubeneuronv1alpha1.KubeNeuron {
		kn := testKubeNeuron()
		kn.Name, kn.UID, kn.Generation, kn.ResourceVersion, kn.Spec.Namespace = name, types.UID("uid-"+name), 1, "1", namespace
		return *kn
	}
	for _, tc := range []struct {
		name          string
		usable        []string
		unusable      map[string]string
		grantUsable   []string
		forbidden     string
		installations []kubeneuronv1alpha1.KubeNeuron
		ofANamespace  []string
		messages      map[string]string
		// unsynced: the cache cannot sync, and no installation is reconciled.
		unsynced bool
	}{
		{
			name:          "none usable",
			unusable:      map[string]string{"kube-neuron": namespaceMissing, "training": "the operator may not list configmaps there"},
			grantUsable:   grantNamespaces,
			installations: []kubeneuronv1alpha1.KubeNeuron{installation("fleet", "kube-neuron"), installation("lab", "training")},
			messages: map[string]string{
				"fleet": "The operator does not manage the installation in namespace kube-neuron, so it changed nothing there: the namespace does not exist. " +
					"Create it, with the RoleBinding kubeneuron-operator-namespace in it, and the operator notices them within a minute: " +
					"with install.sh, create the namespace and run install.sh again as for an upgrade, which makes the RoleBinding; " +
					"with Helm, create the namespace and run helm upgrade; " +
					"with the install manifest, run: kubectl create namespace kube-neuron && " +
					"kubectl -n kube-neuron create rolebinding kubeneuron-operator-namespace --clusterrole=kubeneuron-operator-namespace --serviceaccount=kube-neuron:kubeneuron-operator",
				"lab": lab,
			},
		},
		{
			name:          "one usable",
			usable:        []string{"kube-neuron"},
			unusable:      map[string]string{"training": "the operator may not list configmaps there"},
			grantUsable:   grantNamespaces,
			installations: []kubeneuronv1alpha1.KubeNeuron{installation("lab", "training")},
			ofANamespace:  inKubeNeuron,
			messages:      map[string]string{"lab": lab},
		},
		{
			name:          "no RoleBinding in kube-system",
			usable:        []string{"kube-neuron"},
			unusable:      map[string]string{"training": "the operator may not list configmaps there"},
			grantUsable:   []string{"default"},
			forbidden:     metav1.NamespaceSystem,
			installations: []kubeneuronv1alpha1.KubeNeuron{installation("lab", "training")},
			ofANamespace:  notInKubeSystem,
			messages:      map[string]string{"lab": lab},
		},
		{
			name:          "no RoleBinding in kube-system, cached there all the same",
			usable:        []string{"kube-neuron"},
			unusable:      map[string]string{"training": "the operator may not list configmaps there"},
			grantUsable:   grantNamespaces,
			forbidden:     metav1.NamespaceSystem,
			installations: []kubeneuronv1alpha1.KubeNeuron{installation("lab", "training")},
			messages:      map[string]string{},
			unsynced:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newFakeAPIServer(t, scheme, mapper, tc.installations...)
			if tc.forbidden != "" {
				server.forbidden[tc.forbidden] = true
			}
			httpServer := httptest.NewServer(server)
			defer httpServer.Close()
			defer close(server.stop)

			namespaces := []string{"kube-neuron", "training"}
			access := NamespaceAccess{Usable: tc.usable, Unusable: tc.unusable, GrantUsable: tc.grantUsable}
			mgr, err := ctrl.NewManager(&rest.Config{Host: httpServer.URL, ContentConfig: rest.ContentConfig{ContentType: runtime.ContentTypeJSON}}, ctrl.Options{
				Scheme:         scheme,
				Logger:         logr.Discard(),
				MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return mapper, nil },
				Metrics:        metricsserver.Options{BindAddress: "0"},
				Cache:          CacheOptions(access.CacheNamespaces(namespaces), access.GrantUsable),
				Client:         client.Options{Cache: &client.CacheOptions{DisableFor: UncachedObjects()}},
				Controller:     config.Controller{SkipNameValidation: ptr.To(true)},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := (&KubeNeuronReconciler{
				Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme,
				Recorder:               mgr.GetEventRecorderFor("kubeneuron-operator"), //nolint:staticcheck // The event Roles grant core events only; events.k8s.io comes with its own RBAC change.
				InstallationNamespaces: namespaces, UnusableNamespaces: access.Unusable,
			}).SetupWithManager(mgr); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			stopped := make(chan error, 1)
			go func() { stopped <- mgr.Start(ctx) }()

			// The controller starts its workers once all it watches has
			// synced, so a status patch means every list was made.
			wait := 30 * time.Second
			if tc.unsynced {
				wait = 3 * time.Second
			}
			timeout := time.After(wait)
			got := map[string]string{}
		patches:
			for len(got) < len(tc.installations) {
				select {
				case patch := <-server.patched:
					name, body, _ := strings.Cut(patch, " ")
					var status struct {
						Status kubeneuronv1alpha1.KubeNeuronStatus `json:"status"`
					}
					if err := json.Unmarshal([]byte(body), &status); err != nil {
						t.Fatal(err)
					}
					if ready := meta.FindStatusCondition(status.Status.Conditions, "Ready"); ready != nil && ready.Reason == namespaceNotPermitted {
						got[name] = ready.Message
					}
				case err := <-stopped:
					t.Fatalf("the manager stopped: %v", err)
				case <-timeout:
					if tc.unsynced {
						break patches
					}
					t.Fatalf("no NamespaceNotPermitted status in %s; got %v", wait, got)
				}
			}
			if !reflect.DeepEqual(got, tc.messages) {
				t.Errorf("Ready messages = %q\nwant %q", got, tc.messages)
			}
			// The operator's readiness check.
			syncCtx, cancelSync := context.WithTimeout(ctx, 500*time.Millisecond)
			synced := mgr.GetCache().WaitForCacheSync(syncCtx)
			cancelSync()
			switch {
			case tc.unsynced && synced:
				t.Error("the cache synced, though it may not list Roles in kube-system: the other cases prove nothing")
			case !tc.unsynced && !synced:
				t.Error("the cache is not synced: the operator would not be Ready")
			}
			cancel()
			stopErr := <-stopped
			listedCluster, listedOfANamespace := server.listed(namespaced)
			if tc.unsynced {
				if !slices.Contains(listedOfANamespace, "roles in kube-system") {
					t.Errorf("kinds of a namespace listed or watched = %q, want roles in kube-system among them", listedOfANamespace)
				}
				return
			}
			if stopErr != nil {
				t.Errorf("the manager stopped with %v", stopErr)
			}
			if !reflect.DeepEqual(listedCluster, cluster) {
				t.Errorf("cluster kinds listed or watched = %q, want %q", listedCluster, cluster)
			}
			if !reflect.DeepEqual(listedOfANamespace, tc.ofANamespace) {
				t.Errorf("kinds of a namespace listed or watched = %q, want %q", listedOfANamespace, tc.ofANamespace)
			}
		})
	}
}

// The manager paces failed passes as the reconciler says: with the pause that
// the library lets grow, the last of these passes would come after minutes.
func TestTheManagerKeepsToThePauseAfterAFailedPass(t *testing.T) {
	const passes = 20
	scheme := newOperatorScheme(t)
	mapper := meta.NewDefaultRESTMapper(nil)
	for scope, objects := range map[meta.RESTScope][]client.Object{
		meta.RESTScopeNamespace: ownedObjects(),
		meta.RESTScopeRoot:      append(configurationObjects(), &kubeneuronv1alpha1.KubeNeuron{}),
	} {
		for _, object := range objects {
			gvk, err := apiutil.GVKForObject(object, scheme)
			if err != nil {
				t.Fatal(err)
			}
			mapper.Add(gvk, scope)
		}
	}
	installation := kubeneuronv1alpha1.KubeNeuron{ObjectMeta: metav1.ObjectMeta{Name: "lab", UID: "uid-lab", Generation: 1}}
	installation.Spec.Namespace = "training"
	server := newFakeAPIServer(t, scheme, mapper, installation)
	server.refusePatches = true
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	defer close(server.stop)

	unusable := map[string]string{"training": "the operator may not list configmaps there"}
	mgr, err := ctrl.NewManager(&rest.Config{Host: httpServer.URL, ContentConfig: rest.ContentConfig{ContentType: runtime.ContentTypeJSON}}, ctrl.Options{
		Scheme:         scheme,
		Logger:         logr.Discard(),
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return mapper, nil },
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Cache:          CacheOptions((&NamespaceAccess{Unusable: unusable}).CacheNamespaces([]string{"training"}), nil),
		Client:         client.Options{Cache: &client.CacheOptions{DisableFor: UncachedObjects()}},
		Controller:     config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&KubeNeuronReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: scheme,
		InstallationNamespaces: []string{"training"}, UnusableNamespaces: unusable,
		longestRetry: 10 * time.Millisecond,
	}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	patches := func() (n int) {
		server.mu.Lock()
		defer server.mu.Unlock()
		for _, request := range server.requests {
			if request.verb == "patch" {
				n++
			}
		}
		return n
	}
	look := time.NewTicker(20 * time.Millisecond)
	defer look.Stop()
	for patches() < passes {
		select {
		case err := <-stopped:
			t.Fatalf("the manager stopped after %d passes: %v", patches(), err)
		case <-look.C:
		}
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("the manager stopped with %v", err)
	}
}
