// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// The namespaces the shipped manifests give the operator: installations in
// kube-neuron, and dcgm-exporter where GPU Operator runs it.
const (
	DefaultInstallationNamespaces = "kube-neuron"
	DefaultDCGMExporterNamespaces = "gpu-operator"
)

// namespaceNotPermitted is the Ready reason of an installation in a
// namespace the operator may not manage.
const namespaceNotPermitted = "NamespaceNotPermitted"

// ParseNamespaces reads a comma-separated list of namespace names, such as
// the operator's --installation-namespaces. Blank entries and repeats are
// dropped, and the result is sorted.
func ParseNamespaces(value string) ([]string, error) {
	var namespaces []string
	for _, field := range strings.Split(value, ",") {
		name := strings.TrimSpace(field)
		if name == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
			return nil, fmt.Errorf("%q is not a namespace name: %s", name, strings.Join(errs, "; "))
		}
		namespaces = append(namespaces, name)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// grantNamespaces are the namespaces outside the installation namespaces
// where the operator grants an installation's controller a read: node
// events in default, on Azure, and the cluster autoscaler's status in
// kube-system, on AWS. Its cache holds its Roles and RoleBindings there.
var grantNamespaces = []string{nodeEventsNamespace, metav1.NamespaceSystem}

// grantObjects are the kinds the operator caches in grantNamespaces.
func grantObjects() []client.Object {
	return []client.Object{&rbacv1.Role{}, &rbacv1.RoleBinding{}}
}

// NamespaceAccess says in which installation namespaces the operator may
// work: those that exist and where it may list and watch every kind it
// caches. Its cache covers only these, as one informer that may not list
// keeps the whole cache from syncing, and with it every installation.
type NamespaceAccess struct {
	Usable []string
	// Unusable gives the reason for each of the others.
	Unusable map[string]string
	// GrantUsable are the namespaces of grantNamespaces where the operator
	// may list and watch Roles and RoleBindings, and so make the grants
	// there; its cache covers only these. GrantUnusable gives the reason
	// for each of the others.
	GrantUsable   []string
	GrantUnusable map[string]string
}

// CacheNamespaces are the namespaces for the cache: the usable ones. With
// none, the operator watches nothing of a namespace (see SetupWithManager),
// and configured keeps the cache from covering the whole cluster, which it
// would with no namespace.
func (a NamespaceAccess) CacheNamespaces(configured []string) []string {
	if len(a.Usable) > 0 {
		return a.Usable
	}
	return configured
}

// namespaceMissing is the reason for a namespace that does not exist.
const namespaceMissing = "the namespace does not exist"

// CheckNamespaces asks the API server, for each installation namespace and
// each of grantNamespaces, whether it exists and, by
// SelfSubjectAccessReviews, whether the operator may list and watch each
// kind it caches there. An error of the API server fails the check: it
// tells nothing about the namespaces.
func CheckNamespaces(ctx context.Context, c client.Client, namespaces []string) (NamespaceAccess, error) {
	access := NamespaceAccess{Unusable: map[string]string{}, GrantUnusable: map[string]string{}}
	for _, namespace := range namespaces {
		reason, err := namespaceUnusable(ctx, c, namespace, ownedObjects())
		if err != nil {
			return NamespaceAccess{}, err
		}
		if reason == "" {
			access.Usable = append(access.Usable, namespace)
		} else {
			access.Unusable[namespace] = reason
		}
	}
	for _, namespace := range grantNamespaces {
		reason, err := namespaceUnusable(ctx, c, namespace, grantObjects())
		if err != nil {
			return NamespaceAccess{}, err
		}
		if reason == "" {
			access.GrantUsable = append(access.GrantUsable, namespace)
		} else {
			access.GrantUnusable[namespace] = reason
		}
	}
	return access, nil
}

func namespaceUnusable(ctx context.Context, c client.Client, namespace string, objects []client.Object) (string, error) {
	err := c.Get(ctx, client.ObjectKey{Name: namespace}, &corev1.Namespace{})
	if apierrors.IsNotFound(err) {
		return namespaceMissing, nil
	}
	if err != nil {
		return "", fmt.Errorf("get namespace %s: %w", namespace, err)
	}
	for _, object := range objects {
		gvk, err := apiutil.GVKForObject(object, c.Scheme())
		if err != nil {
			return "", err
		}
		mapping, err := c.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return "", err
		}
		for _, verb := range []string{"list", "watch"} {
			review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: namespace, Verb: verb, Group: gvk.Group, Resource: mapping.Resource.Resource,
				},
			}}
			if err := c.Create(ctx, review); err != nil {
				return "", fmt.Errorf("review %s %s in namespace %s: %w", verb, mapping.Resource.Resource, namespace, err)
			}
			if !review.Status.Allowed {
				return fmt.Sprintf("the operator may not %s %s there", verb, mapping.Resource.Resource), nil
			}
		}
	}
	return "", nil
}

// ErrNamespacesChanged stops the operator when the namespaces it may work
// in are no longer those it started with. It is started again, with a cache
// for the new ones.
var ErrNamespacesChanged = errors.New("the namespaces the operator may work in changed")

// NamespaceWatch checks the installation namespaces and grantNamespaces
// every Interval, as at the start, and returns ErrNamespacesChanged when the
// ones the operator may work in changed: a RoleBinding was made in a
// namespace, or a namespace or its RoleBinding was deleted. A failed check is
// tried again at the next interval.
type NamespaceWatch struct {
	Client      client.Client
	Namespaces  []string
	Usable      []string
	GrantUsable []string
	Interval    time.Duration
}

// NeedLeaderElection is false: every replica has a cache to start again.
func (w *NamespaceWatch) NeedLeaderElection() bool { return false }

func (w *NamespaceWatch) Start(ctx context.Context) error {
	log := ctrl.Log.WithName("installation-namespaces")
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		access, err := CheckNamespaces(ctx, w.Client, w.Namespaces)
		if err != nil {
			log.Error(err, "could not check the installation namespaces; trying again")
			continue
		}
		if !slices.Equal(access.Usable, w.Usable) || !slices.Equal(access.GrantUsable, w.GrantUsable) {
			log.Info("the namespaces the operator may work in changed; it stops, to be started again with them",
				"before", w.Usable, "now", access.Usable, "unusable", access.Unusable,
				"grantsBefore", w.GrantUsable, "grantsNow", access.GrantUsable, "grantsUnusable", access.GrantUnusable)
			return ErrNamespacesChanged
		}
	}
}

// watchesNamespaces reports whether the operator works in a namespace: in
// tests, with no list, in every one.
func (r *KubeNeuronReconciler) watchesNamespaces() bool {
	for _, namespace := range r.InstallationNamespaces {
		if _, unusable := r.UnusableNamespaces[namespace]; !unusable {
			return true
		}
	}
	return len(r.InstallationNamespaces) == 0
}

// operatorAccount is the operator's ServiceAccount, as a RoleBinding names
// it: the one its Deployment runs as, in the operator's namespace.
func (r *KubeNeuronReconciler) operatorAccount() string {
	namespace := r.OperatorNamespace
	if namespace == "" {
		namespace = DefaultInstallationNamespaces
	}
	account := r.OperatorServiceAccount
	if account == "" {
		account = "kubeneuron-operator"
	}
	return namespace + ":" + account
}

// bindCommand is the command that binds the ClusterRole name to the
// operator in namespace, with a RoleBinding of the same name.
func (r *KubeNeuronReconciler) bindCommand(name, namespace string) string {
	return fmt.Sprintf("kubectl -n %s create rolebinding %s --clusterrole=%s --serviceaccount=%s", namespace, name, name, r.operatorAccount())
}

// permissionsMissing is what a condition says of a namespace where the
// operator lacks a permission it checks for; its log names the permission.
const permissionsMissing = "the operator does not have the permissions it needs there"

// namespaceNotPermittedMessage says why the operator may not manage an
// installation in namespace, and how to change that; it is empty when it
// may. Its cache and its permissions cover only the namespaces of
// --installation-namespaces that it may work in; with no list, as in tests,
// every namespace is permitted. Each message ends with a command.
func (r *KubeNeuronReconciler) namespaceNotPermittedMessage(namespace string) string {
	bind := r.bindCommand("kubeneuron-operator-namespace", namespace)
	if len(r.InstallationNamespaces) > 0 && !slices.Contains(r.InstallationNamespaces, namespace) {
		return fmt.Sprintf("The operator does not manage installations in namespace %s, so it changed nothing there: it manages them only in %s. "+
			"To add %s: with install.sh, run it again as for an upgrade, which adds the namespace of every KubeNeuron; "+
			"with Helm, add it to the value installationNamespaces and run helm upgrade; "+
			"with the install manifest, add it to the operator's --installation-namespaces, as docs/upgrade.md shows, and run: %s",
			namespace, strings.Join(r.InstallationNamespaces, ", "), namespace, bind)
	}
	reason, unusable := r.UnusableNamespaces[namespace]
	if !unusable {
		return ""
	}
	if reason == namespaceMissing {
		return fmt.Sprintf("The operator does not manage the installation in namespace %s, so it changed nothing there: %s. "+
			"Create it, with the RoleBinding kubeneuron-operator-namespace in it, and the operator notices them within a minute: "+
			"with install.sh, create the namespace and run install.sh again as for an upgrade, which makes the RoleBinding; "+
			"with Helm, create the namespace and run helm upgrade; "+
			"with the install manifest, run: kubectl create namespace %s && %s",
			namespace, reason, namespace, bind)
	}
	return fmt.Sprintf("The operator does not manage the installation in namespace %s, so it changed nothing there: %s. "+
		"Create the RoleBinding kubeneuron-operator-namespace there, and the operator notices it within a minute: "+
		"with install.sh, run it again as for an upgrade, which makes it; with Helm, run helm upgrade; with the install manifest, run: %s",
		namespace, permissionsMissing, bind)
}

// grantNotPermitted says which access the operator cannot give the
// controller of an installation in a namespace of grantNamespaces, what that
// leaves of cloud recovery and how to change it; the message is empty when
// it can give every access the installation needs.
func (r *KubeNeuronReconciler) grantNotPermitted(installation *kubeneuronv1alpha1.KubeNeuron) (metav1.ConditionStatus, string) {
	var status metav1.ConditionStatus
	var namespace, access, effect, role string
	switch {
	case awsCloud(installation):
		// Only add-first reads the autoscaler status; remove-first does not.
		status, namespace, role = metav1.ConditionUnknown, metav1.NamespaceSystem, "kubeneuron-operator-autoscaler-status"
		access, effect = "the cluster autoscaler's status", "add-first replacement on EKS is unavailable; remove-first works"
	case azureCloud(installation) != nil:
		status, namespace, role = metav1.ConditionFalse, nodeEventsNamespace, "kubeneuron-operator-node-events"
		access, effect = "node events", "KubeNeuron cannot tell whether AKS is repairing a node by itself, so it holds cloud recovery on every node"
	default:
		return "", ""
	}
	if _, unusable := r.UnusableGrantNamespaces[namespace]; !unusable {
		return "", ""
	}
	return status, fmt.Sprintf("The operator cannot give the controller access to %s in namespace %s: %s. Without that access, %s. "+
		"The operator's Role and RoleBinding %s there come with the install manifest and the Helm chart: with install.sh, run it again as for an upgrade; "+
		"with Helm, run helm upgrade; with the install manifest, apply it again. "+
		"The operator notices them within a minute. To check, run: kubectl auth can-i list roles -n %s --as=system:serviceaccount:%s",
		access, namespace, permissionsMissing, effect, role, namespace, r.operatorAccount())
}

// updateNamespaceNotPermitted marks an installation in a namespace the
// operator may not manage, and does nothing else: it creates, changes and
// deletes nothing, so a controller and agents that already run there keep
// running as they are. The namespaces it manages change only when it starts
// again, and a start reconciles every installation, so this is not
// requeued.
func (r *KubeNeuronReconciler) updateNamespaceNotPermitted(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, message string) error {
	before := installation.DeepCopy()
	installation.Status.ObservedGeneration = installation.Generation
	if !meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: namespaceNotPermitted,
		Message: message, ObservedGeneration: installation.Generation,
	}) && before.Status.ObservedGeneration == installation.Generation {
		return nil
	}
	r.event(installation, corev1.EventTypeWarning, namespaceNotPermitted, message)
	return r.Status().Patch(ctx, installation, client.MergeFrom(before))
}
