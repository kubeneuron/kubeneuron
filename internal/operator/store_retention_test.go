// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// Each window reaches the controller as its flag, verbatim and for either
// store, and a window left out passes no flag at all.
func TestControllerDeploymentPassesStoreRetention(t *testing.T) {
	postgres := kubeneuronv1alpha1.WorkflowStoreSpec{
		Type:      "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
	}
	for _, tc := range []struct {
		name      string
		retention *kubeneuronv1alpha1.WorkflowStoreRetentionSpec
		want      []string
	}{
		{"no retention", nil, nil},
		{"an empty retention", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{}, nil},
		{"both windows", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "8760h", Events: "720h"},
			[]string{"--store-audit-retention=8760h", "--store-retention=720h"}},
		{"events only", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Events: "24h"},
			[]string{"--store-retention=24h"}},
		{"incidents only", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "2160h"},
			[]string{"--store-audit-retention=2160h"}},
	} {
		for _, storeSpec := range []kubeneuronv1alpha1.WorkflowStoreSpec{testKubeNeuron().Spec.WorkflowStore, postgres} {
			t.Run(tc.name+"/"+storeSpec.Type, func(t *testing.T) {
				installation := testKubeNeuron()
				installation.Spec.WorkflowStore = storeSpec
				installation.Spec.WorkflowStore.Retention = tc.retention
				if err := validateInstallation(installation); err != nil {
					t.Fatalf("validateInstallation() = %v", err)
				}
				deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
					if strings.HasPrefix(arg, "--store-retention") || strings.HasPrefix(arg, "--store-audit-retention") {
						got = append(got, arg)
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("retention args = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

// A window the CRD would refuse fails the configuration instead of reaching
// the controller: a resource stored before the CRD knew the field, or one the
// API server took without the rule.
func TestStoreRetentionUnder24hFailsTheConfiguration(t *testing.T) {
	for _, tc := range []struct {
		retention kubeneuronv1alpha1.WorkflowStoreRetentionSpec
		want      string
	}{
		{kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "23h"}, `spec.workflowStore.retention.incidents must be at least 24h, got "23h"`},
		{kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "0"}, `spec.workflowStore.retention.incidents must be at least 24h, got "0"`},
		{kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Events: "-48h"}, `spec.workflowStore.retention.events must be at least 24h, got "-48h"`},
		{kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Events: "90d"}, `spec.workflowStore.retention.events: time: unknown unit "d" in duration "90d"`},
	} {
		installation := testKubeNeuron()
		installation.Spec.WorkflowStore.Retention = &tc.retention
		if err := validateInstallation(installation); err == nil || err.Error() != tc.want {
			t.Errorf("validateInstallation(%+v) = %v, want %s", tc.retention, err, tc.want)
		}
		if _, err := controllerDeployment(installation, &Snapshot{Digest: "d"}); err == nil {
			t.Errorf("controllerDeployment(%+v) built a Deployment", tc.retention)
		}
	}
}

// The incidents window is announced on each change of what the Deployment
// passes: first set, changed and removed, as a Warning when it deletes
// incidents the window before kept, that is when first set or shorter. A pass
// that changes nothing, or changes only the events window, announces nothing;
// an invalid window leaves the Deployment and its window alone. The condition
// says what is configured.
func TestReconcileAnnouncesIncidentRetention(t *testing.T) {
	ctx := context.Background()
	scheme := newOperatorScheme(t)
	installation := testKubeNeuron()
	installation.Generation = 1
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installation.Spec.Namespace}}
	playbook, policy := reconcileConfiguration(installation)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&kubeneuronv1alpha1.KubeNeuron{},
			&kubeneuronv1alpha1.GPUPlaybook{},
			&kubeneuronv1alpha1.GPURemediationPolicy{},
			&appsv1.Deployment{},
			&appsv1.DaemonSet{},
		).
		WithObjects(installation, namespace, playbook, policy).
		Build()
	recorder := record.NewFakeRecorder(64)
	reconciler := &KubeNeuronReconciler{Client: fakeClient, Scheme: scheme, Recorder: recorder}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: installation.Name}}

	const (
		longer  = ". A longer period can apply (nodeCooldown of an Automatic policy, flapWindow or a playbook's cooldown)"
		run     = ". To see the period that applies, run: kubeneuronctl status"
		deletes = ": the controller deletes terminal incidents (RESOLVED, EXPIRED, SUPERSEDED) with their audit trail, approvals and actions once their last change is older than "
		pass    = ", from its next retention pass. Deletion cannot be undone" + run
	)
	for _, step := range []struct {
		name      string
		retention *kubeneuronv1alpha1.WorkflowStoreRetentionSpec
		event     string
		reason    string
		condition string
		passed    string
	}{
		{"install without a window", nil, "",
			"Defaults", "incidents not set (kept until the store is deleted), events not set (2160h)" + run, ""},
		{"first window", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "8760h"},
			"Warning IncidentRetentionChanged spec.workflowStore.retention.incidents set to 8760h" + deletes + "8760h" + pass,
			"Configured", "incidents 8760h, events not set (2160h)" + longer + run, "8760h"},
		{"the same window again", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "8760h"}, "",
			"Configured", "incidents 8760h, events not set (2160h)" + longer + run, "8760h"},
		{"a shorter window", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "720h"},
			"Warning IncidentRetentionChanged spec.workflowStore.retention.incidents changed from 8760h to 720h" + deletes + "720h" + pass,
			"Configured", "incidents 720h, events not set (2160h)" + longer + run, "720h"},
		{"a longer window", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "2160h"},
			"Normal IncidentRetentionChanged spec.workflowStore.retention.incidents changed from 720h to 2160h" + deletes + "2160h" + pass,
			"Configured", "incidents 2160h, events not set (2160h)" + longer + run, "2160h"},
		{"the events window only", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "2160h", Events: "720h"}, "",
			"Configured", "incidents 2160h, events 720h" + longer + run, "2160h"},
		{"an invalid window", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "1h", Events: "720h"}, "",
			"Configured", "incidents 2160h, events 720h" + longer + run, "2160h"},
		{"window removed", &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Events: "720h"},
			"Normal IncidentRetentionChanged spec.workflowStore.retention.incidents removed (was 2160h): the controller keeps terminal incidents until the store is deleted. Incidents it already deleted are not restored.",
			"Configured", "incidents not set (kept until the store is deleted), events 720h" + longer + run, ""},
	} {
		var current kubeneuronv1alpha1.KubeNeuron
		if err := fakeClient.Get(ctx, request.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		current.Spec.WorkflowStore.Retention = step.retention
		current.Generation++
		if err := fakeClient.Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
		if _, err := reconciler.Reconcile(ctx, request); err != nil {
			t.Fatalf("%s: Reconcile() = %v", step.name, err)
		}

		var announced []string
		for len(recorder.Events) > 0 {
			if event := <-recorder.Events; strings.Contains(event, "IncidentRetention") {
				announced = append(announced, event)
			}
		}
		if want := []string{step.event}; step.event == "" && len(announced) != 0 || step.event != "" && !slices.Equal(announced, want) {
			t.Fatalf("%s: events = %q, want %q", step.name, announced, step.event)
		}

		var deployment appsv1.Deployment
		if err := fakeClient.Get(ctx, client.ObjectKey{Name: "fleet-controller", Namespace: installation.Spec.Namespace}, &deployment); err != nil {
			t.Fatal(err)
		}
		if got := passedIncidentRetention(&deployment); got != step.passed {
			t.Fatalf("%s: Deployment passes incidents %q, want %q", step.name, got, step.passed)
		}

		if err := fakeClient.Get(ctx, request.NamespacedName, &current); err != nil {
			t.Fatal(err)
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, "StoreRetention")
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != step.reason || condition.Message != step.condition {
			t.Fatalf("%s: StoreRetention = %+v, want %s: %s", step.name, condition, step.reason, step.condition)
		}
		valid := meta.FindStatusCondition(current.Status.Conditions, "ConfigurationValid")
		if invalid := step.name == "an invalid window"; valid == nil || (valid.Status == metav1.ConditionFalse) != invalid {
			t.Fatalf("%s: ConfigurationValid = %+v", step.name, valid)
		}
	}
}
