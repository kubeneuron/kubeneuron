// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/storeexit"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
)

// controllerPodSettled is how long a controller container must have run
// since its last restart before its Pod counts as healthy. It is longer than
// the kubelet's five-minute ceiling on the crash-loop back-off, so a
// container that keeps crashing is never seen as settled between attempts.
const controllerPodSettled = 10 * time.Minute

// controllerReplicasReady checks the controller Deployment's replicas at its
// current generation.
//
// On SQLite the single replica must be available. On PostgreSQL the pair
// runs active/standby and both Pods are Ready, the standby while it reaches
// PostgreSQL: the pair is ready when both Pods are Ready and every Pod is
// running, started and has not restarted after an error within
// controllerPodSettled. The readiness of a restarted container is not
// enough on its own, so the restart check stays.
func (r *KubeNeuronReconciler) controllerReplicasReady(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, deployment *appsv1.Deployment, now time.Time) (bool, string, error) {
	desiredReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		desiredReplicas = *deployment.Spec.Replicas
	}
	if desiredReplicas <= 0 {
		return false, "controller deployment has no desired replicas", nil
	}
	if installation.Spec.WorkflowStore.Type != "Postgres" {
		if deployment.Status.UpdatedReplicas != desiredReplicas ||
			deployment.Status.Replicas != desiredReplicas ||
			deployment.Status.AvailableReplicas < desiredReplicas ||
			deployment.Status.UnavailableReplicas != 0 {
			return false, "controller deployment is not fully available at its current generation" + r.controllerExit(ctx, deployment), nil
		}
		if deployment.Spec.Selector != nil && len(deployment.Spec.Selector.MatchLabels) > 0 {
			if pods, err := r.controllerPods(ctx, deployment); err == nil {
				if message := r.storeSchemaMessage(ctx, installation, pods); message != "" {
					return false, message, nil
				}
			}
		}
		return true, "", nil
	}
	if deployment.Status.UpdatedReplicas != desiredReplicas || deployment.Status.Replicas != desiredReplicas {
		return false, "the controller deployment is still replacing its pods", nil
	}
	if deployment.Status.ReadyReplicas < 1 {
		return false, "no controller pod is ready, so no replica is the leader yet", nil
	}
	if deployment.Spec.Selector == nil || len(deployment.Spec.Selector.MatchLabels) == 0 {
		return false, "controller deployment has no pod selector", nil
	}
	active, err := r.controllerPods(ctx, deployment)
	if err != nil {
		return false, "controller pods could not be listed", err
	}
	if int32(len(active)) != desiredReplicas {
		return false, fmt.Sprintf("the controller deployment has %d of %d pods", len(active), desiredReplicas), nil
	}
	for i := range active {
		if problem := controllerPodProblem(&active[i], now); problem != "" {
			return false, "controller pod " + active[i].Name + " " + problem, nil
		}
	}
	// The leader stays ready on a store that lost its schema and keeps the
	// standby out; its mark says why before the standby's readiness does.
	if message := r.storeSchemaMessage(ctx, installation, active); message != "" {
		return false, message, nil
	}
	if deployment.Status.ReadyReplicas < desiredReplicas {
		// Two causes look alike here. A controller image older than this
		// operator keeps its standby not ready and does not listen on the
		// api port the Service targets, so the API is refused. With a
		// current image, the standby is not ready while it cannot reach
		// PostgreSQL or the leader's pair port, and the leader still serves
		// the API. Which of the two, only the standby's log says.
		standby := "<pod>"
	pods:
		for i := range active {
			for _, condition := range active[i].Status.Conditions {
				if condition.Type == corev1.PodReady && condition.Status != corev1.ConditionTrue {
					standby = active[i].Name
					break pods
				}
			}
		}
		return false, fmt.Sprintf("only %d of %d controller pods is ready. If spec.controller.image is older than this operator, "+
			"the controller Service refuses API requests until you update spec.controller.image. Otherwise the standby pod %s cannot reach "+
			"PostgreSQL or the leader on port 9444, which a NetworkPolicy can block. Its log says which, run: kubectl -n %s logs %s",
			deployment.Status.ReadyReplicas, desiredReplicas, standby, deployment.Namespace, standby), nil
	}
	return true, "", nil
}

// controllerPods lists the Pods of the controller Deployment, by name.
func (r *KubeNeuronReconciler) controllerPods(ctx context.Context, deployment *appsv1.Deployment) ([]corev1.Pod, error) {
	return r.podsWithLabels(ctx, deployment.Namespace, deployment.Spec.Selector.MatchLabels)
}

// controllerExitText is what the Ready condition says of a termination
// message. It repeats only the sentences the controller writes itself. Any
// other message, as an older image wrote with the cause of a failed open in
// it, becomes a fixed sentence: kubectl describe pod still shows it.
func controllerExitText(message string) string {
	if storeexit.Recognised(message) {
		return message
	}
	return "it wrote a reason the operator does not repeat; kubectl describe pod and kubectl logs --previous show why"
}

// controllerExit says why the SQLite controller last stopped, from the
// termination message it writes when it cannot open its store, as for a
// migration refused for want of space. It says nothing while the controller
// runs, as during a migration after the cause was fixed, or when it wrote no
// message, as an older image does not.
func (r *KubeNeuronReconciler) controllerExit(ctx context.Context, deployment *appsv1.Deployment) string {
	if deployment.Spec.Selector == nil || len(deployment.Spec.Selector.MatchLabels) == 0 {
		return ""
	}
	pods, err := r.controllerPods(ctx, deployment)
	if err != nil {
		return ""
	}
	for _, pod := range pods {
		for _, container := range pod.Status.ContainerStatuses {
			exited := container.State.Terminated
			if exited == nil && container.State.Running == nil {
				exited = container.LastTerminationState.Terminated
			}
			// Only the controller's own container: a sidecar another
			// admission webhook adds may put its log in its message.
			if container.Name != "controller" || exited == nil || strings.TrimSpace(exited.Message) == "" {
				continue
			}
			return ". Controller pod " + pod.Name + " stopped: " + controllerExitText(strings.TrimSpace(exited.Message))
		}
	}
	return ""
}

// controllerPodProblem says what keeps a controller Pod from counting as
// healthy, or returns "" when nothing does.
func controllerPodProblem(pod *corev1.Pod, now time.Time) string {
	if pod.DeletionTimestamp != nil {
		return "is terminating"
	}
	if pod.Status.Phase != corev1.PodRunning {
		return "is " + string(pod.Status.Phase)
	}
	if len(pod.Status.ContainerStatuses) == 0 {
		return "reports no container status"
	}
	for _, container := range pod.Status.ContainerStatuses {
		if waiting := container.State.Waiting; waiting != nil {
			return fmt.Sprintf("is not running: container %s is waiting (%s)", container.Name, waiting.Reason)
		}
		if container.State.Running == nil {
			return "is not running: container " + container.Name + " has stopped"
		}
		if container.Started == nil || !*container.Started {
			return "is still starting"
		}
		// A replica that loses the Lease exits 0 and comes back as the
		// standby: that restart is the pair working, not a fault.
		if last := container.LastTerminationState.Terminated; last != nil && last.ExitCode != 0 {
			if since := now.Sub(last.FinishedAt.Time); since < controllerPodSettled {
				return fmt.Sprintf("restarted %s ago after its controller exited with status %d. The installation reports Ready after %s without another restart",
					shortDuration(since), last.ExitCode, shortDuration(controllerPodSettled))
			}
		}
	}
	return ""
}

// shortDuration writes d as whole minutes, or whole seconds under a minute:
// 3m, 45s.
func shortDuration(d time.Duration) string {
	if d >= time.Minute {
		return fmt.Sprintf("%dm", int(d.Round(time.Minute)/time.Minute))
	}
	return fmt.Sprintf("%ds", int(d.Round(time.Second)/time.Second))
}

// storeSchemaMessage is the Ready message for the mark the controller leader
// keeps on its Lease while the workflow database answers without the schema
// the controller opened, or "" when there is none. A mark written by a Pod
// that is not among pods is stale: a controller image older than the mark
// that replaced the Pod does not remove it. A Lease that cannot be read says
// nothing either, so a store that is fine or unreachable reads as before.
func (r *KubeNeuronReconciler) storeSchemaMessage(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, pods []corev1.Pod) string {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	// Unstructured: the Lease is renewed every few seconds and is not in the
	// operator's cache or scheme.
	lease := &unstructured.Unstructured{}
	lease.SetGroupVersionKind(coordinationv1.SchemeGroupVersion.WithKind("Lease"))
	if err := reader.Get(ctx, types.NamespacedName{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}, lease); err != nil {
		return ""
	}
	annotations := lease.GetAnnotations()
	message := storeschema.ReadyMessage(annotations[storeschema.Annotation])
	if message == "" {
		return ""
	}
	// A mark is the word of the Pod that wrote it while that Pod runs and,
	// where a leader holds the Lease, leads.
	writer := annotations[storeschema.PodAnnotation]
	holder, _, _ := unstructured.NestedString(lease.Object, "spec", "holderIdentity")
	if holder != "" && holder != writer {
		return ""
	}
	for i := range pods {
		if pods[i].Name == writer && pods[i].DeletionTimestamp == nil {
			return message
		}
	}
	return ""
}
