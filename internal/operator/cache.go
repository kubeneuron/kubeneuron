// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"maps"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// managedByLabel marks every object the operator makes for an installation,
// except the TLS Secrets it issues. Its cache holds only objects with it.
const (
	managedByLabel = "app.kubernetes.io/managed-by"
	managedBy      = "kubeneuron-operator"
)

// ownedObjects are the kinds the operator makes for an installation and
// watches through its cache.
func ownedObjects() []client.Object {
	return []client.Object{
		&corev1.ConfigMap{}, &corev1.Service{}, &corev1.ServiceAccount{}, &corev1.PersistentVolumeClaim{},
		&rbacv1.Role{}, &rbacv1.RoleBinding{}, &appsv1.Deployment{}, &appsv1.DaemonSet{},
		&policyv1.PodDisruptionBudget{}, &networkingv1.NetworkPolicy{},
	}
}

// UncachedObjects are read from the API server at every read, and neither
// cached nor watched: Secrets, so that no Secret's data stays in the
// operator's memory, cluster role bindings, of which it reads only its own,
// by name, and cluster roles, of which it reads only the controller's, by
// name, to see that they exist. A change to one of them is seen at the next
// reconcile, at the latest at the periodic one.
func UncachedObjects() []client.Object {
	return []client.Object{&corev1.Secret{}, &rbacv1.ClusterRoleBinding{}, &rbacv1.ClusterRole{}}
}

// CacheOptions keep in the operator's cache the objects it made, by their
// managed-by label, and the KubeNeuron resources. Objects of a namespace are
// watched in the installation namespaces only, where its permissions are,
// and Roles and RoleBindings also in grantNamespaces, those of kube-system
// and default where it may list them, where it makes the controller's grants
// for the autoscaler status and node events. No installation namespaces, as
// in tests, watches every namespace. A cached read of a kind it does not
// watch fails instead of starting an informer for every object of that kind
// in the cluster.
func CacheOptions(installationNamespaces, grantNamespaces []string) cache.Options {
	selector := labels.SelectorFromSet(labels.Set{managedByLabel: managedBy})
	options := cache.Options{ByObject: map[client.Object]cache.ByObject{}, ReaderFailOnMissingInformer: true}
	var roleNamespaces map[string]cache.Config
	if len(installationNamespaces) > 0 {
		options.DefaultNamespaces = map[string]cache.Config{}
		roleNamespaces = map[string]cache.Config{}
		for _, namespace := range grantNamespaces {
			roleNamespaces[namespace] = cache.Config{}
		}
		for _, namespace := range installationNamespaces {
			options.DefaultNamespaces[namespace] = cache.Config{}
			roleNamespaces[namespace] = cache.Config{}
		}
	}
	for _, object := range ownedObjects() {
		config := cache.ByObject{Label: selector}
		switch object.(type) {
		case *rbacv1.Role, *rbacv1.RoleBinding:
			config.Namespaces = maps.Clone(roleNamespaces)
		}
		options.ByObject[object] = config
	}
	return options
}

// createOrUpdate is controllerutil.CreateOrUpdate on the label-selected
// cache. The cache does not see an object of the installation without the
// managed-by label, such as one whose label was removed by hand, so the
// create meets it. The object is then read from the API server and updated
// through mutate, which refuses an object that is not the installation's, as
// before, and sets the label again.
func (r *KubeNeuronReconciler) createOrUpdate(ctx context.Context, object client.Object, mutate controllerutil.MutateFn) (controllerutil.OperationResult, error) {
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, object, mutate)
	if !apierrors.IsAlreadyExists(err) {
		return result, err
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	key := client.ObjectKeyFromObject(object)
	// The create left the wanted state in object: read the stored one into
	// an empty object.
	value := reflect.ValueOf(object).Elem()
	value.Set(reflect.Zero(value.Type()))
	if err := reader.Get(ctx, key, object); err != nil {
		return controllerutil.OperationResultNone, err
	}
	existing := object.DeepCopyObject()
	if err := mutate(); err != nil {
		return controllerutil.OperationResultNone, err
	}
	if client.ObjectKeyFromObject(object) != key {
		return controllerutil.OperationResultNone, errors.New("MutateFn cannot mutate object name and/or object namespace")
	}
	if equality.Semantic.DeepEqual(existing, object) {
		return controllerutil.OperationResultNone, nil
	}
	if err := r.Update(ctx, object); err != nil {
		return controllerutil.OperationResultNone, err
	}
	return controllerutil.OperationResultUpdated, nil
}
