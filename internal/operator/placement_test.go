// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// podTemplates lists every Pod template of the workloads the reconcile made,
// by kind/name, whatever their kind.
func podTemplates(t *testing.T, api client.Client) map[string]corev1.PodSpec {
	t.Helper()
	ctx := context.Background()
	out := map[string]corev1.PodSpec{}
	var deployments appsv1.DeploymentList
	var daemonSets appsv1.DaemonSetList
	var statefulSets appsv1.StatefulSetList
	var replicaSets appsv1.ReplicaSetList
	var jobs batchv1.JobList
	var cronJobs batchv1.CronJobList
	var pods corev1.PodList
	for _, list := range []client.ObjectList{&deployments, &daemonSets, &statefulSets, &replicaSets, &jobs, &cronJobs, &pods} {
		// A kind the operator's scheme does not have, it cannot make.
		if err := api.List(ctx, list); err != nil && !runtime.IsNotRegisteredError(err) {
			t.Fatal(err)
		}
	}
	for _, o := range deployments.Items {
		out["Deployment/"+o.Name] = o.Spec.Template.Spec
	}
	for _, o := range daemonSets.Items {
		out["DaemonSet/"+o.Name] = o.Spec.Template.Spec
	}
	for _, o := range statefulSets.Items {
		out["StatefulSet/"+o.Name] = o.Spec.Template.Spec
	}
	for _, o := range replicaSets.Items {
		out["ReplicaSet/"+o.Name] = o.Spec.Template.Spec
	}
	for _, o := range jobs.Items {
		out["Job/"+o.Name] = o.Spec.Template.Spec
	}
	for _, o := range cronJobs.Items {
		out["CronJob/"+o.Name] = o.Spec.JobTemplate.Spec.Template.Spec
	}
	for _, o := range pods.Items {
		out["Pod/"+o.Name] = o.Spec
	}
	return out
}

// Every workload the operator makes stays off GPU nodes unless
// spec.controller.allowGPUNodes: the kubelet of a node reads the Secrets of
// the Pods on it, and the token of their ServiceAccount. Only the agent runs
// on GPU nodes, which is what it is for. The table is what the reconcile
// made, so a new workload without the rule fails here.
func TestOperatorWorkloadsStayOffGPUNodes(t *testing.T) {
	offGPU := controllerAffinity(testKubeNeuron())
	for _, allow := range []bool{false, true} {
		kn := operatorIssued(managedObservability(testKubeNeuron()))
		kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
		kn.Spec.Notifications.WebhookToken = &kubeneuronv1alpha1.SecretReference{Name: "webhook-token"}
		kn.Spec.Controller.AllowGPUNodes = allow
		api, reconciler := reconcileObservabilityFixture(t, kn)
		if _, err := reconciler.Reconcile(context.Background(), fleetRequest); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		templates := podTemplates(t, api)
		for _, want := range []string{"Deployment/fleet-controller", "Deployment/fleet-metrics-rules", "Deployment/fleet-grafana",
			"Deployment/fleet-otel-collector", "Deployment/fleet-metrics-store", "DaemonSet/fleet-agent"} {
			if _, ok := templates[want]; !ok {
				t.Fatalf("the reconcile made no %s; made %v", want, keys(templates))
			}
		}
		for name, spec := range templates {
			switch {
			case strings.HasPrefix(name, "DaemonSet/") && spec.ServiceAccountName == "fleet-agent":
				if reflect.DeepEqual(spec.Affinity, offGPU) {
					t.Errorf("%s is kept off GPU nodes", name)
				}
			case allow && spec.Affinity != nil:
				t.Errorf("allowGPUNodes: %s has affinity %+v", name, spec.Affinity)
			case !allow && !reflect.DeepEqual(spec.Affinity, offGPU):
				t.Errorf("%s may run on a GPU node: affinity %+v", name, spec.Affinity)
			}
		}
	}
}

func keys(m map[string]corev1.PodSpec) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A Pod kept off GPU nodes that no node fits, as the store Pod whose volume
// is bound to a GPU node after the upgrade, says what to do. It is not the
// installation's Ready: remediation does not depend on metrics.
func TestObservabilityConditionSaysWhenThePodIsKeptOffGPUNodes(t *testing.T) {
	ctx := context.Background()
	// The scheduler's two messages, as it writes them.
	const nodeAffinity = "0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector. preemption: 0/3 nodes are available: 3 Preemption is not helpful for scheduling."
	const volumeAffinity = "0/3 nodes are available: 1 node(s) had volume node affinity conflict, 2 node(s) didn't match Pod's node affinity/selector. preemption: 0/3 nodes are available: 3 Preemption is not helpful for scheduling."
	store := "the metrics store deployment is not available. The Pod cannot be scheduled: it runs only on nodes without a GPU label (nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer), and no such node fits. If its volume is bound to a GPU node or to a zone with only GPU nodes, set spec.controller.allowGPUNodes: true or move the volume"
	for _, tc := range []struct {
		name, deployment, what, scheduler, want string
	}{
		{"store with a volume bound elsewhere", "fleet-metrics-store", "metrics store", volumeAffinity, store},
		{"store without a node", "fleet-metrics-store", "metrics store", nodeAffinity, store},
		{"grafana", "fleet-grafana", "grafana", nodeAffinity,
			"the grafana deployment is not available. The Pod cannot be scheduled: it runs only on nodes without a GPU label (nvidia.com/gpu.present=true, nvidia.com/gpu=true, cloud.google.com/gke-accelerator, eks.amazonaws.com/instance-gpu-count, neuron.amazonaws.com/present=true or karpenter.azure.com/sku-gpu-manufacturer), and no such node fits. If every node of the cluster has a GPU, set spec.controller.allowGPUNodes: true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kn := managedObservability(testKubeNeuron())
			kn.Spec.Observability.Grafana = &kubeneuronv1alpha1.GrafanaSpec{Mode: kubeneuronv1alpha1.IntegrationModeManaged}
			api, reconciler := reconcileObservabilityFixture(t, kn)
			if _, err := reconciler.Reconcile(ctx, fleetRequest); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			var deployment appsv1.Deployment
			if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: tc.deployment}, &deployment); err != nil {
				t.Fatal(err)
			}
			pending := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: tc.deployment + "-0", Namespace: kn.Spec.Namespace, Labels: deployment.Spec.Selector.MatchLabels},
				Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
					Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
					Message: tc.scheduler,
				}}},
			}
			if err := api.Create(ctx, pending); err != nil {
				t.Fatal(err)
			}
			c, err := reconciler.deploymentCondition(ctx, kn, tc.deployment, tc.what)
			if err != nil {
				t.Fatal(err)
			}
			if c.Status != metav1.ConditionFalse || c.Reason != "Unschedulable" || c.Message != tc.want {
				t.Fatalf("condition = %s %s %q", c.Status, c.Reason, c.Message)
			}
			// CPU pressure has its own explanation.
			pending.Status.Conditions[0].Message = "0/3 nodes are available: 3 Insufficient cpu."
			if err := api.Status().Update(ctx, pending); err != nil {
				if err := api.Update(ctx, pending); err != nil {
					t.Fatal(err)
				}
			}
			if c, err := reconciler.deploymentCondition(ctx, kn, tc.deployment, tc.what); err != nil || c.Reason != "Unschedulable" || !strings.Contains(c.Message, "Free CPU on a node or lower the resource requests") {
				t.Fatalf("other reason: %+v %v", c, err)
			}
			deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}
			if err := api.Status().Update(ctx, &deployment); err != nil {
				t.Fatal(err)
			}
			for _, test := range []struct{ scheduler, detail string }{
				{"Insufficient cpu", " because no eligible node has enough free CPU. The previous Pod still runs. Free CPU on a node or lower the resource requests of this component in the KubeNeuron resource"},
				{"Insufficient memory", " because no eligible node has enough free memory. The previous Pod still runs. Free memory on a node or lower the resource requests of this component in the KubeNeuron resource"},
				{"untolerated taint", ". To see why: kubectl -n " + deployment.Namespace + " describe pods -l " + labels.FormatLabels(deployment.Spec.Selector.MatchLabels)},
			} {
				pending.Status.Conditions[0].Message = test.scheduler
				if err := api.Status().Update(ctx, pending); err != nil {
					t.Fatal(err)
				}
				c, err := reconciler.deploymentCondition(ctx, kn, tc.deployment, tc.what)
				want := "the " + tc.what + " deployment has not finished updating. The new Pod cannot be scheduled" + test.detail
				if err != nil || c.Reason != "Unschedulable" || c.Message != want {
					t.Fatalf("%s: got %+v, error %v, want %q", test.scheduler, c, err, want)
				}
			}
		})
	}
}

// The operator, as the chart and the install manifest deploy it, and the
// backup sample stay off GPU nodes by default, with the rule the operator
// gives its own workloads: the operator's token carries the operator's
// rights, and the backup Job refers to the operator API token.
func TestShippedManifestsStayOffGPUNodes(t *testing.T) {
	offGPU := controllerAffinity(testKubeNeuron())
	operator := readManifest[appsv1.Deployment](t, "../../config/default/operator_deployment.yaml", "Deployment")
	if got := operator.Spec.Template.Spec.Affinity; !reflect.DeepEqual(got, offGPU) {
		t.Errorf("install manifest: operator affinity %+v", got)
	}
	backup := readManifest[batchv1.CronJob](t, "../../deploy/kubernetes/backup/backup-cronjob.yaml", "CronJob")
	if got := backup.Spec.JobTemplate.Spec.Template.Spec.Affinity; !reflect.DeepEqual(got, offGPU) {
		t.Errorf("backup sample: affinity %+v", got)
	}
	data, err := os.ReadFile("../../deploy/helm/kubeneuron/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Affinity *corev1.Affinity `json:"affinity"`
	}
	if err := sigsyaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(values.Affinity, offGPU) {
		t.Errorf("chart values: affinity %+v", values.Affinity)
	}
}

func TestManagedDeploymentRollout(t *testing.T) {
	ctx := context.Background()
	kn := managedObservability(testKubeNeuron())
	api, r := reconcileObservabilityFixture(t, kn)
	if _, err := r.Reconcile(ctx, fleetRequest); err != nil {
		t.Fatal(err)
	}
	var dep appsv1.Deployment
	if err := api.Get(ctx, client.ObjectKey{Namespace: kn.Spec.Namespace, Name: storeName(kn)}, &dep); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                      string
		total, updated, available int32
		reason                    string
	}{
		{"old Pod available while new Pod starts", 2, 1, 1, "NotReady"},
		{"new Pod available while old Pod remains", 2, 1, 2, "NotReady"},
		{"all updated but unavailable", 1, 1, 0, "NotReady"},
		{"rollout complete", 1, 1, 1, "Available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: tc.total, UpdatedReplicas: tc.updated, AvailableReplicas: tc.available}
			if err := api.Status().Update(ctx, &dep); err != nil {
				t.Fatal(err)
			}
			c, err := r.deploymentCondition(ctx, kn, dep.Name, "metrics store")
			if err != nil || c.Reason != tc.reason {
				t.Fatalf("condition %v, error %v", c, err)
			}
			if tc.total > tc.updated && !strings.Contains(c.Message, "previous Pod still runs") {
				t.Fatal(c.Message)
			}
		})
	}
}
