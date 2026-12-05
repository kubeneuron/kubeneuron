// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/pem"
	"fmt"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	vmalertrules "github.com/kubeneuron/kubeneuron/configs/vmalert"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
)

// A Managed store comes with a vmalert that evaluates the GPU recording
// rules into it, so the dashboards' kubeneuron_gpu_* series exist, and the
// alerting rules for the faults that reach KubeNeuron on NVIDIA only as
// metric alerts. Its one notifier is the controller, with the webhook token
// as a bearer header; it reaches nothing else but that store. Apache-2.0,
// referenced by digest and pulled from its publisher; --metrics-rules-image
// overrides it for a mirror.
const DefaultMetricsRulesImage = "victoriametrics/vmalert:v1.157.0@sha256:c550cfc345a1f3e130a3c78b3f5a910122448c66b3008d9a29eaa0559e9a23dd"

const (
	rulesComponent      = "metrics-rules"
	rulesPort           = 8880
	rulesKey            = "recording-rules.yaml"
	alertingKey         = "alerting-rules.yaml"
	rulesMountPath      = "/etc/vmalert"
	rulesReadyCondition = "ObservabilityRulesReady"
	// alertDetectionCondition says whether metric alerts reach the controller.
	alertDetectionCondition = "AlertDetectionConfigured"
	// vmalertWebhookPath is the notifier base; vmalert appends /api/v2/alerts.
	vmalertWebhookPath = "/api/v1/webhooks/vmalert"
	notifierTokenDir   = "/etc/vmalert-notifier/token"
	notifierCADir      = "/etc/vmalert-notifier/ca"
)

func rulesName(installation *kubeneuronv1alpha1.KubeNeuron) string {
	return installation.Name + "-" + rulesComponent
}

func (r *KubeNeuronReconciler) metricsRulesImage() string {
	if r.MetricsRulesImage != "" {
		return r.MetricsRulesImage
	}
	return DefaultMetricsRulesImage
}

// rulesCAName is the ConfigMap that holds the CA certificate of the
// controller's public TLS for vmalert. vmalert refers to it rather than to
// the TLS Secret: the kubelet of a node may read the whole of a Secret that
// a Pod on that node refers to, and that Secret holds the private key.
func rulesCAName(installation *kubeneuronv1alpha1.KubeNeuron) string {
	return rulesName(installation) + "-ca"
}

func rulesCAConfigMap(installation *kubeneuronv1alpha1.KubeNeuron, ca string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: rulesCAName(installation), Namespace: installation.Spec.Namespace, Labels: resourceLabels(installation, rulesComponent)},
		Data:       map[string]string{"ca.crt": ca},
	}
}

func rulesConfigMap(installation *kubeneuronv1alpha1.KubeNeuron) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: rulesName(installation), Namespace: installation.Spec.Namespace, Labels: resourceLabels(installation, rulesComponent)},
		Data:       map[string]string{rulesKey: vmalertrules.Recording, alertingKey: vmalertrules.Alerting},
	}
}

// notifierURL is the controller's vmalert webhook, over TLS when the
// controller's public listener serves it.
func notifierURL(installation *kubeneuronv1alpha1.KubeNeuron) string {
	scheme := "http://"
	if installation.Spec.TLS.PublicServerSecretRef != nil {
		scheme = "https://"
	}
	return scheme + installation.Name + "-controller." + installation.Spec.Namespace + ".svc:" +
		strconv.Itoa(controllerPort) + vmalertWebhookPath
}

// rulesDeployment runs vmalert. notifierCA mounts the copy of the ca.crt of
// the controller's public TLS Secret, when it has one, to verify the
// controller.
func rulesDeployment(installation *kubeneuronv1alpha1.KubeNeuron, image, rulesDigest string, notifierCA bool) *appsv1.Deployment {
	labels := resourceLabels(installation, rulesComponent)
	store := serviceURL(installation, storeName(installation), storePort)
	container := corev1.Container{
		Name:            "vmalert",
		Image:           image,
		ImagePullPolicy: defaultImagePullPolicy(image),
		Args: []string{
			"-httpListenAddr=:" + strconv.Itoa(rulesPort),
			"-rule=" + rulesMountPath + "/" + rulesKey,
			"-rule=" + rulesMountPath + "/" + alertingKey,
			"-datasource.url=" + store,
			"-remoteWrite.url=" + store,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
		},
		Ports:                    []corev1.ContainerPort{{Name: "http", ContainerPort: rulesPort, Protocol: corev1.ProtocolTCP}},
		ReadinessProbe:           defaultReadinessHTTPProbe("/health", "http"),
		LivenessProbe:            defaultHTTPProbe("/health", "http"),
		SecurityContext:          restrictedContainerSecurity(),
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "rules", MountPath: rulesMountPath, ReadOnly: true},
		},
	}
	volumes := []corev1.Volume{
		{Name: "rules", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: rulesName(installation)},
			DefaultMode:          ptr.To(corev1.ConfigMapVolumeSourceDefaultMode),
		}}},
	}
	// The token is mandatory on every installation; it is the same Secret
	// the controller checks the bearer against, read from a file so it is
	// neither in the URL nor in vmalert's flags. Without it vmalert gets no
	// notifier at all, and AlertDetectionConfigured says so.
	if ref := webhookTokenRef(installation); ref != nil {
		container.Args = append(container.Args,
			"-notifier.url="+notifierURL(installation),
			"-notifier.bearerTokenFile="+notifierTokenDir+"/token")
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "notifier-token", MountPath: notifierTokenDir, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "notifier-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  ref.Name,
			DefaultMode: ptr.To(int32(defaultSecretMode)),
			Items:       []corev1.KeyToPath{{Key: tokenSecretKey(ref), Path: "token"}},
		}}})
		if installation.Spec.TLS.PublicServerSecretRef != nil && notifierCA {
			container.Args = append(container.Args, "-notifier.tlsCAFile="+notifierCADir+"/ca.crt")
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "notifier-ca", MountPath: notifierCADir, ReadOnly: true})
			volumes = append(volumes, corev1.Volume{Name: "notifier-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: rulesCAName(installation)},
				DefaultMode:          ptr.To(corev1.ConfigMapVolumeSourceDefaultMode),
				Items:                []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
			}}})
		}
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: rulesName(installation), Namespace: installation.Spec.Namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas:                ptr.To(int32(1)),
			Selector:                &metav1.LabelSelector{MatchLabels: labels},
			RevisionHistoryLimit:    ptr.To(int32(defaultRevisionHistoryLimit)),
			ProgressDeadlineSeconds: ptr.To(int32(defaultProgressDeadline)),
			Template: corev1.PodTemplateSpec{
				// The digest rolls vmalert when the rule file changes.
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{"kubeneuron.io/config-digest": rulesDigest}},
				Spec: corev1.PodSpec{
					ServiceAccountName:           rulesName(installation),
					DeprecatedServiceAccount:     rulesName(installation),
					AutomountServiceAccountToken: ptr.To(false),
					// The kubelet of the node reads the Secrets this Pod refers to.
					Affinity:                      controllerAffinity(installation),
					RestartPolicy:                 corev1.RestartPolicyAlways,
					TerminationGracePeriodSeconds: ptr.To(int64(defaultTerminationGrace)),
					DNSPolicy:                     corev1.DNSClusterFirst,
					SecurityContext:               restrictedPodSecurity(),
					SchedulerName:                 corev1.DefaultSchedulerName,
					Containers:                    []corev1.Container{container},
					Volumes:                       volumes,
				},
			},
		},
	}
}

// rulesNetworkPolicy admits nothing and lets vmalert reach DNS, the store
// and the controller's public port.
func rulesNetworkPolicy(installation *kubeneuronv1alpha1.KubeNeuron) *networkingv1.NetworkPolicy {
	labels := resourceLabels(installation, rulesComponent)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: rulesName(installation), Namespace: installation.Spec.Namespace, Labels: labels},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: labels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{dnsEgress(), {
				To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: resourceLabels(installation, storeComponent)}}},
				Ports: []networkingv1.NetworkPolicyPort{tcpPort(storePort)},
			}, {
				To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: resourceLabels(installation, "controller")}}},
				// The controller Service sends this port to the API port
				// of a Pod; the policy matches the port after translation.
				Ports: []networkingv1.NetworkPolicyPort{tcpPort(controllerPort), tcpPort(controllerAPIPort)},
			}},
		},
	}
}

func (r *KubeNeuronReconciler) ensureRules(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (notifierCA bool, err error) {
	configMap := rulesConfigMap(installation)
	if err = r.ensureConfigMap(ctx, installation, configMap); err != nil {
		return false, fmt.Errorf("reconcile metrics rules ConfigMap: %w", err)
	}
	if err := r.ensureServiceAccount(ctx, installation, observabilityServiceAccount(installation, rulesName(installation), rulesComponent)); err != nil {
		return false, fmt.Errorf("reconcile metrics rules ServiceAccount: %w", err)
	}
	if err := r.ensureNetworkPolicy(ctx, installation, rulesNetworkPolicy(installation)); err != nil {
		return false, fmt.Errorf("reconcile metrics rules NetworkPolicy: %w", err)
	}
	ca, err := r.publicServerCA(ctx, installation)
	if err != nil {
		return false, err
	}
	digest := sha256Hex([]byte(configMap.Data[rulesKey] + "\x00" + configMap.Data[alertingKey]))
	notifierCA = ca != ""
	if notifierCA {
		if err := r.ensureConfigMap(ctx, installation, rulesCAConfigMap(installation, ca)); err != nil {
			return false, fmt.Errorf("reconcile metrics rules CA ConfigMap: %w", err)
		}
		// A new CA rolls vmalert, so it does not depend on vmalert
		// reading the file again.
		digest = sha256Hex([]byte(digest + "\x00" + ca))
	}
	if err := r.ensureDeployment(ctx, installation, rulesDeployment(installation, r.metricsRulesImage(), digest, notifierCA)); err != nil {
		return false, fmt.Errorf("reconcile metrics rules Deployment: %w", err)
	}
	// vmalert stops mounting the CA before it goes, so no Pod waits for
	// a ConfigMap that is not there.
	if !notifierCA {
		if err := r.removeOwned(ctx, installation, &corev1.ConfigMap{}, rulesCAName(installation)); err != nil {
			return false, fmt.Errorf("remove metrics rules CA ConfigMap: %w", err)
		}
	}
	return notifierCA, nil
}

func (r *KubeNeuronReconciler) removeRules(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) error {
	name := rulesName(installation)
	for _, object := range []client.Object{&appsv1.Deployment{}, &networkingv1.NetworkPolicy{}, &corev1.ServiceAccount{}, &corev1.ConfigMap{}} {
		if err := r.removeOwned(ctx, installation, object, name); err != nil {
			return fmt.Errorf("remove metrics rules: %w", err)
		}
	}
	if err := r.removeOwned(ctx, installation, &corev1.ConfigMap{}, rulesCAName(installation)); err != nil {
		return fmt.Errorf("remove metrics rules: %w", err)
	}
	return nil
}

// publicServerCA returns the certificates in the ca.crt of the controller's
// public TLS Secret for vmalert to verify the controller with, or "" when it
// has none; then vmalert trusts the system roots. Only CERTIFICATE blocks are
// copied, so a key put there by mistake does not reach the ConfigMap.
func (r *KubeNeuronReconciler) publicServerCA(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (string, error) {
	ref := installation.Spec.TLS.PublicServerSecretRef
	if ref == nil {
		return "", nil
	}
	var secret corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: installation.Spec.Namespace}, &secret)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the controller's public TLS Secret: %w", err)
	}
	return certificatesOnly(secret.Data["ca.crt"]), nil
}

// certificatesOnly returns the CERTIFICATE PEM blocks of data, or "" when it
// has none.
func certificatesOnly(data []byte) string {
	var out []byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return string(out)
		}
		if block.Type == "CERTIFICATE" {
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})...)
		}
	}
}

// firstAlertAccepted reads when the controller first accepted a metric
// alert from the installation's inventory summary. It returns nil until then,
// and when the summary cannot be read or is not the installation's.
func (r *KubeNeuronReconciler) firstAlertAccepted(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) *time.Time {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: installation.Spec.Namespace, Name: installation.Name + inventory.Suffix}
	if err := r.Get(ctx, key, &cm); err != nil || !metav1.IsControlledBy(&cm, installation) {
		return nil
	}
	at, ok := inventory.FirstAlert(cm.Data)
	if !ok {
		return nil
	}
	return &at
}

// alertDetection says whether metric alerts reach the controller: with the
// Managed store when vmalert with the alerting rules is available; with an
// External store they are the user's to run and point at the webhook, and
// the condition turns True once the controller has accepted one.
func alertDetection(installation *kubeneuronv1alpha1.KubeNeuron, rules *metav1.Condition, notifierCA bool, firstAlert *time.Time) *metav1.Condition {
	switch storeMode(installation) {
	case kubeneuronv1alpha1.IntegrationModeManaged:
		// Only the managed Collector writes into the managed store: without
		// it the rules see no series and no alert can fire.
		if collectorMode(installation) == kubeneuronv1alpha1.IntegrationModeDisabled {
			return notReady("NoCollector",
				"nothing writes metrics into the managed store: set spec.observability.collector.mode to Managed, or set spec.observability.store.mode to External (with its endpoint) or Disabled")
		}
		if webhookTokenRef(installation) == nil {
			return notReady("NotifierTokenUnavailable",
				"vmalert has no notifier: set spec.notifications.webhookToken to the Secret the controller checks the webhook bearer against")
		}
		if tls := installation.Spec.TLS.PublicServerSecretRef; tls != nil && !notifierCA {
			return notReady("NotifierCAUnavailable",
				"vmalert cannot verify the controller: add the CA certificate that signed tls.crt to Secret "+tls.Name+" under the key ca.crt")
		}
		if rules == nil || rules.Status != metav1.ConditionTrue {
			return notReady("RulesNotReady", "alert-based detection waits for the metrics rules evaluator")
		}
		return &metav1.Condition{Status: metav1.ConditionTrue, Reason: "ManagedRules",
			Message: "the managed vmalert evaluates the alerting rules and sends them to the controller"}
	case kubeneuronv1alpha1.IntegrationModeExternal:
		if firstAlert != nil {
			return &metav1.Condition{Status: metav1.ConditionTrue, Reason: "AlertReceived",
				Message: "the controller accepted its first metric alert at " + firstAlert.UTC().Format(time.RFC3339)}
		}
		return notReady("ExternalStore",
			"alert-based detection is not configured: run the alert rules against your store and point them at the controller webhook")
	default:
		return nil
	}
}
