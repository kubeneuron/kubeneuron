// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// An upgrade applies the operator before the images, and a rollback returns
// to the previous images under this operator, so the probes it renders must
// suit the previous release's controller as well. Liveness and the startup
// probe ask a path that image answers on every replica, so that no standby
// is restarted, and readiness one it answers once it serves. A SQLite
// controller runs without -leader-elect, so it leads and is ready on /readyz
// as it was on /healthz. testdata/older-image-probes.txt lists the paths of
// the v1.0.0-rc.2 controller.
func TestRenderedProbesAreAnsweredByTheOlderImage(t *testing.T) {
	answers := map[string]string{}
	data, err := os.ReadFile("testdata/older-image-probes.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if path, when, ok := strings.Cut(strings.TrimSpace(line), " "); ok && !strings.HasPrefix(path, "#") {
			answers[path] = when
		}
	}

	postgres := testKubeNeuron()
	postgres.Spec.WorkflowStore = kubeneuronv1alpha1.WorkflowStoreSpec{
		Type:      "Postgres",
		SecretRef: &kubeneuronv1alpha1.SecretReference{Name: "fleet-postgres-dsn"},
	}
	withTLS := testKubeNeuron()
	withTLS.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	for name, installation := range map[string]*kubeneuronv1alpha1.KubeNeuron{
		"sqlite": testKubeNeuron(), "postgres": postgres, "public TLS": withTLS,
	} {
		t.Run(name, func(t *testing.T) {
			deployment, err := controllerDeployment(installation, &Snapshot{Digest: "d"})
			if err != nil {
				t.Fatal(err)
			}
			container := deployment.Spec.Template.Spec.Containers[0]
			for kind, probe := range map[string]*corev1.Probe{
				"startup": container.StartupProbe, "liveness": container.LivenessProbe, "readiness": container.ReadinessProbe,
			} {
				if probe == nil || probe.HTTPGet == nil {
					t.Fatalf("%s probe %#v, want an HTTP probe", kind, probe)
				}
				when, ok := answers[probe.HTTPGet.Path]
				if !ok {
					t.Fatalf("%s probe asks %s, which the older image does not serve", kind, probe.HTTPGet.Path)
				}
				if kind != "readiness" && when != "always" {
					t.Fatalf("%s probe asks %s, which a standby of the older image refuses", kind, probe.HTTPGet.Path)
				}
			}
			if installation.Spec.WorkflowStore.Type != "Postgres" {
				path, elected := container.ReadinessProbe.HTTPGet.Path, containsString(container.Args, "--leader-elect")
				if path != "/readyz" || elected {
					t.Fatalf("readiness on %s, leader election %v; want /readyz without it", path, elected)
				}
			}
		})
	}
}
