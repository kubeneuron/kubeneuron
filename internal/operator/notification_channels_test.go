// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// NotificationChannelsConfigured names the channels the controller sends to,
// says the operator does not see whether notifications arrive and where to
// see the losses; without a channel it says notifications go only to the log.
// Ready follows the runtime alone, with channels or without.
func TestNotificationChannelsConfiguredDoesNotHoldReady(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	secret := func(name string) *kubeneuronv1alpha1.SecretReference {
		return &kubeneuronv1alpha1.SecretReference{Name: name}
	}
	logOnly := "No notification channel is configured: notifications and approval requests go only to the controller log, where none is dropped."
	for name, tc := range map[string]struct {
		notifications *kubeneuronv1alpha1.NotificationsSpec
		status        metav1.ConditionStatus
		reason        string
		message       string
	}{
		"no notifications": {nil, metav1.ConditionFalse, "LogOnly", logOnly},
		"only the tokens": {&kubeneuronv1alpha1.NotificationsSpec{OperatorAPIToken: secret("api"), WebhookToken: secret("hook")},
			metav1.ConditionFalse, "LogOnly", logOnly},
		"slack": {&kubeneuronv1alpha1.NotificationsSpec{Slack: secret("slack")}, metav1.ConditionTrue, "Configured",
			"Notifications and approval requests go to slack. The operator does not see whether they arrive. To see the notifications the controller lost since it started, run: kubeneuronctl status"},
		"every channel": {&kubeneuronv1alpha1.NotificationsSpec{PagerDuty: secret("pd"), Webhook: secret("wh"), Slack: secret("slack")}, metav1.ConditionTrue, "Configured",
			"Notifications and approval requests go to slack, webhook, pagerduty. The operator does not see whether they arrive. To see the notifications the controller lost since it started, run: kubeneuronctl status"},
	} {
		for _, runtimeReady := range []bool{true, false} {
			root := testKubeNeuron()
			root.Spec.Notifications = tc.notifications
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(root).WithObjects(root).Build()
			r := &KubeNeuronReconciler{Client: c, Scheme: scheme}
			var installation kubeneuronv1alpha1.KubeNeuron
			if err := c.Get(ctx, client.ObjectKeyFromObject(root), &installation); err != nil {
				t.Fatal(err)
			}
			if err := r.updateStatus(ctx, &installation, &Snapshot{Digest: "d"}, nil, runtimeReady, ""); err != nil {
				t.Fatal(err)
			}
			channels := meta.FindStatusCondition(installation.Status.Conditions, "NotificationChannelsConfigured")
			if channels == nil || channels.Status != tc.status || channels.Reason != tc.reason || channels.Message != tc.message {
				t.Fatalf("%s: condition %+v, want %s/%s %q", name, channels, tc.status, tc.reason, tc.message)
			}
			want := metav1.ConditionFalse
			if runtimeReady {
				want = metav1.ConditionTrue
			}
			if ready := meta.FindStatusCondition(installation.Status.Conditions, "Ready"); ready == nil || ready.Status != want {
				t.Fatalf("%s, runtime ready %v: Ready %+v, want %s", name, runtimeReady, ready, want)
			}
		}
	}
}
