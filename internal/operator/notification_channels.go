// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// notificationChannelsCondition names the notification channels the operator
// passes to the controller. The operator does not read the controller, so it
// cannot say whether a notification arrived or was lost: kubeneuronctl status
// says what the controller lost since it started. Ready does not depend on it.
func notificationChannelsCondition(installation *kubeneuronv1alpha1.KubeNeuron) metav1.Condition {
	var channels []string
	if slackRef(installation) != nil {
		channels = append(channels, "slack")
	}
	if notifyWebhookRef(installation) != nil {
		channels = append(channels, "webhook")
	}
	if pagerdutyRef(installation) != nil {
		channels = append(channels, "pagerduty")
	}
	condition := metav1.Condition{
		Type: "NotificationChannelsConfigured", Status: metav1.ConditionTrue, Reason: "Configured",
		Message: "Notifications and approval requests go to " + strings.Join(channels, ", ") + ". " +
			"The operator does not see whether they arrive. " +
			"To see the notifications the controller lost since it started, run: kubeneuronctl status",
		ObservedGeneration: installation.Generation, LastTransitionTime: metav1.Now(),
	}
	if len(channels) == 0 {
		condition.Status, condition.Reason = metav1.ConditionFalse, "LogOnly"
		condition.Message = "No notification channel is configured: notifications and approval requests go only to the controller log, where none is dropped."
	}
	return condition
}
