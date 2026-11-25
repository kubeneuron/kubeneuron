// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/store"
)

const (
	incidentRetentionFlag = "--store-audit-retention"
	eventRetentionFlag    = "--store-retention"
)

// storeRetentionArgs passes spec.workflowStore.retention to the controller.
// A window left out passes no flag, so the controller keeps its default and
// an installation that sets no window keeps the Deployment it had.
func storeRetentionArgs(spec kubeneuronv1alpha1.WorkflowStoreSpec) ([]string, error) {
	if spec.Retention == nil {
		return nil, nil
	}
	var args []string
	for _, window := range []struct{ field, flag, value string }{
		{"incidents", incidentRetentionFlag, spec.Retention.Incidents},
		{"events", eventRetentionFlag, spec.Retention.Events},
	} {
		if window.value == "" {
			continue
		}
		// The CRD admits the same values; a resource stored before it did,
		// or written past it, stops here instead of reaching the controller.
		d, err := time.ParseDuration(window.value)
		if err != nil {
			return nil, fmt.Errorf("spec.workflowStore.retention.%s: %w", window.field, err)
		}
		if d < store.MinRetention {
			return nil, fmt.Errorf("spec.workflowStore.retention.%s must be at least %s, got %q", window.field, store.InHours(store.MinRetention), window.value)
		}
		args = append(args, window.flag+"="+window.value)
	}
	return args, nil
}

// passedIncidentRetention is the incidents window a controller Deployment
// passes; empty when it passes none or there is no Deployment.
func passedIncidentRetention(deployment *appsv1.Deployment) string {
	if deployment == nil {
		return ""
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name != "controller" {
			continue
		}
		for _, arg := range container.Args {
			if value, ok := strings.CutPrefix(arg, incidentRetentionFlag+"="); ok {
				return value
			}
		}
	}
	return ""
}

// incidentRetentionChange says what a new incidents window does to the
// store: the controller deletes by it from its next retention pass.
func incidentRetentionChange(before, after string) string {
	const deletes = ": the controller deletes terminal incidents (RESOLVED, EXPIRED, SUPERSEDED) with their audit trail, approvals and actions once their last change is older than %s, from its next retention pass. Deletion cannot be undone. kubeneuronctl status shows the period that applies."
	switch {
	case after == "":
		return "spec.workflowStore.retention.incidents removed (was " + before + "): the controller keeps terminal incidents until the store is deleted. Incidents it already deleted are not restored."
	case before == "":
		return "spec.workflowStore.retention.incidents set to " + after + fmt.Sprintf(deletes, after)
	default:
		return "spec.workflowStore.retention.incidents changed from " + before + " to " + after + fmt.Sprintf(deletes, after)
	}
}

// storeRetentionCondition shows the retention the operator passes to the
// controller. The controller keeps records longer when it reads further back,
// such as an automatic policy's nodeCooldown; only it knows the policies, so
// the condition says what is configured and kubeneuronctl status what applies.
func storeRetentionCondition(installation *kubeneuronv1alpha1.KubeNeuron) metav1.Condition {
	incidents := "not set (kept until the store is deleted)"
	events := "not set (" + store.InHours(store.DefaultEventRetention) + ")"
	reason := "Defaults"
	if retention := installation.Spec.WorkflowStore.Retention; retention != nil {
		if retention.Incidents != "" {
			incidents, reason = retention.Incidents, "Configured"
		}
		if retention.Events != "" {
			events, reason = retention.Events, "Configured"
		}
	}
	return metav1.Condition{
		Type: "StoreRetention", Status: metav1.ConditionTrue, Reason: reason,
		Message: "configured: incidents " + incidents + ", events " + events +
			". The period that applies is never shorter than 24h or the longest nodeCooldown of an Automatic policy; kubeneuronctl status shows it.",
		ObservedGeneration: installation.Generation, LastTransitionTime: metav1.Now(),
	}
}
