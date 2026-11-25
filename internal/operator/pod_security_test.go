// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"cmp"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	sigsyaml "sigs.k8s.io/yaml"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// restrictedViolations lists the controls of the Pod Security "restricted"
// profile that a Pod breaks. The profile also constrains SELinux, AppArmor,
// Windows options, sysctls and procMount; nothing here renders them, so they
// are reported whenever they are set.
func restrictedViolations(spec *corev1.PodSpec) []string {
	var out []string
	report := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if spec.HostNetwork {
		report("hostNetwork")
	}
	if spec.HostPID {
		report("hostPID")
	}
	if spec.HostIPC {
		report("hostIPC")
	}
	pod := spec.SecurityContext
	if pod == nil {
		pod = &corev1.PodSecurityContext{}
	}
	if pod.SELinuxOptions != nil || pod.AppArmorProfile != nil || pod.WindowsOptions != nil || len(pod.Sysctls) != 0 {
		report("pod securityContext sets a field this check does not evaluate")
	}
	if !ptr.Deref(pod.RunAsNonRoot, true) {
		report("pod runAsNonRoot is false")
	}
	if ptr.Deref(pod.RunAsUser, -1) == 0 {
		report("pod runs as UID 0")
	}
	if pod.SeccompProfile != nil && !seccompConfined(pod.SeccompProfile) {
		report("pod seccomp profile is not RuntimeDefault or Localhost")
	}
	for _, volume := range spec.Volumes {
		if volume.HostPath != nil {
			report("volume %s is hostPath", volume.Name)
		} else if !restrictedVolume(volume.VolumeSource) {
			report("volume %s has a type restricted does not allow", volume.Name)
		}
	}
	if len(spec.EphemeralContainers) != 0 {
		report("ephemeral containers are not evaluated")
	}
	for _, container := range slices.Concat(spec.InitContainers, spec.Containers) {
		security := container.SecurityContext
		if security == nil {
			security = &corev1.SecurityContext{}
		}
		at := "container " + container.Name
		if ptr.Deref(security.Privileged, false) {
			report("%s: privileged", at)
		}
		if ptr.Deref(security.AllowPrivilegeEscalation, true) {
			report("%s: allowPrivilegeEscalation is not false", at)
		}
		if security.Capabilities == nil || !slices.Contains(security.Capabilities.Drop, "ALL") {
			report("%s: capabilities do not drop ALL", at)
		}
		if security.Capabilities != nil {
			for _, added := range security.Capabilities.Add {
				if added != "NET_BIND_SERVICE" {
					report("%s: adds %s", at, added)
				}
			}
		}
		if !ptr.Deref(cmp.Or(security.RunAsNonRoot, pod.RunAsNonRoot), false) {
			report("%s: runAsNonRoot is not true", at)
		}
		if ptr.Deref(security.RunAsUser, -1) == 0 {
			report("%s: runs as UID 0", at)
		}
		if !seccompConfined(cmp.Or(security.SeccompProfile, pod.SeccompProfile)) {
			report("%s: seccomp profile is not RuntimeDefault or Localhost", at)
		}
		for _, port := range container.Ports {
			if port.HostPort != 0 {
				report("%s: hostPort %d", at, port.HostPort)
			}
		}
		if security.SELinuxOptions != nil || security.AppArmorProfile != nil || security.WindowsOptions != nil || security.ProcMount != nil {
			report("%s: securityContext sets a field this check does not evaluate", at)
		}
	}
	return out
}

// seccompConfined reports whether the profile is one restricted allows.
func seccompConfined(profile *corev1.SeccompProfile) bool {
	return profile != nil && (profile.Type == corev1.SeccompProfileTypeRuntimeDefault || profile.Type == corev1.SeccompProfileTypeLocalhost)
}

// restrictedVolume reports whether a volume has one of the types the
// restricted profile allows: it sets no other source.
func restrictedVolume(source corev1.VolumeSource) bool {
	allowed := corev1.VolumeSource{
		ConfigMap: source.ConfigMap, CSI: source.CSI, DownwardAPI: source.DownwardAPI, EmptyDir: source.EmptyDir,
		Ephemeral: source.Ephemeral, PersistentVolumeClaim: source.PersistentVolumeClaim, Projected: source.Projected, Secret: source.Secret,
	}
	return reflect.DeepEqual(source, allowed)
}

// writableRoots lists the containers that can write their root filesystem.
// The restricted profile allows it; our own Pods write only to volumes.
func writableRoots(spec *corev1.PodSpec) []string {
	var out []string
	for _, container := range slices.Concat(spec.InitContainers, spec.Containers) {
		if container.SecurityContext == nil || !ptr.Deref(container.SecurityContext.ReadOnlyRootFilesystem, false) {
			out = append(out, "container "+container.Name+": root filesystem is writable")
		}
	}
	return out
}

// readManifest decodes the one object of the given kind in a manifest file.
func readManifest[T any](t *testing.T, path, kind string) *T {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var found []*T
	for _, doc := range splitYAMLDocuments(string(data)) {
		var meta metav1.TypeMeta
		if err := sigsyaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if meta.Kind != kind {
			continue
		}
		object := new(T)
		if err := sigsyaml.UnmarshalStrict([]byte(doc), object); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		found = append(found, object)
	}
	if len(found) != 1 {
		t.Fatalf("%s: %d objects of kind %s, want 1", path, len(found), kind)
	}
	return found[0]
}

// The observability Pods the operator renders and the operator's own Pod
// pass the restricted profile with a read-only root filesystem. The chart's
// Pods are compared with the operator manifest in CI, where Helm renders them.
func TestPodsPassRestrictedWithReadOnlyRoot(t *testing.T) {
	kn := managedObservability(testKubeNeuron())
	kn.Spec.TLS.PublicServerSecretRef = &kubeneuronv1alpha1.SecretReference{Name: "fleet-public-tls"}
	ephemeral := managedObservability(testKubeNeuron())
	ephemeral.Spec.Observability.Store.Managed = &kubeneuronv1alpha1.ManagedStoreSpec{Storage: kubeneuronv1alpha1.StoreStorageSpec{Ephemeral: true}}
	operator := readManifest[appsv1.Deployment](t, "../../config/default/operator_deployment.yaml", "Deployment")
	pods := map[string]*corev1.PodSpec{
		"collector":           &collectorDeployment(kn, DefaultCollectorImage, "d").Spec.Template.Spec,
		"store":               &storeDeployment(kn, DefaultMetricsStoreImage).Spec.Template.Spec,
		"store (ephemeral)":   &storeDeployment(ephemeral, DefaultMetricsStoreImage).Spec.Template.Spec,
		"rules":               &rulesDeployment(kn, DefaultMetricsRulesImage, "d", false).Spec.Template.Spec,
		"rules (notifier CA)": &rulesDeployment(kn, DefaultMetricsRulesImage, "d", true).Spec.Template.Spec,
		"grafana":             &grafanaDeployment(kn, DefaultGrafanaImage, "d").Spec.Template.Spec,
		"operator":            &operator.Spec.Template.Spec,
	}
	for name, spec := range pods {
		if got := slices.Concat(restrictedViolations(spec), writableRoots(spec)); len(got) != 0 {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// The backup templates run in the installation's namespace, so they pass
// the restricted profile too.
func TestBackupTemplatesPassRestricted(t *testing.T) {
	backup := readManifest[batchv1.CronJob](t, "../../deploy/kubernetes/backup/backup-cronjob.yaml", "CronJob")
	helper := readManifest[corev1.Pod](t, "../../deploy/kubernetes/backup/restore-helper.yaml", "Pod")
	for name, spec := range map[string]*corev1.PodSpec{
		"backup CronJob": &backup.Spec.JobTemplate.Spec.Template.Spec,
		"restore helper": &helper.Spec,
	} {
		if got := restrictedViolations(spec); len(got) != 0 {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// The agent does not pass restricted, so the installation's namespace can
// only warn or audit on it. It keeps its spool and resume cursors in a host
// directory and reads the host journal, and its image runs as root: the
// kubelet creates that directory owned by root. With node-level actions it
// also runs privileged in the host PID namespace and reads /dev/kmsg.
// Pinned so that any further exception is a reviewed change.
func TestAgentPodSecurityExceptions(t *testing.T) {
	observing := testKubeNeuron()
	observing.Spec.Safety.NodeLevelActions = false
	acting := testKubeNeuron()
	for _, tt := range []struct {
		installation *kubeneuronv1alpha1.KubeNeuron
		want         map[string][]string
	}{
		{observing, map[string][]string{
			"fleet-agent": {"volume state is hostPath", "container agent: runAsNonRoot is not true"},
			"fleet-agent-detect-journal-var": {"volume state is hostPath", "volume journal is hostPath",
				"container agent: runAsNonRoot is not true"},
			"fleet-agent-detect-journal-run": {"volume state is hostPath", "volume journal is hostPath",
				"container agent: runAsNonRoot is not true"},
		}},
		{acting, map[string][]string{
			"fleet-agent": {"hostPID", "volume state is hostPath", "volume kmsg is hostPath",
				"container agent: privileged", "container agent: allowPrivilegeEscalation is not false",
				"container agent: capabilities do not drop ALL", "container agent: runAsNonRoot is not true",
				"container agent: seccomp profile is not RuntimeDefault or Localhost",
				"container agent: root filesystem is writable"},
		}},
	} {
		got := map[string][]string{}
		for _, ds := range agentDaemonSets(tt.installation, &Snapshot{Digest: "d"}) {
			spec := &ds.Spec.Template.Spec
			got[ds.Name] = slices.Concat(restrictedViolations(spec), writableRoots(spec))
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("node-level actions %t:\n got %q\nwant %q", tt.installation.Spec.Safety.NodeLevelActions, got, tt.want)
		}
	}
}

// Each control the agent's exceptions do not exercise reports on its own.
func TestRestrictedViolationsReportsEachControl(t *testing.T) {
	base := func() *corev1.PodSpec {
		return &corev1.PodSpec{
			SecurityContext: restrictedPodSecurity(),
			Containers:      []corev1.Container{{Name: "c", SecurityContext: restrictedContainerSecurity()}},
		}
	}
	if got := restrictedViolations(base()); len(got) != 0 {
		t.Fatalf("restricted*Security(): %q", got)
	}
	for _, tt := range []struct {
		want   string
		change func(*corev1.PodSpec)
	}{
		{"hostNetwork", func(p *corev1.PodSpec) { p.HostNetwork = true }},
		{"hostIPC", func(p *corev1.PodSpec) { p.HostIPC = true }},
		{"pod securityContext sets a field this check does not evaluate", func(p *corev1.PodSpec) {
			p.SecurityContext.Sysctls = []corev1.Sysctl{{Name: "net.ipv4.ip_forward", Value: "1"}}
		}},
		{"pod runAsNonRoot is false", func(p *corev1.PodSpec) {
			p.SecurityContext.RunAsNonRoot = ptr.To(false)
			p.Containers[0].SecurityContext.RunAsNonRoot = ptr.To(true)
		}},
		{"pod runs as UID 0", func(p *corev1.PodSpec) { p.SecurityContext.RunAsUser = ptr.To(int64(0)) }},
		{"pod seccomp profile is not RuntimeDefault or Localhost", func(p *corev1.PodSpec) {
			p.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
			p.Containers[0].SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
		}},
		{"volume share has a type restricted does not allow", func(p *corev1.PodSpec) {
			p.Volumes = []corev1.Volume{{Name: "share", VolumeSource: corev1.VolumeSource{NFS: &corev1.NFSVolumeSource{Server: "nfs", Path: "/"}}}}
		}},
		{"container c: adds SYS_ADMIN", func(p *corev1.PodSpec) {
			p.Containers[0].SecurityContext.Capabilities.Add = []corev1.Capability{"NET_BIND_SERVICE", "SYS_ADMIN"}
		}},
		{"container c: runAsNonRoot is not true", func(p *corev1.PodSpec) { p.Containers[0].SecurityContext.RunAsNonRoot = ptr.To(false) }},
		{"container c: runs as UID 0", func(p *corev1.PodSpec) { p.Containers[0].SecurityContext.RunAsUser = ptr.To(int64(0)) }},
		{"container c: seccomp profile is not RuntimeDefault or Localhost", func(p *corev1.PodSpec) {
			p.Containers[0].SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
		}},
		{"container c: hostPort 8443", func(p *corev1.PodSpec) {
			p.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8443, HostPort: 8443}}
		}},
		{"container c: securityContext sets a field this check does not evaluate", func(p *corev1.PodSpec) {
			p.Containers[0].SecurityContext.ProcMount = ptr.To(corev1.UnmaskedProcMount)
		}},
		{"container init: allowPrivilegeEscalation is not false", func(p *corev1.PodSpec) {
			security := restrictedContainerSecurity()
			security.AllowPrivilegeEscalation = nil
			p.InitContainers = []corev1.Container{{Name: "init", SecurityContext: security}}
		}},
		{"ephemeral containers are not evaluated", func(p *corev1.PodSpec) {
			p.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}}}
		}},
	} {
		spec := base()
		tt.change(spec)
		if got := restrictedViolations(spec); !slices.Equal(got, []string{tt.want}) {
			t.Errorf("want only %q, got %q", tt.want, got)
		}
	}
}
