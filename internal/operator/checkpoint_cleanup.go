// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

// When spec.safety.checkpointCoordination is switched off, requests and
// standing notices of open incidents can still be on Pods, and only the right
// that the switch takes away can remove the ones and withdraw the others. A
// request stays until its deadline, or until its incident is closed or with a
// person, so that a workload that is saving keeps its time. So the binding to
// the checkpoint role stays until the controller reports that nothing is left,
// or until a time limit.
//
// The condition CheckpointCleanupPending is the record of that: while it is
// InProgress the binding stays, and its transition time is the start of the
// limit. It is not in the inventory summary, over which the two sides talk,
// because the controller may write that object and must not be able to extend
// a right of its own. No failure to reach the controller or to read its report
// moves the limit either.
const (
	// checkpointClusterRole is the suffix of the role that may patch pods.
	checkpointClusterRole = "checkpoint"

	checkpointCleanupCondition = "CheckpointCleanupPending"
	// checkpointCleanupInProgress is the reason while the controller still
	// has the right to patch Pods.
	checkpointCleanupInProgress = "InProgress"
	// checkpointCleanupNotReported is the reason once the right is gone
	// without a report.
	checkpointCleanupNotReported = "NotReported"

	// checkpointCleanupLimit is the longest the right outlives the switch: the
	// longest a request can give its workload, and what a running controller
	// needs besides, the time the kubelet takes to update a mounted ConfigMap,
	// which can be more than a minute, and one pass.
	checkpointCleanupLimit = checkpoint.MaxWaitCeiling + 10*time.Minute
	// checkpointCleanupCheck is the time between two looks at the limit.
	checkpointCleanupCheck = 30 * time.Second
)

// checkpointCoordinationEnabled says whether the installation's controller
// may ask workloads to checkpoint.
func checkpointCoordinationEnabled(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	policy := installation.Spec.Safety.CheckpointCoordination
	return policy != nil && policy.Enabled
}

// checkpointCleanupRunning says whether the controller keeps the checkpoint
// role although coordination is off.
func checkpointCleanupRunning(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	condition := meta.FindStatusCondition(installation.Status.Conditions, checkpointCleanupCondition)
	return condition != nil && condition.Reason == checkpointCleanupInProgress && !checkpointCoordinationEnabled(installation)
}

// checkpointCleanupToken names one switch-off to the controller, so that its
// report on an earlier one is not taken for this one. It is empty when there
// is nothing to clean up.
func checkpointCleanupToken(installation *kubeneuronv1alpha1.KubeNeuron) string {
	condition := meta.FindStatusCondition(installation.Status.Conditions, checkpointCleanupCondition)
	if condition == nil || checkpointCoordinationEnabled(installation) {
		return ""
	}
	// Two switch-offs can fall into one second, but not into one generation.
	return fmt.Sprintf("%d/%s", condition.ObservedGeneration, condition.LastTransitionTime.UTC().Format(time.RFC3339))
}

// setCheckpointCleanupRequest tells the controller, on its inventory summary,
// whether to remove the requests and withdraw the notices.
func setCheckpointCleanupRequest(installation *kubeneuronv1alpha1.KubeNeuron, summary *corev1.ConfigMap) {
	token := checkpointCleanupToken(installation)
	if token == "" {
		delete(summary.Annotations, inventory.CheckpointCleanupRequested)
		return
	}
	if summary.Annotations == nil {
		summary.Annotations = map[string]string{}
	}
	summary.Annotations[inventory.CheckpointCleanupRequested] = token
}

// startCheckpointCleanup starts a clean-up when coordination was switched off,
// and forgets one when it is on. It runs before the configuration with the
// switch is published, so that the limit runs whatever step fails after that,
// and before the summary and the controller's bindings are reconciled, which
// both follow the condition.
func (r *KubeNeuronReconciler) startCheckpointCleanup(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, now time.Time) error {
	if checkpointCoordinationEnabled(installation) {
		return r.clearCheckpointCleanup(ctx, installation)
	}
	if meta.FindStatusCondition(installation.Status.Conditions, checkpointCleanupCondition) != nil {
		return nil
	}
	// The cache comes first, so that an installation that does not use the
	// feature costs the API server no read in each pass.
	bound, err := r.checkpointRoleBound(ctx, r.Client, installation)
	if err != nil || !bound {
		return err
	}
	// It can still show the binding as it was before the end of a clean-up
	// took its subject, also in the same pass.
	if bound, err = r.checkpointRoleBound(ctx, r.reader(), installation); err != nil || !bound {
		return err
	}
	// Nor need it show yet that an earlier pass started this clean-up.
	var stored kubeneuronv1alpha1.KubeNeuron
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(installation), &stored); err != nil {
		return fmt.Errorf("read KubeNeuron %s: %w", installation.Name, err)
	}
	if running := meta.FindStatusCondition(stored.Status.Conditions, checkpointCleanupCondition); running != nil {
		installation.Status.Conditions = append(installation.Status.Conditions, *running)
		return nil
	}
	start := metav1.NewTime(now)
	return r.setCheckpointCleanup(ctx, installation, metav1.Condition{
		Reason: checkpointCleanupInProgress, Message: checkpointCleanupRunningMessage(start.Time), LastTransitionTime: start,
	})
}

// checkpointCleanupStands says whether the clean-up that installation shows is
// still the stored one. A cache can show one that is over, with its report,
// after the feature was switched on again.
func (r *KubeNeuronReconciler) checkpointCleanupStands(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (bool, error) {
	var stored kubeneuronv1alpha1.KubeNeuron
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(installation), &stored)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read KubeNeuron %s: %w", installation.Name, err)
	}
	return stored.UID == installation.UID && checkpointCleanupToken(&stored) == checkpointCleanupToken(installation), nil
}

// continueCheckpointCleanup ends a clean-up that is reported done, and takes
// the right away at the limit. It runs first in every pass, so that the limit
// holds for an installation whose configuration cannot be published too. At the
// limit a failed read counts as no report: it is returned, but only after the
// right is gone.
func (r *KubeNeuronReconciler) continueCheckpointCleanup(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, now time.Time) error {
	current := meta.FindStatusCondition(installation.Status.Conditions, checkpointCleanupCondition)
	if current == nil || checkpointCoordinationEnabled(installation) {
		return nil
	}
	var summary corev1.ConfigMap
	key := client.ObjectKey{Namespace: installation.Spec.Namespace, Name: installation.Name + inventory.Suffix}
	readErr := client.IgnoreNotFound(r.Get(ctx, key, &summary))
	if readErr != nil {
		readErr = fmt.Errorf("read ConfigMap %s: %w", key.Name, readErr)
	}
	done := metav1.IsControlledBy(&summary, installation) &&
		summary.Data[inventory.CheckpointCleanupDone] == checkpointCleanupToken(installation)
	start := current.LastTransitionTime
	expired := !now.Before(start.Add(checkpointCleanupLimit))
	if !done && !expired {
		return readErr
	}
	stands, err := r.checkpointCleanupStands(ctx, installation)
	if err != nil && !expired {
		return err
	}
	if err == nil && !stands {
		return nil
	}
	readErr = errors.Join(readErr, err)
	// The right goes before the condition that says it did.
	if err := r.unbindCheckpointRole(ctx, installation); err != nil {
		return errors.Join(err, readErr)
	}
	if done {
		return errors.Join(r.clearCheckpointCleanup(ctx, installation), readErr)
	}
	return errors.Join(r.setCheckpointCleanup(ctx, installation, metav1.Condition{
		Reason: checkpointCleanupNotReported, Message: checkpointCleanupNotReportedMessage(start.Time), LastTransitionTime: start,
	}), readErr)
}

func (r *KubeNeuronReconciler) setCheckpointCleanup(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted metav1.Condition) error {
	wanted.Type, wanted.Status, wanted.ObservedGeneration = checkpointCleanupCondition, metav1.ConditionTrue, installation.Generation
	before := installation.DeepCopy()
	current := meta.FindStatusCondition(before.Status.Conditions, checkpointCleanupCondition)
	// The status stays True, so the transition time stays the start; the
	// generation stays the one that the switch-off was seen in.
	if current != nil {
		wanted.ObservedGeneration = current.ObservedGeneration
	}
	if !meta.SetStatusCondition(&installation.Status.Conditions, wanted) {
		return nil
	}
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		installation.Status = before.Status
		return fmt.Errorf("set condition %s: %w", checkpointCleanupCondition, err)
	}
	if wanted.Reason == checkpointCleanupNotReported && current.Reason != wanted.Reason {
		r.event(installation, corev1.EventTypeWarning, checkpointCleanupCondition, checkpointCleanupNotReportedEvent(wanted.LastTransitionTime.Time))
	}
	return nil
}

func (r *KubeNeuronReconciler) clearCheckpointCleanup(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) error {
	before := installation.DeepCopy()
	if !meta.RemoveStatusCondition(&installation.Status.Conditions, checkpointCleanupCondition) {
		return nil
	}
	if err := r.Status().Patch(ctx, installation, client.MergeFrom(before)); err != nil {
		installation.Status = before.Status
		return fmt.Errorf("clear condition %s: %w", checkpointCleanupCondition, err)
	}
	return nil
}

// checkpointRoleBound says whether the installation's controller has the
// checkpoint role, as reader sees it.
func (*KubeNeuronReconciler) checkpointRoleBound(ctx context.Context, reader client.Reader, installation *kubeneuronv1alpha1.KubeNeuron) (bool, error) {
	name := installation.Name + "-controller-" + checkpointClusterRole
	var binding rbacv1.ClusterRoleBinding
	err := reader.Get(ctx, client.ObjectKey{Name: name}, &binding)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read controller ClusterRoleBinding %s: %w", name, err)
	}
	return len(binding.Subjects) > 0 && metav1.IsControlledBy(&binding, installation), nil
}

func (r *KubeNeuronReconciler) unbindCheckpointRole(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) error {
	bound, err := r.checkpointRoleBound(ctx, r.Client, installation)
	if err != nil || !bound {
		return err
	}
	for _, role := range controllerClusterRoles {
		if role.suffix != checkpointClusterRole {
			continue
		}
		binding := controllerClusterRoleBinding(installation, role, false)
		if err := r.ensureClusterRoleBinding(ctx, installation, binding); err != nil {
			return fmt.Errorf("reconcile controller ClusterRoleBinding %s: %w", binding.Name, err)
		}
	}
	return nil
}

func checkpointCleanupRunningMessage(start time.Time) string {
	return fmt.Sprintf("Checkpoint coordination is off. The controller withdraws the advisory notices of this installation, and removes each checkpoint request after its deadline, or earlier if its incident is closed or needs a person. "+
		"It keeps the right to patch Pods until it reports that both are done. Without a report the operator takes the right away once it is %s.",
		start.Add(checkpointCleanupLimit).UTC().Format(time.RFC3339))
}

// checkpointStampTemplate prints the Pods that carry a request or a notice,
// the incident each names and, for a notice, its time and that of a withdrawal,
// which can be of an earlier round.
const checkpointStampTemplate = `{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-incident)]}` +
	`{.metadata.namespace} {.metadata.name} request {.metadata.annotations.kubeneuron\.io/checkpoint-incident}{"\n"}{end}` +
	`{range .items[?(@.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident)]}` +
	`{.metadata.namespace} {.metadata.name} notice {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-incident}` +
	` {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-at} {.metadata.annotations.kubeneuron\.io/checkpoint-advisory-withdrawn-at}{"\n"}{end}`

func checkpointCleanupOverdue(start time.Time) string {
	return fmt.Sprintf("Checkpoint coordination is off, and the controller no longer has the right to patch Pods. "+
		"By %s the operator had read no report that every checkpoint request is removed and every advisory notice withdrawn, so Pods can still carry one. ",
		start.Add(checkpointCleanupLimit).UTC().Format(time.RFC3339))
}

func checkpointCleanupNotReportedMessage(start time.Time) string {
	return checkpointCleanupOverdue(start) + fmt.Sprintf("This lists them, with the incident that each names: kubectl get pods -A -o jsonpath='%s'. "+
		"A notice line ends with the time of the notice and, when the Pod has one, the time of a withdrawal; the notice is withdrawn when the withdrawal is not before the time of the notice. "+
		"This removes the request and the notice from a Pod: kubectl annotate pod -n <namespace> <pod> %s-. "+
		"A Pod can carry a request and a notice of two incidents, and one of them can belong to another KubeNeuron installation that still needs it. Before you run the command, read the Pod's annotations kubeneuron.io/checkpoint-incident and kubeneuron.io/checkpoint-advisory-incident as they are then, and check every incident they name with every KubeNeuron installation in the cluster: kubeneuronctl incidents show <incident>. Run it only if none of them has any of these incidents. If you cannot identify a record or cannot make every check, leave both. "+
		"This condition goes once the controller reports that nothing of this installation is left to do.",
		checkpointStampTemplate, strings.Join(slices.Concat(checkpoint.RequestAnnotations, checkpoint.AdvisoryAnnotations), "- "))
}

// checkpointCleanupNotReportedEvent leaves the commands to the condition: an
// Event has no room for them.
func checkpointCleanupNotReportedEvent(start time.Time) string {
	return checkpointCleanupOverdue(start) + fmt.Sprintf("The message of condition %s has the commands that list these Pods and remove both.",
		checkpointCleanupCondition)
}
