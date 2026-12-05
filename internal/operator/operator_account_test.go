// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// The commands the operator prints bind or check the ServiceAccount its
// Deployment runs as; a Deployment that does not pass the name keeps the old
// one.
func TestOperatorAccountIsTheDeploymentsServiceAccount(t *testing.T) {
	for _, tc := range []struct {
		namespace, account, want string
	}{
		{namespace: "gpu-ops", account: "gpu-operator-sa", want: "gpu-ops:gpu-operator-sa"},
		{namespace: "gpu-ops", want: "gpu-ops:kubeneuron-operator"},
		{want: DefaultInstallationNamespaces + ":kubeneuron-operator"},
	} {
		r := &KubeNeuronReconciler{OperatorNamespace: tc.namespace, OperatorServiceAccount: tc.account}
		if got := r.operatorAccount(); got != tc.want {
			t.Errorf("operatorAccount() with namespace %q and account %q = %q, want %q", tc.namespace, tc.account, got, tc.want)
		}
	}
	r := &KubeNeuronReconciler{OperatorNamespace: "gpu-ops", OperatorServiceAccount: "gpu-operator-sa"}
	want := "kubectl -n training create rolebinding kubeneuron-operator-namespace --clusterrole=kubeneuron-operator-namespace --serviceaccount=gpu-ops:gpu-operator-sa"
	if got := r.bindCommand("kubeneuron-operator-namespace", "training"); got != want {
		t.Errorf("bindCommand = %q, want %q", got, want)
	}
}

// The install manifest passes the operator the name of its ServiceAccount;
// the chart's Deployment is held equal to it in CI.
func TestOperatorDeploymentPassesItsServiceAccount(t *testing.T) {
	operator := readManifest[appsv1.Deployment](t, "../../config/default/operator_deployment.yaml", "Deployment")
	for _, env := range operator.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "POD_SERVICE_ACCOUNT" {
			if env.ValueFrom == nil || env.ValueFrom.FieldRef == nil || env.ValueFrom.FieldRef.FieldPath != "spec.serviceAccountName" {
				t.Fatalf("POD_SERVICE_ACCOUNT = %+v, want the field spec.serviceAccountName", env)
			}
			return
		}
	}
	t.Fatal("the operator Deployment does not set POD_SERVICE_ACCOUNT")
}
