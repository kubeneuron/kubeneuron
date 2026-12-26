// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	kubernetesplatform "github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
)

const (
	controllerPort               = 8080
	controllerAPIPort            = 8090
	controllerPairPort           = 9444
	pairTokenAudience            = "kubeneuron-controller-pair"
	trainingReportPort           = 8444
	agentIngressPort             = 8443
	agentPort                    = 9402
	agentTokenAudience           = "kubeneuron-controller"
	defaultSQLiteStorageSize     = "5Gi"
	defaultRevisionHistoryLimit  = 10
	defaultProgressDeadline      = 600
	defaultTerminationGrace      = 30
	defaultConfigMapMode         = 0o644
	defaultSecretMode            = 0o400
	storageRequestAnnotation     = "kubeneuron.io/storage-request"
	storageClassIntentAnnotation = "kubeneuron.io/storage-class-intent"
)

// ControllerTerminationGrace is the time the controller's Pod gets to stop.
// The waits of the controller's exit are held against it.
const ControllerTerminationGrace = defaultTerminationGrace * time.Second

// An agent token lives twenty minutes, so a copy of it is of use only
// briefly. The kubelet renews it by its own clock once 80% of that has passed,
// and the agent reads the file again for every request. Ten minutes, the least
// the API allows, would leave too little of that margin for a node whose clock
// runs behind the API server's.
const agentTokenExpirationSeconds = int64(1200)

// The pair token keeps an hour: the leader also checks that a pair connection
// comes from the Pod the token is bound to, and the longer lifetime leaves the
// kubelet more time to renew it.
const pairTokenExpirationSeconds = int64(3600)

func resourceLabels(installation *kubeneuronv1alpha1.KubeNeuron, component string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":      "kube-neuron",
		"app.kubernetes.io/instance":  installation.Name,
		"app.kubernetes.io/component": component,
		managedByLabel:                managedBy,
	}
}

func runtimeConfigMap(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + RuntimeConfigSuffix,
			Namespace: installation.Spec.Namespace,
			Labels:    resourceLabels(installation, "controller-config"),
		},
		Data: map[string]string{
			"policies.yaml":        string(snapshot.PoliciesYAML),
			"windows.yaml":         string(snapshot.WindowsYAML),
			"signal-mappings.yaml": string(snapshot.MappingsYAML),
			"node-configs.yaml":    string(snapshot.NodeConfigsYAML),
			"config-digest":        snapshot.Digest,
		},
	}
}

func playbooksConfigMap(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot) *corev1.ConfigMap {
	data := make(map[string]string, len(snapshot.Playbooks)+1)
	for name, contents := range snapshot.Playbooks {
		data[name] = string(contents)
	}
	data["config-digest"] = snapshot.Digest
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + PlaybooksConfigSuffix,
			Namespace: installation.Spec.Namespace,
			Labels:    resourceLabels(installation, "playbook-config"),
		},
		Data: data,
	}
}

func controllerServiceAccount(installation *kubeneuronv1alpha1.KubeNeuron) *corev1.ServiceAccount {
	var annotations map[string]string
	// IRSA is AWS-specific and stays scoped to the aws provider block: the
	// operator owns this ServiceAccount, so the role annotation must come from
	// the CR, or a reconcile would strip an annotation the user added by hand and
	// break node recycling. A future provider wires its own identity here without
	// touching the AWS branch.
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider == "aws" && cloud.AWS != nil && cloud.AWS.IAMRoleARN != "" {
		annotations = map[string]string{"eks.amazonaws.com/role-arn": cloud.AWS.IAMRoleARN}
	}
	// Azure Workload Identity federates this ServiceAccount with the managed
	// identity named here; the webhook projects a token, and no secret exists.
	if azure := azureCloud(installation); azure != nil {
		annotations = map[string]string{"azure.workload.identity/client-id": azure.ClientID}
		if azure.TenantID != "" {
			annotations["azure.workload.identity/tenant-id"] = azure.TenantID
		}
	}
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:        installation.Name + "-controller",
			Namespace:   installation.Spec.Namespace,
			Labels:      resourceLabels(installation, "controller"),
			Annotations: annotations,
		},
	}
}

// cloudRegion returns the region declared in the active provider's block. It is
// provider-scoped rather than a shared top-level field, so a future provider
// adds a case here instead of the region living in one cloud's namespace.
func cloudRegion(cloud *kubeneuronv1alpha1.CloudSpec) string {
	switch cloud.Provider {
	case "aws":
		if cloud.AWS != nil {
			return cloud.AWS.Region
		}
	}
	return ""
}

// controllerPodLabels are the controller pod's labels: the selector's, plus
// the label that has Azure Workload Identity project the federated token.
func controllerPodLabels(installation *kubeneuronv1alpha1.KubeNeuron, selector map[string]string) map[string]string {
	if azureCloud(installation) == nil {
		return selector
	}
	labels := maps.Clone(selector)
	labels["azure.workload.identity/use"] = "true"
	return labels
}

// awsCloud reports whether an installation selects AWS.
func awsCloud(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	return installation.Spec.Cloud != nil && installation.Spec.Cloud.Provider == "aws"
}

// azureCloud is the AKS block of an installation that selects Azure.
func azureCloud(installation *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.AzureCloudSpec {
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider == "azure" {
		return cloud.Azure
	}
	return nil
}

func agentServiceAccount(installation *kubeneuronv1alpha1.KubeNeuron) *corev1.ServiceAccount {
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + "-agent",
			Namespace: installation.Spec.Namespace,
			Labels:    resourceLabels(installation, "agent"),
		},
		AutomountServiceAccountToken: ptr.To(false),
	}
}

// controllerClusterRolePrefix begins the name of each of the controller's
// cluster roles. The chart and the install manifest make them, with the rules
// of controllerClusterRoles, and a test holds config/rbac and the chart to
// those. The operator holds none of their rules: it may read and bind these
// roles, by name, and nothing else. A name ends in the role's suffix, never in
// "-controller", so that no role is the cluster role <name>-controller an
// earlier operator made for an installation.
const controllerClusterRolePrefix = "kubeneuron-controller-"

// controllerClusterRole is one of the controller's cluster roles: the base
// role every installation's controller is bound to, or the role of one
// feature, bound while the installation enables it.
type controllerClusterRole struct {
	// suffix ends the role's name and the name of each binding to it,
	// <name>-controller-<suffix>.
	suffix string
	// needed reports whether an installation's controller is bound to it.
	needed func(*kubeneuronv1alpha1.KubeNeuron) bool
	rules  []rbacv1.PolicyRule
}

func (role controllerClusterRole) name() string { return controllerClusterRolePrefix + role.suffix }

var controllerClusterRoles = []controllerClusterRole{
	{
		suffix: "base",
		needed: func(*kubeneuronv1alpha1.KubeNeuron) bool { return true },
		rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch", "patch"}},
			// The read verbs every installation needs to list a node's
			// workloads. patch is the checkpoint role's.
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}},
			// Zone constraints of the volumes bound to workloads.
			{APIGroups: []string{""}, Resources: []string{"persistentvolumes"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"pods/eviction"}, Verbs: []string{"create"}},
			// The evict_gpu_workload step, the impact preview, the
			// checkpoint advisory before that step and its dry run read, one
			// by one, the claims of the pods on the node that reference one,
			// to see whether a claim holds a GPU. Always bound: a pod with a
			// claim on an installation without the grant would fail the step.
			{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceclaims"}, Verbs: []string{"get"}},
			{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"tokenreviews"}, Verbs: []string{"create"}},
			// Operator-API authorization: callers authenticated by TokenReview
			// are admitted only if RBAC lets them get/update this KubeNeuron.
			{APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"subjectaccessreviews"}, Verbs: []string{"create"}},
			// Follow controller owner references for the incident job map.
			{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get"}},
			{APIGroups: []string{"jobset.x-k8s.io"}, Resources: []string{"jobsets"}, Verbs: []string{"get"}},
			{APIGroups: []string{"ray.io"}, Resources: []string{"rayclusters", "rayjobs"}, Verbs: []string{"get"}},
		},
	},
	// patch on core pods is the one privilege the checkpoint protocol costs
	// (the request annotations are patched onto the workload's own Pod), and
	// RBAC cannot narrow a patch to an annotation prefix or to an allowlist of
	// namespaces, so only an installation that enabled
	// spec.safety.checkpointCoordination is bound to it, and for a limited
	// time after the switch-off (see checkpoint_cleanup.go). The in-code
	// confinement of that patch lives in
	// internal/platform/kubernetes/checkpoint.go.
	{
		suffix: checkpointClusterRole,
		needed: checkpointCoordinationEnabled,
		rules:  []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"patch"}}},
	},
	// The read-only Dynamic Resource Allocation grant the topology classifier
	// and the DRA health source need, bound ONLY while
	// spec.safety.topologyClassifier.dra.enabled or
	// spec.safety.acceleratorHealth.dra.enabled is true. It is list on
	// resource.k8s.io resourceslices and nothing else: both read the slices
	// with one list, and neither gets or watches one; no other version, no
	// write verb.
	//
	// ResourceClaim use is not a grant here. The classifier detects it from
	// spec.resourceClaims of the Pods scheduled on the node, through the core
	// Pods get/list/watch of the base role, so enabling discovery costs
	// exactly one read-only rule. The one claim read, get by the
	// evict_gpu_workload step, is in the base role.
	{
		suffix: "dra",
		needed: func(installation *kubeneuronv1alpha1.KubeNeuron) bool {
			return topologyDRADiscoveryEnabled(installation) || draHealthEnabled(installation)
		},
		rules: []rbacv1.PolicyRule{{APIGroups: []string{"resource.k8s.io"}, Resources: []string{"resourceslices"}, Verbs: []string{"list"}}},
	},
	// The read-only grants behind the impact preview and the incident job
	// map, bound while the preview is enabled and that resolver selected:
	// get/list/watch on batch Jobs and on Ray clusters and jobs, and list on
	// Kueue Workloads, which the Kueue resolver lists by the job-uid label of
	// the Pod's owner. No write verb exists anywhere in KubeNeuron for batch,
	// Kueue or Ray objects, and no claim is made that any of those frameworks
	// integrates with KubeNeuron — the resolver only says whose Pod a Pod is.
	{
		suffix: "context-batch",
		needed: func(installation *kubeneuronv1alpha1.KubeNeuron) bool {
			batchJobs, _, _ := impactContextSelection(installation)
			return batchJobs
		},
		rules: []rbacv1.PolicyRule{{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get", "list", "watch"}}},
	},
	{
		suffix: "context-kueue",
		needed: func(installation *kubeneuronv1alpha1.KubeNeuron) bool {
			_, kueue, _ := impactContextSelection(installation)
			return kueue
		},
		rules: []rbacv1.PolicyRule{{APIGroups: []string{"kueue.x-k8s.io"}, Resources: []string{"workloads"}, Verbs: []string{"list"}}},
	},
	{
		suffix: "context-ray",
		needed: func(installation *kubeneuronv1alpha1.KubeNeuron) bool {
			_, _, kuberay := impactContextSelection(installation)
			return kuberay
		},
		rules: []rbacv1.PolicyRule{{APIGroups: []string{"ray.io"}, Resources: []string{"rayclusters", "rayjobs"}, Verbs: []string{"get", "list", "watch"}}},
	},
}

// controllerClusterRoleBinding binds an installation's controller to role,
// or, with bound false, binds no one: a binding the operator made while the
// installation needed the role keeps its name and loses its subject, as the
// operator may not delete cluster role bindings. It goes with the
// installation.
func controllerClusterRoleBinding(installation *kubeneuronv1alpha1.KubeNeuron, role controllerClusterRole, bound bool) *rbacv1.ClusterRoleBinding {
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   installation.Name + "-controller-" + role.suffix,
			Labels: resourceLabels(installation, "controller"),
		},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.name()},
	}
	if bound {
		binding.Subjects = []rbacv1.Subject{{
			Kind:      "ServiceAccount",
			Name:      installation.Name + "-controller",
			Namespace: installation.Spec.Namespace,
		}}
	}
	return binding
}

// controllerRoleRules are the controller's rules in its own namespace, on
// objects it names: its own and the agents' ServiceAccounts and the agent
// DaemonSets, which it reads to authenticate agents, and the Lease of the
// PostgreSQL active/standby pair, which also carries the store generation.
func controllerRoleRules(installation *kubeneuronv1alpha1.KubeNeuron) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		// A PostgreSQL leader checks the standby's pair token against the
		// controller ServiceAccount.
		{APIGroups: []string{""}, Resources: []string{"serviceaccounts"}, ResourceNames: []string{installation.Name + "-agent", installation.Name + "-controller"}, Verbs: []string{"get"}},
		{APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, ResourceNames: agentDaemonSetNames(installation), Verbs: []string{"get"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, ResourceNames: []string{installation.Name + "-controller"}, Verbs: []string{"get", "update"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}},
	}
}

func controllerService(installation *kubeneuronv1alpha1.KubeNeuron) *corev1.Service {
	labels := resourceLabels(installation, "controller")
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + "-controller",
			Namespace: installation.Spec.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Protocol:   corev1.ProtocolTCP,
					Port:       controllerPort,
					TargetPort: intstr.FromString(controllerServiceAPITarget(installation)),
				},
				{
					Name:       "agent-mtls",
					Protocol:   corev1.ProtocolTCP,
					Port:       agentIngressPort,
					TargetPort: intstr.FromString("agent-mtls"),
				},
			},
		},
	}
	if installation.Spec.TrainingReports {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Name: "training-https", Protocol: corev1.ProtocolTCP, Port: trainingReportPort, TargetPort: intstr.FromString("training-https")})
	}
	return service
}

// controllerServiceAPITarget is the Pod port the Service sends API requests
// to. On PostgreSQL it is the api port, which the standby carries to the
// leader, while probes and metrics stay on http on every replica. A single
// SQLite replica has no standby and serves the API on http.
func controllerServiceAPITarget(installation *kubeneuronv1alpha1.KubeNeuron) string {
	if installation.Spec.WorkflowStore.Type == "Postgres" {
		return "api"
	}
	return "http"
}

func sqliteStorageQuantity(store kubeneuronv1alpha1.WorkflowStoreSpec) (resource.Quantity, error) {
	size := defaultSQLiteStorageSize
	if store.SQLite != nil && store.SQLite.Size != "" {
		size = store.SQLite.Size
	}
	quantity, err := resource.ParseQuantity(size)
	if err != nil {
		return resource.Quantity{}, configAt(err, "spec.workflowStore.sqlite.size")
	}
	if quantity.Sign() <= 0 {
		return resource.Quantity{}, invalidConfigf("spec.workflowStore.sqlite.size must be positive")
	}
	return quantity, nil
}

func controllerPVC(installation *kubeneuronv1alpha1.KubeNeuron) (*corev1.PersistentVolumeClaim, error) {
	quantity, err := sqliteStorageQuantity(installation.Spec.WorkflowStore)
	if err != nil {
		return nil, err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        installation.Name + "-controller-state",
			Namespace:   installation.Spec.Namespace,
			Labels:      resourceLabels(installation, "controller-state"),
			Annotations: map[string]string{storageClassIntentAnnotation: sqliteStorageClassIntent(installation.Spec.WorkflowStore)},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: quantity,
			}},
		},
	}
	if installation.Spec.WorkflowStore.SQLite != nil {
		claim.Spec.StorageClassName = installation.Spec.WorkflowStore.SQLite.StorageClassName
	}
	return claim, nil
}

func sqliteStorageClassIntent(store kubeneuronv1alpha1.WorkflowStoreSpec) string {
	if store.SQLite == nil || store.SQLite.StorageClassName == nil {
		return "default"
	}
	return "explicit:" + *store.SQLite.StorageClassName
}

// controllerAffinity keeps the controller off the GPU nodes it remediates,
// and the managed observability Pods with it: the kubelet of a node can read
// every Secret a Pod on it refers to, and GPU nodes often have no taint.
//
// It is not a preference. On a hardware run a reboot playbook rebooted the very
// node the controller was running on: the reboot itself succeeded and the
// boot_id guard prevented a second one, but the playbook was cut off mid-step
// and left the node cordoned. A controller that can be taken down by its own
// remediation cannot finish it.
//
// Nodes are excluded by the presence of a GPU rather than by the installation's
// own selector, because the agent's node set can be widened later without
// anyone remembering to re-check where the controller sits. Scheduling is
// required, not preferred: a cluster whose only nodes have GPUs should make
// that choice explicitly rather than silently inherit the failure mode.
func controllerAffinity(installation *kubeneuronv1alpha1.KubeNeuron) *corev1.Affinity {
	if installation.Spec.Controller.AllowGPUNodes {
		return nil
	}
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					// karpenter.k8s.aws/instance-gpu-count is left out: Karpenter
					// ignores a Pod that requires an unknown label of a domain it
					// reserves, and EKS Auto Mode may count this one as such.
					// kubernetes.azure.com/accelerator is left out too, also as a
					// preference: AKS node auto-provisioning makes no node for a
					// Pod whose affinity names it. karpenter.azure.com/sku-gpu-manufacturer
					// is in, as the NodeClaim of AKS does not restrict its domain, and
					// in our checks AKS and GKE node auto-provisioning and EKS Auto
					// Mode made a node for a Pod that requires its absence.
					// karpenter.k8s.aws/instance-accelerator-count is left out for
					// the same reason as the GPU count of that domain, and
					// eks.amazonaws.com/instance-accelerator-count as it was not
					// checked on a node of EKS Auto Mode. Every term
					// matches a node without its label, so a cluster whose nodes
					// have none of them keeps every node.
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: gpuPresentLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
						{Key: gkeAcceleratorLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
						{Key: eksAutoGPUCountLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
						{Key: aksNAPGPUManufacturerLabel, Operator: corev1.NodeSelectorOpDoesNotExist},
						{Key: gpuLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
						{Key: neuronPresentLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
					},
				}},
			},
		},
	}
}

// gpuPresentLabel is set by NVIDIA's node-feature-discovery on every node that
// has a GPU.
const gpuPresentLabel = "nvidia.com/gpu.present"

// GKE labels its GPU nodes itself, also where the node-feature-discovery
// does not run, as with the drivers GKE installs. EKS Auto Mode labels a node
// with GPUs, of any maker, with their count. The GPU nodes that AKS node
// auto-provisioning made had the maker of their GPUs, and its nodes without
// a GPU did not have that label.
const (
	gkeAcceleratorLabel        = "cloud.google.com/gke-accelerator"
	eksAutoGPUCountLabel       = "eks.amazonaws.com/instance-gpu-count"
	aksNAPGPUManufacturerLabel = "karpenter.azure.com/sku-gpu-manufacturer"
)

// These two come from vendor documentation and were not seen on a node.
// NVIDIA's guide for OKE says OKE labels its GPU nodes nvidia.com/gpu=true.
// The Neuron Helm chart says its device plugin or DRA driver labels a node
// neuron.amazonaws.com/present=true; a Neuron node without it, as before the
// plugin runs, is not excluded.
const (
	gpuLabel           = "nvidia.com/gpu"
	neuronPresentLabel = "neuron.amazonaws.com/present"
)

// gpuLabelsText names the labels of a GPU node in a condition's message.
const gpuLabelsText = gpuPresentLabel + "=true, " + gpuLabel + "=true, " + gkeAcceleratorLabel + ", " + eksAutoGPUCountLabel + ", " +
	neuronPresentLabel + "=true or " + aksNAPGPUManufacturerLabel

func controllerDeployment(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot, tlsRevision ...string) (*appsv1.Deployment, error) {
	if err := validateRuntimeSupport(installation); err != nil {
		return nil, err
	}
	annotations := map[string]string{
		"kubeneuron.io/config-digest": snapshot.Digest,
	}
	if len(tlsRevision) != 0 && tlsRevision[0] != "" {
		annotations["kubeneuron.io/tls-digest"] = tlsRevision[0]
	}
	if installation.Spec.WorkflowStore.Type == "SQLite" {
		storageRequest, err := sqliteStorageQuantity(installation.Spec.WorkflowStore)
		if err != nil {
			return nil, err
		}
		annotations[storageRequestAnnotation] = storageRequest.String()
	}
	labels := resourceLabels(installation, "controller")
	args := []string{
		"--listen=:8080",
		"--agent-listen=:8443",
		"--agent-tls-cert=/var/run/secrets/kube-neuron/server-tls/tls.crt",
		"--agent-tls-key=/var/run/secrets/kube-neuron/server-tls/tls.key",
		"--agent-client-ca=/var/run/secrets/kube-neuron/client-ca/ca.crt",
		"--agent-token-audience=" + agentTokenAudience,
		"--agent-token-namespace=" + installation.Spec.Namespace,
		"--agent-token-service-account=" + installation.Name + "-agent",
		// Every agent DaemonSet name may authenticate: "-agent", the two
		// journal variants, and the retired "-agent-detect". Listing them
		// unconditionally is safe — the authenticator verifies the live
		// owner UID, so a name with no DaemonSet admits nothing.
		"--agent-daemonset=" + strings.Join(agentDaemonSetNames(installation), ","),
		"--installation-name=" + installation.Name,
		"--installation-uid=" + string(installation.UID),
		"--config=/etc/kube-neuron/policies.yaml",
		"--windows=/etc/kube-neuron/windows.yaml",
		"--signal-mappings=/etc/kube-neuron/signal-mappings.yaml",
		"--node-configs=/etc/kube-neuron/node-configs.yaml",
		"--playbooks=/etc/kube-neuron/playbooks",
		"--platform=kubernetes",
	}
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider != "" {
		// The flags are provider-neutral (--cloud-provider/--cloud-region); the
		// region is read from whichever provider block is set.
		args = append(args, "--cloud-provider="+cloud.Provider)
		if region := cloudRegion(cloud); region != "" {
			args = append(args, "--cloud-region="+region)
		}
	}
	if effectiveExecutionMode(installation.Spec.Safety) == kubeneuronv1alpha1.ExecutionModePaused {
		// Paused installs run the full pipeline with the global gate closed;
		// an operator resumes through the authenticated API.
		args = append(args, "--start-paused")
	}
	container := corev1.Container{
		Name:            "controller",
		Image:           installation.Spec.Controller.Image,
		ImagePullPolicy: defaultImagePullPolicy(installation.Spec.Controller.Image),
		Args:            args,
		Resources:       installation.Spec.Controller.Resources,
		Ports: []corev1.ContainerPort{
			{Name: "http", ContainerPort: controllerPort, Protocol: corev1.ProtocolTCP},
			{Name: "agent-mtls", ContainerPort: agentIngressPort, Protocol: corev1.ProtocolTCP},
		},
		// Ready once the controller serves: until then /readyz is refused
		// while /healthz answers, however long the store takes to open.
		ReadinessProbe:           defaultHTTPProbe("/readyz", "http"),
		LivenessProbe:            defaultHTTPProbe("/healthz", "http"),
		StartupProbe:             controllerStartupProbe(),
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "runtime-config", MountPath: "/etc/kube-neuron"},
			{Name: "playbooks", MountPath: "/etc/kube-neuron/playbooks"},
			{Name: "server-tls", MountPath: "/var/run/secrets/kube-neuron/server-tls", ReadOnly: true},
			{Name: "client-ca", MountPath: "/var/run/secrets/kube-neuron/client-ca", ReadOnly: true},
		},
	}
	var denial string
	for _, condition := range installation.Status.Conditions {
		if condition.Type == "NodeLevelActionsAllowed" && condition.Status == metav1.ConditionFalse && condition.ObservedGeneration == installation.Generation {
			if condition.Reason == "OperatorPermissionRequired" || (condition.Reason == "InstallationOptInRequired" && installation.Spec.Agent.HostTooling != nil) {
				denial = condition.Reason
			}
		}
	}
	tooling := installation.Spec.Agent.HostTooling
	if denial != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "KUBENEURON_NODE_LEVEL_DENIAL", Value: denial})
	}
	if tooling != nil && tooling.DCGMIPath != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "KUBENEURON_DCGMI_PATH_SET", Value: "true"})
	}
	if installation.Spec.TrainingReports {
		args = append(args, fmt.Sprintf("--training-report-listen=:%d", trainingReportPort))
		container.Ports = append(container.Ports, corev1.ContainerPort{Name: "training-https", ContainerPort: trainingReportPort, Protocol: corev1.ProtocolTCP})
	}
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider == "aws" && cloud.AWS != nil && cloud.AWS.ClusterName != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "KUBENEURON_EKS_CLUSTER", Value: cloud.AWS.ClusterName})
	}
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider == "aws" && cloud.AWS != nil && cloud.AWS.InterruptionQueueURL != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "KUBENEURON_AWS_INTERRUPTION_QUEUE_URL", Value: cloud.AWS.InterruptionQueueURL})
	}
	if azure := azureCloud(installation); azure != nil {
		container.Env = append(container.Env,
			corev1.EnvVar{Name: "KUBENEURON_AKS_SUBSCRIPTION_ID", Value: azure.SubscriptionID},
			corev1.EnvVar{Name: "KUBENEURON_AKS_RESOURCE_GROUP", Value: azure.ResourceGroup},
			corev1.EnvVar{Name: "KUBENEURON_AKS_CLUSTER", Value: azure.ClusterName},
		)
	}
	if cloud := installation.Spec.Cloud; cloud != nil && cloud.Provider == "gcp" && cloud.GCP != nil {
		container.Env = append(container.Env,
			corev1.EnvVar{Name: "KUBENEURON_GKE_PROJECT", Value: cloud.GCP.Project},
			corev1.EnvVar{Name: "KUBENEURON_GKE_LOCATION", Value: cloud.GCP.Location},
			corev1.EnvVar{Name: "KUBENEURON_GKE_CLUSTER", Value: cloud.GCP.ClusterName},
		)
		if h := cloud.GCP.TPUInfraHealth; h != nil && h.Enabled {
			container.Env = append(container.Env, corev1.EnvVar{Name: "KUBENEURON_GKE_TPU_INFRA_HEALTH", Value: "true"})
		}
	}
	if installation.Spec.TLS.PublicServerSecretRef != nil {
		// Probes must speak the listener's protocol once it serves TLS.
		container.ReadinessProbe.HTTPGet.Scheme = corev1.URISchemeHTTPS
		container.LivenessProbe.HTTPGet.Scheme = corev1.URISchemeHTTPS
		container.StartupProbe.HTTPGet.Scheme = corev1.URISchemeHTTPS
	}
	volumes := []corev1.Volume{
		{
			Name: "runtime-config",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: installation.Name + RuntimeConfigSuffix},
				DefaultMode:          ptr.To(int32(defaultConfigMapMode)),
			}},
		},
		{
			Name: "playbooks",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: installation.Name + PlaybooksConfigSuffix},
				DefaultMode:          ptr.To(int32(defaultConfigMapMode)),
			}},
		},
		{
			Name: "server-tls",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  installation.Spec.TLS.ServerSecretRef.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items: []corev1.KeyToPath{
					{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
				},
			}},
		},
		{
			Name: "client-ca",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  installation.Spec.TLS.ClientCASecretRef.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: caSecretKey(installation.Spec.TLS.ClientCASecretRef), Path: "ca.crt"}},
			}},
		},
	}

	if ref := installation.Spec.TLS.PublicServerSecretRef; ref != nil {
		args = append(args,
			"--public-tls-cert=/var/run/secrets/kube-neuron/public-tls/tls.crt",
			"--public-tls-key=/var/run/secrets/kube-neuron/public-tls/tls.key")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "public-tls", MountPath: "/var/run/secrets/kube-neuron/public-tls", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "public-tls",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items: []corev1.KeyToPath{
					{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
				},
			}},
		})
	}
	if ref := slackRef(installation); ref != nil {
		args = append(args, "--slack-webhook-file=/var/run/secrets/kube-neuron/notifications-slack/webhook-url")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "notifications-slack", MountPath: "/var/run/secrets/kube-neuron/notifications-slack", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "notifications-slack",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: slackSecretKey(ref), Path: "webhook-url"}},
			}},
		})
	}
	if ref := authUsersRef(installation); ref != nil {
		args = append(args, "--auth-users-dir=/var/run/secrets/kube-neuron/auth-users")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "auth-users", MountPath: "/var/run/secrets/kube-neuron/auth-users", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "auth-users",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
			}},
		})
	}
	if oidc := authOIDC(installation); oidc != nil {
		args = append(args,
			"--oidc-issuer="+oidc.IssuerURL,
			"--oidc-client-id="+oidc.ClientID,
			"--oidc-redirect-url="+oidc.RedirectURL,
			"--oidc-client-secret-file=/var/run/secrets/kube-neuron/oidc/client-secret")
		if len(oidc.AllowedEmailDomains) > 0 {
			args = append(args, "--oidc-allowed-email-domains="+strings.Join(oidc.AllowedEmailDomains, ","))
		}
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "oidc-client", MountPath: "/var/run/secrets/kube-neuron/oidc", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "oidc-client",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  oidc.ClientSecretRef.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: oidcClientSecretKey(oidc.ClientSecretRef), Path: "client-secret"}},
			}},
		})
	}
	if ref := notifyWebhookRef(installation); ref != nil {
		// The "url" key is mandatory; "token" is optional, so the whole
		// Secret is mounted and the token flag is always passed — the
		// controller treats a missing token file as "no bearer credential".
		args = append(args,
			"--notify-webhook-url-file=/var/run/secrets/kube-neuron/notifications-webhook/url",
			"--notify-webhook-token-file=/var/run/secrets/kube-neuron/notifications-webhook/token")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "notifications-webhook", MountPath: "/var/run/secrets/kube-neuron/notifications-webhook", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "notifications-webhook",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
			}},
		})
	}
	if ref := pagerdutyRef(installation); ref != nil {
		args = append(args, "--pagerduty-routing-key-file=/var/run/secrets/kube-neuron/notifications-pagerduty/routing-key")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "notifications-pagerduty", MountPath: "/var/run/secrets/kube-neuron/notifications-pagerduty", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "notifications-pagerduty",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: pagerdutySecretKey(ref), Path: "routing-key"}},
			}},
		})
	}
	if ref := operatorAPITokenRef(installation); ref != nil {
		// Managed installations always accept per-caller Kubernetes
		// credentials: TokenReview identity plus RBAC on this KubeNeuron
		// object. The static token stays as the break-glass path.
		args = append(args,
			"--api-token-file=/var/run/secrets/kube-neuron/operator-api-token/token",
			"--api-authn-kubernetes")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "operator-api-token", MountPath: "/var/run/secrets/kube-neuron/operator-api-token", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "operator-api-token",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: tokenSecretKey(ref), Path: "token"}},
			}},
		})
	}
	if ref := webhookTokenRef(installation); ref != nil {
		args = append(args, "--webhook-token-file=/var/run/secrets/kube-neuron/webhook-token/token")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "webhook-token", MountPath: "/var/run/secrets/kube-neuron/webhook-token", ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: "webhook-token",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: tokenSecretKey(ref), Path: "token"}},
			}},
		})
	}
	retention, err := storeRetentionArgs(installation.Spec.WorkflowStore)
	if err != nil {
		return nil, err
	}
	args = append(args, retention...)

	switch installation.Spec.WorkflowStore.Type {
	case "SQLite":
		args = append(args, "--db=/var/lib/kube-neuron/kubeneuron.db")
		container.Args = args
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "state", MountPath: "/var/lib/kube-neuron"})
		// What a sort cannot hold in memory, as when a migration builds an
		// index, SQLite writes to temporary files. They go on the store's
		// volume, whose free space the controller checks before such a
		// migration, and not to /var/tmp or /tmp, which an image may lack
		// or have read-only.
		container.Env = append(container.Env, corev1.EnvVar{Name: "SQLITE_TMPDIR", Value: "/var/lib/kube-neuron"})
		volumes = append(volumes, corev1.Volume{
			Name: "state",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: installation.Name + "-controller-state",
			}},
		})
	case "Postgres":
		// No PVC: PostgreSQL owns durability. The DSN never appears in argv;
		// the controller reads it from the mounted Secret file. A stateless
		// controller runs active/standby: two replicas and Lease election.
		// Both are ready and take traffic; the standby carries its API,
		// agent and training ports to the leader's pair port, proving itself
		// with a token of its own audience and verifying the leader against
		// the server CA, so one writer serves every request.
		args = append(args,
			"--store=postgres",
			"--postgres-dsn-file=/var/run/secrets/kube-neuron/postgres-dsn/dsn",
			"--leader-elect")
		container.Ports = append(container.Ports,
			corev1.ContainerPort{Name: "api", ContainerPort: controllerAPIPort, Protocol: corev1.ProtocolTCP},
			corev1.ContainerPort{Name: "pair", ContainerPort: controllerPairPort, Protocol: corev1.ProtocolTCP})
		container.Args = args
		container.Env = append(container.Env,
			corev1.EnvVar{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
			}},
			corev1.EnvVar{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			}},
			// Environment, not flags: a controller image older than this
			// operator ignores them and keeps running, where it would exit
			// on an unknown flag.
			corev1.EnvVar{Name: "KUBENEURON_API_LISTEN", Value: fmt.Sprintf(":%d", controllerAPIPort)},
			corev1.EnvVar{Name: "KUBENEURON_PAIR_LISTEN", Value: fmt.Sprintf(":%d", controllerPairPort)},
			corev1.EnvVar{Name: "KUBENEURON_PAIR_TOKEN_FILE", Value: "/var/run/secrets/kube-neuron/pair/token"},
			corev1.EnvVar{Name: "KUBENEURON_PAIR_SERVER_CA_FILE", Value: "/var/run/secrets/kube-neuron/server-ca/ca.crt"},
		)
		// The standby is ready while its store answers, which /readyz
		// checks within two seconds.
		container.ReadinessProbe = defaultHTTPProbe("/readyz", "http")
		container.ReadinessProbe.TimeoutSeconds = 3
		if installation.Spec.TLS.PublicServerSecretRef != nil {
			container.ReadinessProbe.HTTPGet.Scheme = corev1.URISchemeHTTPS
		}
		container.VolumeMounts = append(container.VolumeMounts,
			corev1.VolumeMount{Name: "postgres-dsn", MountPath: "/var/run/secrets/kube-neuron/postgres-dsn", ReadOnly: true},
			corev1.VolumeMount{Name: "pair-token", MountPath: "/var/run/secrets/kube-neuron/pair", ReadOnly: true},
			corev1.VolumeMount{Name: "server-ca", MountPath: "/var/run/secrets/kube-neuron/server-ca", ReadOnly: true},
		)
		volumes = append(volumes,
			corev1.Volume{
				Name: "pair-token",
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: ptr.To(int32(defaultSecretMode)),
					Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience:          pairTokenAudience,
						ExpirationSeconds: ptr.To(pairTokenExpirationSeconds),
						Path:              "token",
					}}},
				}},
			},
			corev1.Volume{
				Name: "server-ca",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName:  installation.Spec.TLS.ServerCASecretRef.Name,
					DefaultMode: ptr.To(int32(defaultSecretMode)),
					Items:       []corev1.KeyToPath{{Key: caSecretKey(installation.Spec.TLS.ServerCASecretRef), Path: "ca.crt"}},
				}},
			},
		)
		volumes = append(volumes, corev1.Volume{
			Name: "postgres-dsn",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  installation.Spec.WorkflowStore.SecretRef.Name,
				DefaultMode: ptr.To(int32(defaultSecretMode)),
				Items:       []corev1.KeyToPath{{Key: dsnSecretKey(installation.Spec.WorkflowStore.SecretRef), Path: "dsn"}},
			}},
		})
	default:
		return nil, fmt.Errorf("unsupported workflow store %q", installation.Spec.WorkflowStore.Type)
	}
	container.Env = append(container.Env, telemetryEnv(installation, false)...)

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        installation.Name + "-controller",
			Namespace:   installation.Spec.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas:                ptr.To(controllerReplicas(installation)),
			Strategy:                controllerStrategy(installation),
			Selector:                &metav1.LabelSelector{MatchLabels: labels},
			RevisionHistoryLimit:    ptr.To(int32(defaultRevisionHistoryLimit)),
			ProgressDeadlineSeconds: ptr.To(int32(defaultProgressDeadline)),
			Template: corev1.PodTemplateSpec{
				// The pod template deliberately omits the config-digest. The
				// controller reloads configuration in place from the mounted
				// ConfigMap (see applyRuntimeConfig), so stamping the digest here
				// would only trigger a Deployment rollout — which, under leader
				// election, deadlocks: only the leader is Ready, so a new pod can
				// never become Ready to retire the old one, and the stale-config
				// leader would serve forever. The digest stays on the Deployment
				// object for observability.
				ObjectMeta: metav1.ObjectMeta{Labels: controllerPodLabels(installation, labels), Annotations: controllerPodAnnotations(annotations)},
				Spec: corev1.PodSpec{
					ServiceAccountName:            installation.Name + "-controller",
					DeprecatedServiceAccount:      installation.Name + "-controller",
					Affinity:                      controllerAffinity(installation),
					RestartPolicy:                 corev1.RestartPolicyAlways,
					TerminationGracePeriodSeconds: ptr.To(int64(ControllerTerminationGrace / time.Second)),
					DNSPolicy:                     corev1.DNSClusterFirst,
					// The controller image runs as the distroless nonroot user;
					// fsGroup makes CSI-provisioned volumes (EBS and friends,
					// which mount root-owned) writable for the SQLite store.
					// kind's permissive local-path storage masked this.
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptr.To(true),
						RunAsUser:    ptr.To(int64(65532)),
						RunAsGroup:   ptr.To(int64(65532)),
						FSGroup:      ptr.To(int64(65532)),
					},
					SchedulerName: corev1.DefaultSchedulerName,
					Containers:    []corev1.Container{container},
					Volumes:       volumes,
				},
			},
		},
	}, nil
}

// agentHostToolingWiring renders the opt-in NVIDIA host-tooling mounts: the
// host bin directory joins PATH (exec.LookPath finds nvidia-smi/dcgmi), the
// driver library directories become LD_LIBRARY_PATH (inherited by the child
// processes the agent execs), and an optional scripts directory lands at the
// agent's --scripts-dir. Everything is mounted read-only at stable /host/...
// container paths so a hostile node image cannot shadow agent binaries.
// hostToolingBinMount is where the node's tooling directory appears inside the
// agent container. It is a fixed path so a hostile node image cannot shadow
// agent binaries by choosing a clever binDir.
const hostToolingBinMount = "/host/nvidia/bin"

func agentHostToolingWiring(tooling *kubeneuronv1alpha1.HostToolingSpec) (args []string, env []corev1.EnvVar, mounts []corev1.VolumeMount, volumes []corev1.Volume) {
	if tooling == nil {
		return nil, nil, nil, nil
	}
	binDir := tooling.BinDir
	if binDir == "" {
		binDir = "/usr/bin"
	}
	libDirs := tooling.LibDirs
	if len(libDirs) == 0 {
		libDirs = []string{"/usr/lib64"}
	}
	mounts = append(mounts, corev1.VolumeMount{Name: "nvidia-bin", MountPath: hostToolingBinMount, ReadOnly: true})
	volumes = append(volumes, corev1.Volume{Name: "nvidia-bin", VolumeSource: corev1.VolumeSource{
		HostPath: &corev1.HostPathVolumeSource{Path: binDir, Type: hostPathType(corev1.HostPathDirectory)},
	}})
	ldPaths := make([]string, 0, len(libDirs))
	for i, dir := range libDirs {
		name := fmt.Sprintf("nvidia-lib-%d", i)
		containerPath := fmt.Sprintf("/host/nvidia/lib/%d", i)
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: containerPath, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: dir, Type: hostPathType(corev1.HostPathDirectory)},
		}})
		ldPaths = append(ldPaths, containerPath)
	}
	// The scratch agent image has no ELF interpreter, and exec of a
	// dynamically linked nvidia-smi resolves PT_INTERP
	// (/lib64/ld-linux-x86-64.so.2) before LD_LIBRARY_PATH is ever
	// consulted. The first library directory must therefore also appear at
	// /lib64 — on AL2023 (and other merged-usr distributions) /usr/lib64
	// contains the loader, so the default satisfies this.
	mounts = append(mounts, corev1.VolumeMount{Name: "nvidia-lib-0", MountPath: "/lib64", ReadOnly: true})
	env = append(env,
		corev1.EnvVar{Name: "PATH", Value: hostToolingBinMount + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		corev1.EnvVar{Name: "LD_LIBRARY_PATH", Value: strings.Join(ldPaths, ":")},
	)
	// Host tooling declared means a Fake-driver fallback is a configuration
	// error, not a tolerable degradation.
	args = append(args, "--require-real-driver")
	if endpoint := strings.TrimSpace(tooling.DCGMEndpoint); endpoint != "" {
		args = append(args, "--nvidia-dcgm-endpoint="+endpoint)
	}
	// Only an explicit request gives attestation a client. The agent image
	// carries none, and a client the node happens to have is not picked up on
	// its own, so the attested version never depends on how each node was
	// provisioned. binDir is the only host directory mounted, so the client
	// must live in it; the compiler rejects anything else rather than passing
	// a path that would not exist in the container.
	if path := strings.TrimSpace(tooling.DCGMIPath); path != "" {
		args = append(args, "--nvidia-dcgmi="+hostToolingBinMount+"/"+filepath.Base(path))
	}
	if tooling.ScriptsDir != "" {
		mounts = append(mounts, corev1.VolumeMount{Name: "scripts", MountPath: "/etc/kube-neuron/scripts", ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "scripts", VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: tooling.ScriptsDir, Type: hostPathType(corev1.HostPathDirectory)},
		}})
		args = append(args, "--scripts-dir=/etc/kube-neuron/scripts")
	}
	return args, env, mounts, volumes
}

// agentDaemonSet builds the ONE agent DaemonSet, covering the whole agent
// fleet on the base spec.agent.nodeSelector in every execution mode. Arming
// is no longer scheduling geometry: the agent boots unarmed and adopts the
// controller-served arming answer delivered with each v2 registration
// response (computed from spec.safety.destructiveExecution.nodeSelector
// against the node's live labels), so no --enable-destructive-actions arg is
// rendered, no blast-radius narrowing is applied, and no detection-only
// companion DaemonSet exists anymore. The retired "-agent-detect" companion
// from the two-DaemonSet era is removed by the reconciler on upgrade.
// agentTolerations is the operator's declared agent tolerations plus one this
// product owes itself.
//
// spec.safety.taintDegradedNodes can place kubeneuron.io/degraded with effect
// NoSchedule, and nothing in this repository declared a toleration for it —
// the DaemonSet controller auto-tolerates the seven built-in node-condition
// taints and no custom key. NoSchedule does not evict, so the steady state was
// fine; the trap is any event that needs the agent pod RE-SCHEDULED on a
// degraded node — a config-digest change rolling the DaemonSet, a manual pod
// delete, an API-initiated eviction. The new pod could not be placed, the
// taint is only removed when the incident halts, and the incident cannot halt
// without the agent.
//
// No effect is specified, so it covers whichever effect the installation
// chose, including one added later.
func agentTolerations(installation *kubeneuronv1alpha1.KubeNeuron) []corev1.Toleration {
	out := append([]corev1.Toleration(nil), installation.Spec.Agent.Tolerations...)
	for _, t := range out {
		if t.Key == kubernetesplatform.DegradedTaintKey {
			return out // the operator declared their own; do not duplicate it
		}
	}
	return append(out, corev1.Toleration{
		Key:      kubernetesplatform.DegradedTaintKey,
		Operator: corev1.TolerationOpExists,
	})
}

// journalMountRoot prefixes the host journal directory inside the agent: a
// variant sees /var/log/journal at /host/var/log/journal. Distinct paths keep
// the agent's resume cursors for the two directories apart in the shared
// state directory.
const journalMountRoot = "/host"

// agentVariant is one agent DaemonSet: its name suffix and component, the
// host journal directory it mounts ("" for none), and the values of the
// kubeneuron.io/journal-dir label it runs on.
type agentVariant struct {
	suffix  string
	journal string
	labelIn string
	noLabel bool
}

// The journal variants, in the order they are rendered.
var journalVariants = []agentVariant{
	{suffix: "-agent-detect-journal-var", journal: "/var/log/journal", labelIn: kubeneuronv1alpha1.JournalDirVar},
	{suffix: "-agent-detect-journal-run", journal: "/run/log/journal", labelIn: kubeneuronv1alpha1.JournalDirRun},
}

// agentDaemonSetNames are every agent DaemonSet name an installation may
// own, for the read-only RBAC rule and the controller's agent allowlist.
// "-agent-detect" is the retired companion, kept so its Pods authenticate
// until the reconciler removes it.
func agentDaemonSetNames(installation *kubeneuronv1alpha1.KubeNeuron) []string {
	names := []string{installation.Name + "-agent", installation.Name + "-agent-detect"}
	for _, v := range journalVariants {
		names = append(names, installation.Name+v.suffix)
	}
	return names
}

// agentDaemonSets renders the agent DaemonSets the installation runs. With
// the journal mounted the fleet is split by the kubeneuron.io/journal-dir
// label: "-agent" on nodes without it, one journal variant per value. The
// node affinities are disjoint, so a node runs exactly one agent.
func agentDaemonSets(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot, tlsRevision ...string) []*appsv1.DaemonSet {
	if !journalMounted(installation) {
		return []*appsv1.DaemonSet{agentVariantDaemonSet(installation, snapshot, agentVariant{suffix: "-agent"}, tlsRevision...)}
	}
	out := []*appsv1.DaemonSet{agentVariantDaemonSet(installation, snapshot, agentVariant{suffix: "-agent", noLabel: true}, tlsRevision...)}
	for _, v := range journalVariants {
		out = append(out, agentVariantDaemonSet(installation, snapshot, v, tlsRevision...))
	}
	return out
}

// retiredAgentDaemonSets are the agent DaemonSet names the installation
// does not run in its current configuration.
func retiredAgentDaemonSets(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot) []string {
	running := map[string]bool{}
	for _, ds := range agentDaemonSets(installation, snapshot) {
		running[ds.Name] = true
	}
	var out []string
	for _, name := range agentDaemonSetNames(installation) {
		if !running[name] {
			out = append(out, name)
		}
	}
	return out
}

// agentDaemonSet is the "-agent" DaemonSet.
func agentDaemonSet(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot, tlsRevision ...string) *appsv1.DaemonSet {
	return agentDaemonSets(installation, snapshot, tlsRevision...)[0]
}

// AgentDaemonSetLabel marks every agent DaemonSet and its Pods, so tooling
// selects them all without a list of names. It is not part of the
// selector, which is immutable.
const AgentDaemonSetLabel = "kubeneuron.io/agent"

// runtimeDeviceEnv asks the NVIDIA container runtime for every GPU of the
// node and for nvidia-smi and NVML only: the utility capability, no compute
// libraries. A runtime other than NVIDIA's ignores it.
var runtimeDeviceEnv = []corev1.EnvVar{
	{Name: "NVIDIA_VISIBLE_DEVICES", Value: "all"},
	{Name: "NVIDIA_DRIVER_CAPABILITIES", Value: "utility"},
}

// agentRuntimeClass is the RuntimeClass the owner named for the agent Pods,
// nil for the node's default runtime.
func agentRuntimeClass(installation *kubeneuronv1alpha1.KubeNeuron) *string {
	if name := installation.Spec.Agent.RuntimeClassName; name != "" {
		return ptr.To(name)
	}
	return nil
}

func agentVariantDaemonSet(installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot, variant agentVariant, tlsRevision ...string) *appsv1.DaemonSet {
	labels := resourceLabels(installation, strings.TrimPrefix(variant.suffix, "-"))
	objectLabels := copyStringMap(labels)
	objectLabels[AgentDaemonSetLabel] = "true"
	nodeActions := installation.Spec.Safety.NodeLevelActions
	security := &corev1.SecurityContext{Privileged: ptr.To(nodeActions)}
	agent := installation.Spec.Agent.DeepCopy()
	if !nodeActions {
		security.AllowPrivilegeEscalation = ptr.To(false)
		security.ReadOnlyRootFilesystem = ptr.To(true)
		security.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
		security.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
		agent.HostTooling = nil
		for _, adapter := range agent.Adapters {
			if adapter.HostTooling != nil {
				adapter.HostTooling.Devices = nil
			}
		}
	}
	toolingArgs, toolingEnv, toolingMounts, toolingVolumes := agentToolingWiring(*agent)
	// Not with node-level actions: there the agent is privileged, and the
	// real driver it may act through comes only from host tooling the owner
	// declared, which also arms --require-real-driver.
	if !nodeActions && agent.DeviceAccess != kubeneuronv1alpha1.DeviceAccessNone {
		toolingArgs, toolingEnv = append(toolingArgs, "--nvidia-runtime-devices"), append(toolingEnv, runtimeDeviceEnv...)
	}
	if !nodeActions && installation.Spec.Agent.HostTooling != nil {
		if endpoint := strings.TrimSpace(installation.Spec.Agent.HostTooling.DCGMEndpoint); endpoint != "" {
			toolingArgs = append(toolingArgs, "--nvidia-dcgm-endpoint="+endpoint)
		}
	}
	toolingArgs = append(toolingArgs, agentAdapterArgs(installation.Spec.Agent.Adapters)...)
	if nodeActions {
		toolingMounts = append(toolingMounts, corev1.VolumeMount{Name: "kmsg", MountPath: "/dev/kmsg", ReadOnly: true})
		toolingVolumes = append(toolingVolumes, hostPathVolume("kmsg", "/dev/kmsg", corev1.HostPathUnset))
		toolingArgs = append(toolingArgs, "--enable-node-level-actions")
	}
	if variant.journal != "" {
		// type: Directory, read-only, no subPath: the kubelet refuses to
		// start the Pod rather than create the directory, so the mount
		// never writes to the host or changes where journald stores.
		toolingMounts = append(toolingMounts, corev1.VolumeMount{Name: "journal", MountPath: journalMountRoot + variant.journal, ReadOnly: true})
		toolingVolumes = append(toolingVolumes, hostPathVolume("journal", variant.journal, corev1.HostPathDirectory))
		toolingArgs = append(toolingArgs, "--journal-dir="+journalMountRoot+variant.journal)
	}
	var affinity *corev1.Affinity
	if variant.noLabel || variant.labelIn != "" {
		// NotIn rather than DoesNotExist: it also matches a node without
		// the label, and a value outside the list leaves the node with
		// this agent instead of none.
		requirement := corev1.NodeSelectorRequirement{Key: kubeneuronv1alpha1.JournalDirLabel, Operator: corev1.NodeSelectorOpNotIn,
			Values: []string{kubeneuronv1alpha1.JournalDirVar, kubeneuronv1alpha1.JournalDirRun}}
		if variant.labelIn != "" {
			requirement = corev1.NodeSelectorRequirement{Key: kubeneuronv1alpha1.JournalDirLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{variant.labelIn}}
		}
		affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{requirement}}},
			},
		}}
	}
	agentNodes := copyStringMap(installation.Spec.Agent.NodeSelector)
	annotations := map[string]string{"kubeneuron.io/config-digest": snapshot.Digest}
	if len(tlsRevision) != 0 && tlsRevision[0] != "" {
		annotations["kubeneuron.io/tls-digest"] = tlsRevision[0]
	}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        installation.Name + variant.suffix,
			Namespace:   installation.Spec.Namespace,
			Labels:      objectLabels,
			Annotations: annotations,
		},
		Spec: appsv1.DaemonSetSpec{
			Selector:             &metav1.LabelSelector{MatchLabels: labels},
			RevisionHistoryLimit: ptr.To(int32(defaultRevisionHistoryLimit)),
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{
				Type: appsv1.RollingUpdateDaemonSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDaemonSet{
					MaxUnavailable: ptr.To(intstr.FromInt(1)),
					MaxSurge:       ptr.To(intstr.FromInt(0)),
				},
			},
			Template: corev1.PodTemplateSpec{
				// Without the config digest — the agent does not read the
				// snapshot, so rolling it on a config change buys nothing and
				// costs the fleet's detection coverage.
				//
				// The agent mounts no ConfigMap and takes no config-file flag:
				// it boots unarmed and receives its arming and profile from
				// the controller at registration. This annotation is a
				// leftover from the two-DaemonSet era, when arming really was
				// scheduling geometry. Left in place, editing one
				// GPUSignalMapping to quiet a noisy XID restarted every agent
				// in the fleet, serially at maxUnavailable 1 — on 500 nodes, a
				// multi-hour rolling blind spot walking the fleet, during
				// which each node has no kmsg watcher and no DCGM poll.
				ObjectMeta: metav1.ObjectMeta{Labels: objectLabels, Annotations: controllerPodAnnotations(annotations)},
				Spec: corev1.PodSpec{
					ServiceAccountName:            installation.Name + "-agent",
					DeprecatedServiceAccount:      installation.Name + "-agent",
					RestartPolicy:                 corev1.RestartPolicyAlways,
					TerminationGracePeriodSeconds: ptr.To(int64(defaultTerminationGrace)),
					DNSPolicy:                     corev1.DNSClusterFirst,
					SecurityContext:               &corev1.PodSecurityContext{},
					SchedulerName:                 corev1.DefaultSchedulerName,
					HostPID:                       nodeActions,
					RuntimeClassName:              agentRuntimeClass(installation),
					NodeSelector:                  agentNodes,
					Affinity:                      affinity,
					Tolerations:                   agentTolerations(installation),
					Containers: []corev1.Container{{
						Name:            "agent",
						Image:           installation.Spec.Agent.Image,
						ImagePullPolicy: defaultImagePullPolicy(installation.Spec.Agent.Image),
						Args: append([]string{
							"--controller=https://" + installation.Name + "-controller." + installation.Spec.Namespace + ".svc:8443",
							"--token-file=/var/run/secrets/kube-neuron/identity/token",
							"--tls-ca=/var/run/secrets/kube-neuron/server-ca/ca.crt",
							"--tls-cert=/var/run/secrets/kube-neuron/client-tls/tls.crt",
							"--tls-key=/var/run/secrets/kube-neuron/client-tls/tls.key",
							"--node=$(NODE_NAME)",
							"--spool=/var/lib/kube-neuron/spool.jsonl",
							"--health-listen=:9402",
							"--registration-interval=30s",
							"--registration-stale-after=90s",
							"--nvidia-observation",
							"--nvidia-controller-profile",
						}, toolingArgs...),
						Env: append(append([]corev1.EnvVar{{
							Name: "NODE_NAME",
							ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
								APIVersion: "v1",
								FieldPath:  "spec.nodeName",
							}},
						}}, toolingEnv...), telemetryEnv(installation, true)...),
						SecurityContext:          security,
						Ports:                    []corev1.ContainerPort{{Name: "health", ContainerPort: agentPort, Protocol: corev1.ProtocolTCP}},
						ReadinessProbe:           defaultReadinessHTTPProbe("/readyz", "health"),
						LivenessProbe:            defaultHTTPProbe("/livez", "health"),
						TerminationMessagePath:   corev1.TerminationMessagePathDefault,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						VolumeMounts: append([]corev1.VolumeMount{
							{Name: "state", MountPath: "/var/lib/kube-neuron"},
							{Name: "client-tls", MountPath: "/var/run/secrets/kube-neuron/client-tls", ReadOnly: true},
							{Name: "server-ca", MountPath: "/var/run/secrets/kube-neuron/server-ca", ReadOnly: true},
							{Name: "identity", MountPath: "/var/run/secrets/kube-neuron/identity", ReadOnly: true},
						}, toolingMounts...),
					}},
					Volumes: append([]corev1.Volume{
						{Name: "state", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/lib/kube-neuron", Type: hostPathType(corev1.HostPathDirectoryOrCreate)}}},
						{
							Name: "client-tls",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName:  installation.Spec.TLS.ClientSecretRef.Name,
								DefaultMode: ptr.To(int32(defaultSecretMode)),
								Items: []corev1.KeyToPath{
									{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
									{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
								},
							}},
						},
						{
							Name: "server-ca",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
								SecretName:  installation.Spec.TLS.ServerCASecretRef.Name,
								DefaultMode: ptr.To(int32(defaultSecretMode)),
								Items:       []corev1.KeyToPath{{Key: caSecretKey(installation.Spec.TLS.ServerCASecretRef), Path: "ca.crt"}},
							}},
						},
						{
							Name: "identity",
							VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
								DefaultMode: ptr.To(int32(defaultSecretMode)),
								Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
									Audience:          agentTokenAudience,
									ExpirationSeconds: ptr.To(agentTokenExpirationSeconds),
									Path:              "token",
								}}},
							}},
						},
					}, toolingVolumes...),
				},
			},
		},
	}
}

// controllerPDB guards the single controller replica. minAvailable=1 on a
// one-replica Deployment deliberately blocks voluntary node drains: evicting
// the controller mid-remediation would strand in-flight incidents, and the
// RWO SQLite claim pins it to one node anyway. Administrators drain that
// node by scaling/relocating the installation first (or deleting the Pod
// directly); this is a conscious trade against automated node maintenance.
func controllerPDB(installation *kubeneuronv1alpha1.KubeNeuron) *policyv1.PodDisruptionBudget {
	labels := resourceLabels(installation, "controller")
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      installation.Name + "-controller",
			Namespace: installation.Spec.Namespace,
			Labels:    labels,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt(1)),
			Selector:     &metav1.LabelSelector{MatchLabels: labels},
		},
	}
}

// controllerReplicas: SQLite pins one writer to one RWO volume; Postgres
// runs an elected active/standby pair.
func controllerReplicas(installation *kubeneuronv1alpha1.KubeNeuron) int32 {
	if installation.Spec.WorkflowStore.Type == "Postgres" {
		return 2
	}
	return 1
}

// controllerStrategy is Recreate for both stores.
//
// Config changes never reach here — they reload in place — so the only thing
// that rolls the controller now is a genuine spec change, chiefly an image
// upgrade. Recreate is required for that under leader election: a RollingUpdate
// waits for the new pods to become Ready before retiring the old, but only the
// leader is ever Ready, so it would deadlock and the old image would serve
// forever. Recreate deletes the old pods first, which frees the Lease so a new
// pod can win it and become Ready. The cost is a brief control-plane gap during
// an upgrade — acceptable because incidents are durable and agents retry, and
// far better than an upgrade that cannot complete at all.
func controllerStrategy(installation *kubeneuronv1alpha1.KubeNeuron) appsv1.DeploymentStrategy {
	return appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
}

// controllerPodAnnotations returns workload annotations without the
// config-digest, so an ordinary configuration change does not roll the pods.
//
// Used by both the controller Deployment and the agent DaemonSet. Neither pod
// reads the snapshot from its own spec — the controller reloads it from the
// mounted ConfigMap, the agent receives it from the controller — so for both
// of them a digest on the POD template turns every child-CR edit into a
// restart. The digest stays on the workload OBJECT, where it is useful for
// seeing which snapshot an install is on without causing a rollout.
func controllerPodAnnotations(annotations map[string]string) map[string]string {
	out := copyStringMap(annotations)
	delete(out, "kubeneuron.io/config-digest")
	if len(out) == 0 {
		// nil, not an empty map. The apiserver round-trips an empty
		// annotations map back as nil, so returning {} makes the rendered
		// object differ from the stored one on a field nobody set — a diff
		// that reports as "API defaults were overwritten" and, in a
		// reconciler that writes on any difference, is a write every tick
		// forever. Only reachable now that the agent uses this too: the
		// controller always has a config digest to strip, the agent on an
		// install with no TLS revision has nothing left.
		return nil
	}
	return out
}

func hostPathType(value corev1.HostPathType) *corev1.HostPathType { return &value }

func defaultHTTPProbe(path, port string) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
			Path:   path,
			Port:   intstr.FromString(port),
			Scheme: corev1.URISchemeHTTP,
		}},
		TimeoutSeconds:   1,
		PeriodSeconds:    10,
		SuccessThreshold: 1,
		FailureThreshold: 3,
	}
}

// controllerStartupBudget is how long the controller may take to start before
// liveness applies. This release answers liveness while it opens and migrates
// its store, so no migration counts against the budget; an earlier image
// serves nothing until its store is open, and a restart rolls a migration
// back. The budget is many times an index build on a full default volume.
const controllerStartupBudget = 30 * time.Minute

// controllerStartupProbe holds off liveness for controllerStartupBudget while
// the controller starts. It asks what liveness asks, so it changes nothing for
// an image that starts quickly.
func controllerStartupProbe() *corev1.Probe {
	probe := defaultHTTPProbe("/healthz", "http")
	probe.FailureThreshold = int32(controllerStartupBudget / (time.Duration(probe.PeriodSeconds) * time.Second))
	return probe
}

func defaultReadinessHTTPProbe(path, port string) *corev1.Probe {
	probe := defaultHTTPProbe(path, port)
	// Propagate the agent's strict stale threshold after the next probe rather
	// than keeping the Pod Ready through three consecutive stale results.
	probe.FailureThreshold = 1
	return probe
}

func defaultImagePullPolicy(image string) corev1.PullPolicy {
	name := image
	hasDigest := false
	if at := strings.LastIndex(name, "@"); at >= 0 {
		name = name[:at]
		hasDigest = true
	}
	lastSlash := strings.LastIndex(name, "/")
	lastColon := strings.LastIndex(name, ":")
	if lastColon <= lastSlash {
		if hasDigest {
			return corev1.PullIfNotPresent
		}
		return corev1.PullAlways
	}
	if name[lastColon+1:] == "latest" {
		return corev1.PullAlways
	}
	return corev1.PullIfNotPresent
}

func setOwner(scheme *runtime.Scheme, installation *kubeneuronv1alpha1.KubeNeuron, object client.Object) error {
	return controllerutil.SetControllerReference(installation, object, scheme)
}
