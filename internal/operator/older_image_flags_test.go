// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// An upgrade applies the operator before the images, so for a while the new
// operator renders workloads that still run the previous release's images.
// Go's flag package exits on a flag it does not define, so every flag the
// operator renders must be one the oldest image it can meet accepts. A new
// setting reaches the binary through its environment instead, which an
// older binary ignores. testdata/older-image-flags lists the flags of the
// v1.0.0-rc.2 binaries.
func TestRenderedFlagsAreAcceptedByTheOlderImages(t *testing.T) {
	controllerFlags := readFlagList(t, "controller.txt")
	agentFlags := readFlagList(t, "agent.txt")

	variants := map[string]func(*kubeneuronv1alpha1.KubeNeuron){
		"sqlite": func(*kubeneuronv1alpha1.KubeNeuron) {},
		"postgres with training reports": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
				Type:      "Postgres",
				SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
			}
			k.Spec.TrainingReports = true
		},
		"store retention": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.WorkflowStore.Retention = &kubeneuronv1alpha1.WorkflowStoreRetentionSpec{Incidents: "8760h", Events: "720h"}
		},
		"paused": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Safety.ExecutionMode = kubeneuronv1alpha1.ExecutionModePaused
		},
		"aws": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Cloud = &kubeneuronv1alpha1.CloudSpec{Provider: "aws", AWS: &kubeneuronv1alpha1.AWSCloudSpec{
				ClusterName: "training", Region: "us-east-1",
				InterruptionQueueURL: "https://sqs.us-east-1.amazonaws.com/123456789012/q",
			}}
		},
		"node-level actions with host tooling": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Safety.NodeLevelActions = true
			k.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{}
		},
		"host tooling with a DCGM endpoint": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Agent.HostTooling = &kubeneuronv1alpha1.HostToolingSpec{DCGMEndpoint: "nvidia-dcgm.gpu-operator.svc:5555"}
		},
		"adapters": func(k *kubeneuronv1alpha1.KubeNeuron) {
			k.Spec.Agent.Adapters = []kubeneuronv1alpha1.AgentAdapterSpec{
				{Vendor: "intel"},
				{Vendor: "amd", Options: map[string]string{"tool": "amd-smi"}},
			}
		},
	}
	for name, mutate := range variants {
		t.Run(name, func(t *testing.T) {
			installation := testKubeNeuron()
			mutate(installation)
			deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
			if err != nil {
				t.Fatal(err)
			}
			checkFlags(t, "controller", deployment.Spec.Template.Spec.Containers, installation.Spec.Controller.Image, controllerFlags)
			for _, ds := range agentDaemonSets(installation, &Snapshot{Digest: "d"}) {
				checkFlags(t, ds.Name, ds.Spec.Template.Spec.Containers, installation.Spec.Agent.Image, agentFlags)
			}
		})
	}
}

func checkFlags(t *testing.T, workload string, containers []corev1.Container, image string, accepted map[string]bool) {
	t.Helper()
	for _, c := range containers {
		if c.Image != image {
			continue
		}
		for _, arg := range c.Args {
			name, ok := strings.CutPrefix(arg, "-")
			if !ok {
				continue
			}
			name = strings.TrimPrefix(name, "-")
			name, _, _ = strings.Cut(name, "=")
			if !accepted[name] {
				t.Errorf("%s renders -%s, which the v1.0.0-rc.2 image does not define; pass it through the environment", workload, name)
			}
		}
	}
}

func readFlagList(t *testing.T, name string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "older-image-flags", name))
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			flags[line] = true
		}
	}
	if len(flags) == 0 {
		t.Fatalf("%s lists no flags", name)
	}
	return flags
}
