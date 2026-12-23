// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// legacyControllerRoleCondition reports the cluster role and binding
// <name>-controller of an earlier operator.
const legacyControllerRoleCondition = "LegacyControllerRole"

// ensureControllerAccess gives an installation's controller its Role in its
// own namespace and binds it to the base cluster role and to the role of each
// feature the installation enables. A binding to a role the installation no
// longer needs loses its subject; nothing is made for a role it never needed.
// The binding to the checkpoint role is left as it is while the controller
// uses it to clean up (see checkpoint_cleanup.go).
// It returns the roles the installation needs that do not exist, as when the
// install manifest was applied only in part: RBAC lets the operator bind a
// role that does not exist, and the binding gives the controller nothing.
func (r *KubeNeuronReconciler) ensureControllerAccess(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) ([]string, error) {
	role := metav1.ObjectMeta{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}
	if err := r.ensureControllerRoleAccess(ctx, installation, role, "controller", controllerRoleRules(installation)); err != nil {
		return nil, fmt.Errorf("reconcile controller Role: %w", err)
	}
	var missing []string
	for _, clusterRole := range controllerClusterRoles {
		if clusterRole.suffix == checkpointClusterRole && checkpointCleanupRunning(installation) {
			continue
		}
		needed := clusterRole.needed(installation)
		binding := controllerClusterRoleBinding(installation, clusterRole, needed)
		if !needed {
			err := r.Get(ctx, client.ObjectKey{Name: binding.Name}, &rbacv1.ClusterRoleBinding{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read controller ClusterRoleBinding %s: %w", binding.Name, err)
			}
		}
		if err := r.ensureClusterRoleBinding(ctx, installation, binding); err != nil {
			return nil, fmt.Errorf("reconcile controller ClusterRoleBinding %s: %w", binding.Name, err)
		}
		if !needed {
			continue
		}
		err := r.Get(ctx, client.ObjectKey{Name: clusterRole.name()}, &rbacv1.ClusterRole{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, clusterRole.name())
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read controller ClusterRole %s: %w", clusterRole.name(), err)
		}
	}
	return missing, nil
}

// missingControllerClusterRolesMessage is the Ready message of an
// installation whose controller is bound to the cluster roles names, which do
// not exist.
func missingControllerClusterRolesMessage(names []string) string {
	if len(names) == 1 {
		return fmt.Sprintf("The ClusterRole %s, to which the operator binds the controller, does not exist, so the binding gives the controller nothing. "+
			"It comes with the install manifest and the Helm chart: with install.sh, run it again as for an upgrade; with Helm, run helm upgrade; "+
			"with the install manifest, apply it again.", names[0])
	}
	return fmt.Sprintf("The ClusterRoles %s and %s, to which the operator binds the controller, do not exist, so the bindings give the controller nothing. "+
		"They come with the install manifest and the Helm chart: with install.sh, run it again as for an upgrade; with Helm, run helm upgrade; "+
		"with the install manifest, apply it again.", strings.Join(names[:len(names)-1], ", "), names[len(names)-1])
}

// setLegacyControllerRole sets LegacyControllerRole while the cluster role
// binding <name>-controller that an earlier operator made for the
// installation exists, with an Event when it first does, and removes it
// otherwise. That binding still gives the controller the cluster role
// <name>-controller, with the rules of that release, and this operator may
// neither change nor delete either. The condition names the command that
// deletes both, so it is set only once this reconcile has bound the
// controller to the cluster roles of this release and each one the
// installation needs exists, with bound true. Ready does not depend on it.
func (r *KubeNeuronReconciler) setLegacyControllerRole(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, bound bool) error {
	name := installation.Name + "-controller"
	legacy := false
	if bound {
		var binding rbacv1.ClusterRoleBinding
		err := r.Get(ctx, client.ObjectKey{Name: name}, &binding)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("read ClusterRoleBinding %s: %w", name, err)
		}
		legacy = err == nil && metav1.IsControlledBy(&binding, installation)
	}
	current := meta.FindStatusCondition(installation.Status.Conditions, legacyControllerRoleCondition)
	before := installation.DeepCopy()
	if !legacy {
		if current == nil {
			return nil
		}
		meta.RemoveStatusCondition(&installation.Status.Conditions, legacyControllerRoleCondition)
		if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
			return fmt.Errorf("clear condition %s: %w", legacyControllerRoleCondition, err)
		}
		return nil
	}
	message := legacyControllerRoleMessage(installation)
	if current != nil && current.Message == message && current.ObservedGeneration == installation.Generation {
		return nil
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               legacyControllerRoleCondition,
		Status:             metav1.ConditionTrue,
		Reason:             "EarlierReleaseBinding",
		Message:            message,
		ObservedGeneration: installation.Generation,
	})
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("set condition %s: %w", legacyControllerRoleCondition, err)
	}
	if current == nil {
		r.event(installation, corev1.EventTypeWarning, legacyControllerRoleCondition, message)
	}
	return nil
}

// legacyControllerRoleMessage names the flags with which install.sh deletes
// the two objects: it deletes only those of the installation it runs for.
func legacyControllerRoleMessage(installation *kubeneuronv1alpha1.KubeNeuron) string {
	return fmt.Sprintf("The ClusterRoleBinding %[1]s, which an earlier release of the operator made, still gives the controller "+
		"the ClusterRole %[1]s and the rights of that release. This operator binds the controller to the ClusterRoles that come "+
		"with the install manifest and the Helm chart, and does not change or delete these two. install.sh deletes them when you "+
		"run it for this installation (--name %[2]s --namespace %[3]s); otherwise run: "+
		"kubectl delete clusterrolebinding,clusterrole %[1]s --ignore-not-found",
		installation.Name+"-controller", installation.Name, installation.Spec.Namespace)
}
