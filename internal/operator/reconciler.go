// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
)

const (
	reconcileRetry = 30 * time.Second
	// An uninstall request is pinned to both the name and UID of the root.
	// Keep it on the PVC after orphaning so a stale reconcile cannot reattach it.
	retainedForNameAnnotation = "kubeneuron.io/retain-state-for"
	retainedForUIDAnnotation  = "kubeneuron.io/retain-state-uid"
	// pkiCheckInterval is the longest a settled installation goes without
	// re-examining its TLS material; settledRequeue may look sooner. The
	// operator renews a certificate it issued with 36 of its 90 days left, six
	// days before KubeNeuronTLSCertExpiringSoon fires, so waiting this long
	// takes little of that margin and costs nothing.
	pkiCheckInterval                 = 12 * time.Hour
	deploymentSystemAnnotationPrefix = "deployment.kubernetes.io/"
	daemonSetSystemAnnotationPrefix  = "deprecated.daemonset."
	// restartedAtAnnotation is what `kubectl rollout restart` sets on a Pod
	// template. Removing it brings back the earlier template, and a rolling
	// update then keeps the old Pods.
	restartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"
)

// KubeNeuronReconciler owns the managed runtime objects for a root
// KubeNeuron resource. It does not create ClickHouse or PostgreSQL: their
// dedicated upstream operators own lifecycle, storage, backups and upgrades.
// The metrics path is the exception, on request: spec.observability can ask
// for a Managed OpenTelemetry Collector and a Managed single-node
// VictoriaMetrics store, which this reconciler runs without backups.
type KubeNeuronReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// Recorder emits Kubernetes Events on the KubeNeuron object; nil (tests)
	// disables event emission.
	Recorder record.EventRecorder
	// eventLog stands in for standard error in tests of long Event notes.
	eventLog io.Writer
	// AllowNodeLevelActions permits installations to opt into alpha node-level actions.
	AllowNodeLevelActions bool
	// DefaultAgentAdapters are added to every installation's
	// spec.agent.adapters (the operator's --default-agent-adapters, the Helm
	// value agentAdapters). An installation entry replaces the default for
	// the same vendor.
	DefaultAgentAdapters []kubeneuronv1alpha1.AgentAdapterSpec
	// CollectorImage, MetricsStoreImage and MetricsRulesImage run a Managed
	// collector, store and the store's recording rules evaluator; empty
	// means DefaultCollectorImage, DefaultMetricsStoreImage and
	// DefaultMetricsRulesImage.
	CollectorImage    string
	MetricsStoreImage string
	MetricsRulesImage string
	// GrafanaImage runs a Managed Grafana; empty means DefaultGrafanaImage.
	GrafanaImage string
	// OperatorNamespace is where the operator runs; the collector's
	// NetworkPolicy admits the operator's pods from there. Empty admits
	// them from any namespace.
	OperatorNamespace string
	// OperatorServiceAccount is the name of the operator's ServiceAccount,
	// which the commands the operator prints bind or check. Empty means
	// kubeneuron-operator, the name before the Deployment passed it.
	OperatorServiceAccount string
	// InstallationNamespaces are the namespaces the operator manages
	// installations in (--installation-namespaces, the Helm value
	// installationNamespaces): its cache and its permissions cover these
	// only. A KubeNeuron in another namespace is marked
	// NamespaceNotPermitted and left as it is. Empty, as in tests, permits
	// every namespace.
	InstallationNamespaces []string
	// UnusableNamespaces are the installation namespaces the operator found
	// it may not work in when it started, with the reason (see
	// CheckNamespaces). Its cache leaves them out, and a KubeNeuron in one of
	// them is marked NamespaceNotPermitted and left as it is.
	UnusableNamespaces map[string]string
	// UnusableGrantNamespaces are the namespaces of grantNamespaces where
	// the operator found it may not list its Roles and RoleBindings when it
	// started, with the reason. Its cache leaves them out, and it makes no
	// grant there: CloudRecoveryAvailable says so for an installation that
	// needs one.
	UnusableGrantNamespaces map[string]string
	// DCGMExporterNamespaces are the namespaces a Managed collector's
	// dcgm-exporter is looked for in, and the only ones
	// spec.observability.collector.dcgmExporter.namespace may name
	// (--dcgm-exporter-namespaces, the Helm value dcgmExporterNamespaces).
	// The operator may read Services and Pods there only. Empty looks in
	// none.
	DCGMExporterNamespaces []string

	// longestRetry replaces reconcileRetry as the longest pause after a failed
	// pass, in tests.
	longestRetry time.Duration

	// conflicts counts each installation's reconcile passes in a row that
	// ended in a write conflict.
	conflictsMu sync.Mutex
	conflicts   map[types.NamespacedName]conflictRun

	// expiryWarnings says when each TLSMaterialExpiring Event was last sent. A
	// restarted operator sends them once more.
	expiryWarningsMu sync.Mutex
	expiryWarnings   map[expiryWarning]time.Time

	// delivery remembers, by installation, what the reads of a collector's
	// counters said (see storeDelivery). deliveryRead and deliveryNow stand
	// in for the HTTP read and the clock in tests.
	deliveryMu   sync.Mutex
	delivery     map[string]*deliveryState
	deliveryRead func(ctx context.Context, url string) ([]byte, error)
	deliveryNow  func() time.Time
}

// lastingConflictPasses is how many reconcile passes in a row may end in a
// write conflict, a second apart, before the operator logs it: by then the
// conflict is not the passing kind.
const lastingConflictPasses = 20

// event emits a Kubernetes Event when a recorder is wired.
func (r *KubeNeuronReconciler) event(installation *kubeneuronv1alpha1.KubeNeuron, eventType, reason, message string) {
	r.recordEvent(installation, eventType, reason, message, false)
}

// patchReadyWithEvent writes the message to Ready before a shortened
// Event can name that condition. A failed write still gets a warning.
func (r *KubeNeuronReconciler) patchReadyWithEvent(ctx context.Context, installation, before *kubeneuronv1alpha1.KubeNeuron, reason, message string) error {
	if len(message) <= maxEventNote {
		r.event(installation, corev1.EventTypeWarning, reason, message)
	}
	err := r.Status().Patch(ctx, installation, client.MergeFrom(before))
	if len(message) > maxEventNote {
		r.recordEvent(installation, corev1.EventTypeWarning, reason, message, err == nil)
	}
	return err
}

func (r *KubeNeuronReconciler) recordEvent(installation *kubeneuronv1alpha1.KubeNeuron, eventType, reason, message string, readyWritten bool) {
	if r.Recorder == nil {
		return
	}
	if len(message) > maxEventNote {
		// The usual logger can sample out the only copy of the command.
		out := r.eventLog
		if out == nil {
			out = os.Stderr
		}
		// Match the operator's default JSON format even when a higher
		// log level would suppress the line.
		level := "info"
		if eventType == corev1.EventTypeWarning {
			level = "warn"
		}
		err := json.NewEncoder(out).Encode(map[string]string{
			"level": level, "ts": time.Now().Format(time.RFC3339), "msg": message,
			"installation": installation.Name, "reason": reason,
		})
		if err != nil && !readyWritten {
			return
		}
	}
	r.Recorder.Event(installation, eventType, reason, eventNote(message, readyWritten))
}

// maxEventNote is the longest note events.k8s.io/v1 accepts, in bytes.
const maxEventNote = 1024

const (
	eventReadyPointer = "This message is shortened. Read the Ready condition of this KubeNeuron object before you act."
	eventLogPointer   = "This message is shortened. Read the operator log before you act."
)

func eventNote(message string, readyWritten bool) string {
	pointer := eventLogPointer
	if readyWritten {
		pointer = eventReadyPointer
	}
	return notify.Summary(message, "", pointer, maxEventNote)
}

// deniedStepNote is the note of the observe step that takes the place of a
// denied playbook: the incident records it and its notification says it, so
// that a person sees why a repair playbook only observes. message is the one
// of the NodeLevelActionsAllowed condition.
func deniedStepNote(message string) string {
	return "Node-level actions are not allowed for this installation, so this step did not run; the incident is only observed. " + message
}

// observeDeniedPlaybooks disables entire recovery paths, including disruptive
// preparation before a denied escalation. Only the in-memory config is changed.
// reason and message are those of the NodeLevelActionsAllowed condition.
func observeDeniedPlaybooks(installation string, books []kubeneuronv1alpha1.GPUPlaybook, reason, message string) {
	denied := map[string]bool{}
	parents := map[string][]string{}
	var pending []string
	for _, book := range books {
		if book.Spec.KubeNeuronRef != installation {
			continue
		}
		if failure := book.Spec.OnFailure; failure != nil {
			parents[failure.PlaybookRef] = append(parents[failure.PlaybookRef], book.Name)
		}
		for _, step := range book.Spec.Steps {
			wire, _, _ := legacyAction(step.Action)
			if playbook.IsNodeLevelAction(wire) {
				pending = append(pending, book.Name)
				break
			}
		}
	}
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		if denied[name] {
			continue
		}
		denied[name] = true
		pending = append(pending, parents[name]...)
	}
	for i := range books {
		b := &books[i]
		if b.Spec.KubeNeuronRef != installation || !denied[b.Name] {
			continue
		}
		b.Spec.OnFailure = nil
		name := "operator-permission-required"
		if reason == "InstallationOptInRequired" {
			name = "installation-opt-in-required"
		}
		b.Spec.Steps = []kubeneuronv1alpha1.PlaybookStep{{
			Name: name, Action: kubeneuronv1alpha1.ActionObserve,
			Params: map[string]string{"note": deniedStepNote(message)},
		}}
		if b.Spec.Target == kubeneuronv1alpha1.PlaybookTargetNode {
			b.Spec.Effects = []string{"node"}
		}
	}
}

// Reconcile compiles CRD configuration, publishes an immutable configuration
// snapshot, and converges the controller and agent workloads.
func (r *KubeNeuronReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var installation kubeneuronv1alpha1.KubeNeuron
	var result ctrl.Result
	err := r.Get(ctx, req.NamespacedName, &installation)
	if err == nil {
		result, err = r.reconcile(ctx, installation)
	} else {
		if apierrors.IsNotFound(err) {
			r.forgetDelivery(req.Name)
		}
		err = client.IgnoreNotFound(err)
	}
	if apierrors.IsConflict(err) {
		// Optimistic-concurrency conflicts are the normal cost of cached
		// reads with concurrent writers (kubelet status, GC, our own earlier
		// write not yet reflected in the cache). They self-heal on the next
		// pass; surfacing them as reconciler errors floods the error stream
		// on slow clusters and trips log-based test gates. One that does
		// not heal is logged once and reported on the object we read.
		if r.countConflict(req.NamespacedName, installation.UID) == lastingConflictPasses {
			ctrl.LoggerFrom(ctx).Info("reconcile passes keep ending in a write conflict",
				"installation", req.Name, "passes", lastingConflictPasses, "lastConflict", err.Error())
			if installation.UID != "" {
				r.event(&installation, corev1.EventTypeWarning, "ReconcileConflict",
					"The operator could not apply a change because of a write conflict on 20 consecutive passes. It keeps retrying. Check the operator log for the last conflict.")
			}
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	r.endConflicts(req.NamespacedName)
	return result, err
}

type conflictRun struct {
	uid    types.UID
	passes int
}

// countConflict adds a conflict to the installation's run and returns its
// length.
func (r *KubeNeuronReconciler) countConflict(key types.NamespacedName, uid types.UID) int {
	r.conflictsMu.Lock()
	defer r.conflictsMu.Unlock()
	if r.conflicts == nil {
		r.conflicts = map[types.NamespacedName]conflictRun{}
	}
	run := r.conflicts[key]
	if run.uid != uid {
		// A new installation can reuse the name between two reads.
		run = conflictRun{uid: uid}
	}
	run.passes++
	r.conflicts[key] = run
	return run.passes
}

// endConflicts ends the installation's run of conflicts.
func (r *KubeNeuronReconciler) endConflicts(key types.NamespacedName) {
	r.conflictsMu.Lock()
	defer r.conflictsMu.Unlock()
	delete(r.conflicts, key)
}

func (r *KubeNeuronReconciler) reconcile(ctx context.Context, installation kubeneuronv1alpha1.KubeNeuron) (ctrl.Result, error) {
	cleanupErr := r.continueCheckpointCleanup(ctx, &installation, time.Now())
	if cleanupErr != nil {
		cleanupErr = stepFailed("continue the clean-up of checkpoint requests and notices", cleanupErr)
		// The pass can end before it returns this one.
		ctrl.LoggerFrom(ctx).Error(cleanupErr, "the clean-up of checkpoint requests and notices did not move on")
	}
	if message := r.namespaceNotPermittedMessage(installation.Spec.Namespace); message != "" {
		result := ctrl.Result{}
		// The right is of the cluster, so the operator can still take it away.
		if checkpointCleanupRunning(&installation) {
			result.RequeueAfter = checkpointCleanupCheck
		}
		return result, r.updateNamespaceNotPermitted(ctx, &installation, message)
	}
	denied := !installation.Spec.Safety.NodeLevelActions || !r.AllowNodeLevelActions
	var reason, message string
	if denied {
		reason = "InstallationOptInRequired"
		message = "Node-level actions are off in spec.safety.nodeLevelActions on this installation. To turn them on, follow docs/install.md#allow-node-level-actions-on-a-cloud-cluster"
		if installation.Spec.Safety.NodeLevelActions {
			reason = "OperatorPermissionRequired"
			message = inventory.DiagnosticMessage(reason)
		} else if installation.Spec.Agent.HostTooling != nil {
			message = inventory.DiagnosticMessage(reason)
		}
		before := installation.DeepCopy()
		changed := meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type: "NodeLevelActionsAllowed", Status: metav1.ConditionFalse, Reason: reason,
			Message: message, ObservedGeneration: installation.Generation,
		})
		if changed {
			if err := r.Status().Patch(ctx, &installation, client.MergeFrom(before)); err != nil {
				return ctrl.Result{}, err
			}
			if installation.Spec.Safety.NodeLevelActions {
				r.event(&installation, corev1.EventTypeWarning, reason, message)
			}
		}
		installation.Spec.Safety.NodeLevelActions = false
	} else if meta.FindStatusCondition(installation.Status.Conditions, "NodeLevelActionsAllowed") != nil {
		before := installation.DeepCopy()
		meta.RemoveStatusCondition(&installation.Status.Conditions, "NodeLevelActionsAllowed")
		if err := r.Status().Patch(ctx, &installation, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}
	// The operator's default adapters join the installation's own list in
	// memory only: they are validated and rendered with it, and never
	// written back (this reconciler writes status, not spec).
	installation.Spec.Agent.Adapters = mergeAgentAdapters(r.DefaultAgentAdapters, installation.Spec.Agent.Adapters)

	policies, playbooks, mappings, maintenance, nodeConfigs, acceleratorProfiles, err := r.configuration(ctx)
	if err != nil {
		// Same rationale as the compile-failure path below: certificates expire on
		// a wall-clock deadline, so a transient failure to list child configuration
		// must not freeze leaf renewal. Renew best-effort, then report the failure.
		if _, pkiErr := r.ReconcilePKI(ctx, &installation, time.Now()); pkiErr != nil {
			r.reportTLSFailure(ctx, &installation, stepFailed("reconcile TLS material while configuration is unlistable", pkiErr))
		}
		return ctrl.Result{}, r.updateReconcileFailure(ctx, &installation, nil, err)
	}
	if denied {
		observeDeniedPlaybooks(installation.Name, playbooks, reason, message)
	}
	snapshot, err := CompileSnapshot(&installation, policies, playbooks, mappings, maintenance, nodeConfigs, acceleratorProfiles)
	if err != nil {
		// The Event is in default, where more people may read it than the
		// KubeNeuron object: the compile error can quote a value from the
		// configuration. Only the log gets the raw cause. ConfigurationValid
		// shows the object, field and advice written by the operator.
		ctrl.LoggerFrom(ctx).Error(err, "the installation's configuration does not compile")
		r.event(&installation, corev1.EventTypeWarning, "ConfigurationInvalid", configurationInvalidNote(installation.Name))
		statusErr := r.updateChildConfigurationStatuses(ctx, &installation, policies, playbooks, mappings, acceleratorProfiles, maintenance, nodeConfigs, nil, err)
		if statusErr != nil {
			statusErr = stepFailed("update child configuration statuses", statusErr)
		}
		// PKI renewal must not depend on the configuration compiling. Certificates
		// expire on a wall-clock deadline regardless of whether the latest CRD edit
		// is valid, so freezing leaf renewal behind an inert config error (e.g. a
		// RecycleNode playbook with no spec.cloud) would take fleet mTLS down over a
		// mistake that never changed anything at runtime. Renew here, best-effort,
		// and still report the configuration failure as the reconcile outcome.
		if _, pkiErr := r.ReconcilePKI(ctx, &installation, time.Now()); pkiErr != nil {
			r.reportTLSFailure(ctx, &installation, stepFailed("reconcile TLS material while configuration is invalid", pkiErr))
		}
		// The root's ConfigurationValid says why the configuration is
		// invalid; a failed child status write is not part of that answer.
		// It is returned, so the pass is retried and the cause logged.
		return ctrl.Result{RequeueAfter: reconcileRetry}, errors.Join(r.updateStatus(ctx, &installation, nil, err, false, ""), statusErr)
	}
	// A refused child status write does not stop the pass: on a server
	// without CRD validation ratcheting (Kubernetes 1.29) the API refuses
	// every write to a stored object that breaks a newer admission rule, and
	// that object must not hold back TLS renewal or the rollout of its
	// installation. The error is reported at the end of the pass, and joined
	// to the error of a later step that fails.
	childStatusErr := r.updateChildConfigurationStatuses(ctx, &installation, policies, playbooks, mappings, acceleratorProfiles, maintenance, nodeConfigs, snapshot, nil)
	if childStatusErr != nil {
		childStatusErr = stepFailed("update child configuration statuses", childStatusErr)
	}
	fail := func(stepErr error) (ctrl.Result, error) {
		return ctrl.Result{}, errors.Join(r.updateReconcileFailure(ctx, &installation, snapshot, stepErr), childStatusErr)
	}

	if err := r.targetNamespaceExists(ctx, &installation); err != nil {
		return fail(err)
	}

	// TLS material is settled before anything that mounts it is created or
	// rolled. Nothing renewed certificates before this existed, so an
	// installation stopped authenticating about a year after it was made.
	pkiResult, err := r.ReconcilePKI(ctx, &installation, time.Now())
	if err != nil {
		return fail(stepFailed("reconcile TLS material", err))
	}

	if err := r.startCheckpointCleanup(ctx, &installation, time.Now()); err != nil {
		return fail(stepFailed("start the clean-up of checkpoint requests and notices", err))
	}
	// The controller must not load a switch-off without a word on what to
	// clean up. Any other configuration is published whatever happens to the
	// summary.
	summaryErr := r.ensureInventorySummary(ctx, &installation)
	if summaryErr != nil {
		summaryErr = stepFailed("reconcile inventory summary", summaryErr)
		if checkpointCleanupRunning(&installation) {
			return fail(errors.Join(summaryErr, cleanupErr))
		}
	}
	if err := r.ensureConfigMap(ctx, &installation, runtimeConfigMap(&installation, snapshot)); err != nil {
		return fail(stepFailed("reconcile runtime ConfigMap", err))
	}
	if err := r.ensureConfigMap(ctx, &installation, playbooksConfigMap(&installation, snapshot)); err != nil {
		return fail(stepFailed("reconcile playbooks ConfigMap", err))
	}
	if err := r.ensureAutoscalerStatusAccess(ctx, &installation); err != nil {
		return fail(stepFailed("reconcile autoscaler status access", err))
	}
	if err := r.ensureAgentAuthAccess(ctx, &installation); err != nil {
		return fail(stepFailed("reconcile agent authentication access", err))
	}
	if err := errors.Join(summaryErr, cleanupErr); err != nil {
		return fail(err)
	}
	if err := r.ensureRuntimeConfigAccess(ctx, &installation); err != nil {
		return fail(stepFailed("reconcile runtime configuration access", err))
	}
	if err := r.ensureServiceAccount(ctx, &installation, controllerServiceAccount(&installation)); err != nil {
		return fail(stepFailed("reconcile controller ServiceAccount", err))
	}
	if err := r.ensureServiceAccount(ctx, &installation, agentServiceAccount(&installation)); err != nil {
		return fail(stepFailed("reconcile agent ServiceAccount", err))
	}
	missingRoles, err := r.ensureControllerAccess(ctx, &installation)
	if err != nil {
		return fail(stepFailed("reconcile controller access", err))
	}
	if err := r.setLegacyControllerRole(ctx, &installation, len(missingRoles) == 0); err != nil {
		return fail(stepFailed("record the legacy controller role", err))
	}
	if err := r.ensureNodeEventsAccess(ctx, &installation); err != nil {
		return fail(stepFailed("reconcile controller node-event access", err))
	}
	if err := r.ensureService(ctx, &installation, controllerService(&installation)); err != nil {
		return fail(stepFailed("reconcile controller Service", err))
	}
	if installation.Spec.WorkflowStore.Type == "SQLite" {
		// Postgres installations have no state PVC: the database owns
		// durability and the controller becomes stateless.
		claim, err := controllerPVC(&installation)
		if err != nil {
			return fail(stepFailed("render controller PersistentVolumeClaim", err))
		}
		if err := r.ensurePersistentVolumeClaim(ctx, &installation, claim); err != nil {
			return fail(stepFailed("reconcile controller PersistentVolumeClaim", err))
		}
	}
	deployment, err := controllerDeployment(&installation, snapshot, pkiResult.Revisions.Controller)
	if err != nil {
		return fail(stepFailed("render controller Deployment", err))
	}
	replaced, err := r.replaceDeployment(ctx, &installation, deployment)
	if err != nil {
		return fail(stepFailed("reconcile controller Deployment", err))
	}
	r.reportIncidentRetention(&installation, replaced, deployment)
	for _, agents := range agentDaemonSets(&installation, snapshot, pkiResult.Revisions.Agent) {
		if err := r.ensureDaemonSet(ctx, &installation, agents); err != nil {
			return fail(stepFailed("reconcile agent DaemonSet "+agents.Name, err))
		}
	}
	// Remove the agent DaemonSets this configuration does not run: the
	// journal variants once the journal is off or node-level actions are on,
	// and the "-agent-detect" companion of the two-DaemonSet era, whose
	// arming is now controller-served data. Only objects owned by this
	// installation are removed.
	for _, name := range retiredAgentDaemonSets(&installation, snapshot) {
		if err := r.removeOwnedDaemonSet(ctx, &installation, name); err != nil {
			return fail(stepFailed("remove agent DaemonSet "+name, err))
		}
	}
	if err := r.ensurePDB(ctx, &installation, controllerPDB(&installation)); err != nil {
		return fail(stepFailed("reconcile controller PodDisruptionBudget", err))
	}
	observability, err := r.reconcileObservability(ctx, &installation)
	if err != nil {
		return fail(stepFailed("reconcile observability", err))
	}

	ready, readinessMessage, err := r.runtimeReady(ctx, &installation)
	if err != nil {
		return fail(stepFailed("check runtime readiness", err))
	}
	if len(missingRoles) > 0 {
		ready, readinessMessage = false, missingControllerClusterRolesMessage(missingRoles)
	}
	if !ready && len(pkiResult.Unsigned) > 0 {
		readinessMessage = withUnsignedLeaves(readinessMessage, pkiResult.Unsigned)
	}
	if childStatusErr != nil {
		return ctrl.Result{}, r.updateReconcileFailure(ctx, &installation, snapshot, childStatusErr)
	}
	changed := snapshot.Digest != installation.Status.ConfigDigest
	if err := r.updateStatus(ctx, &installation, snapshot, nil, ready, readinessMessage, observability...); err != nil {
		return ctrl.Result{}, err
	}
	if changed && installation.Status.ConfigDigest == snapshot.Digest {
		r.event(&installation, corev1.EventTypeNormal, "SnapshotPublished",
			"configuration snapshot "+snapshot.Digest+" compiled and rolling out")
	}
	if !ready {
		return ctrl.Result{RequeueAfter: reconcileRetry}, nil
	}
	return ctrl.Result{RequeueAfter: settledRequeue(&installation)}, nil
}

// withUnsignedLeaves points from the Ready message to the condition that says
// what to do about the leaf Secrets the operator does not replace. A pod that
// never becomes ready does not tell that its certificate is the reason.
func withUnsignedLeaves(message string, secrets []string) string {
	if message == "" {
		message = runtimeUnavailableMessage
	}
	return fmt.Sprintf("%s. The condition %s says what to do about Secret %s",
		strings.TrimSuffix(message, "."), tlsMaterialValidCondition, strings.Join(secrets, " and Secret "))
}

func settledRequeue(installation *kubeneuronv1alpha1.KubeNeuron) time.Duration {
	// A time limit is running.
	if checkpointCleanupRunning(installation) {
		return checkpointCleanupCheck
	}
	// Nothing tells the operator that a store it does not run stopped
	// accepting metrics.
	if deliveryWatched(installation) {
		return min(deliveryLookPeriod, dcgmRediscoveryPeriod, pkiCheckInterval, 3*inventory.Interval)
	}
	// Nothing tells the operator that dcgm-exporter pods came or went: look
	// again, so the collector's targets follow the GPU nodes.
	if dcgmScrapeEnabled(installation) {
		return min(dcgmRediscoveryPeriod, pkiCheckInterval, 3*inventory.Interval)
	}
	// Certificate expiry is a deadline, not an event: nothing in the cluster
	// changes when material gets closer to being unusable. A settled
	// installation therefore still has to wake up and look, or renewal would
	// never fire and the whole point of issuing the material would be lost.
	return min(pkiCheckInterval, 3*inventory.Interval)
}

func (r *KubeNeuronReconciler) configuration(ctx context.Context) (
	[]kubeneuronv1alpha1.GPURemediationPolicy,
	[]kubeneuronv1alpha1.GPUPlaybook,
	[]kubeneuronv1alpha1.GPUSignalMapping,
	[]kubeneuronv1alpha1.GPUMaintenanceWindow,
	[]kubeneuronv1alpha1.GPUNodeConfig,
	[]kubeneuronv1alpha1.AcceleratorRuntimeProfile,
	error,
) {
	var policies kubeneuronv1alpha1.GPURemediationPolicyList
	if err := r.List(ctx, &policies); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list GPURemediationPolicy resources", err)
	}
	var playbooks kubeneuronv1alpha1.GPUPlaybookList
	if err := r.List(ctx, &playbooks); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list GPUPlaybook resources", err)
	}
	var mappings kubeneuronv1alpha1.GPUSignalMappingList
	if err := r.List(ctx, &mappings); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list GPUSignalMapping resources", err)
	}
	var maintenance kubeneuronv1alpha1.GPUMaintenanceWindowList
	if err := r.List(ctx, &maintenance); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list GPUMaintenanceWindow resources", err)
	}
	var nodeConfigs kubeneuronv1alpha1.GPUNodeConfigList
	if err := r.List(ctx, &nodeConfigs); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list GPUNodeConfig resources", err)
	}
	var acceleratorProfiles kubeneuronv1alpha1.AcceleratorRuntimeProfileList
	if err := r.List(ctx, &acceleratorProfiles); err != nil {
		return nil, nil, nil, nil, nil, nil, stepFailed("list AcceleratorRuntimeProfile resources", err)
	}
	return policies.Items, playbooks.Items, mappings.Items, maintenance.Items, nodeConfigs.Items, acceleratorProfiles.Items, nil
}

func (r *KubeNeuronReconciler) targetNamespaceExists(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) error {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var namespace corev1.Namespace
	if err := reader.Get(ctx, types.NamespacedName{Name: installation.Spec.Namespace}, &namespace); err != nil {
		if apierrors.IsNotFound(err) {
			return ownedf("target namespace %q does not exist; create it outside the KubeNeuron operator", installation.Spec.Namespace)
		}
		return stepFailed(fmt.Sprintf("get target namespace %q", installation.Spec.Namespace), err)
	}
	if namespace.DeletionTimestamp != nil || namespace.Status.Phase == corev1.NamespaceTerminating {
		return ownedf("target namespace %q is terminating", installation.Spec.Namespace)
	}
	return nil
}

func (r *KubeNeuronReconciler) runtimeReady(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (bool, string, error) {
	if installation.Spec.WorkflowStore.Type == "SQLite" {
		if ready, message, err := r.sqliteClaimReady(ctx, installation); !ready || err != nil {
			return ready, message, err
		}
	}
	return r.workloadsReady(ctx, installation)
}

// sqliteClaimReady checks the state PVC that only SQLite installations own.
func (r *KubeNeuronReconciler) sqliteClaimReady(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (bool, string, error) {
	var claim corev1.PersistentVolumeClaim
	if err := r.Get(ctx, types.NamespacedName{Name: installation.Name + "-controller-state", Namespace: installation.Spec.Namespace}, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "controller persistent volume claim not found", nil
		}
		return false, "controller persistent volume claim could not be read", err
	}
	if ready, message := managedObjectReady(installation, &claim, "controller persistent volume claim"); !ready {
		return false, message, nil
	}
	if claim.Status.Phase != corev1.ClaimBound {
		return false, fmt.Sprintf("controller persistent volume claim is %s, not Bound", claim.Status.Phase), nil
	}
	wantedStorage, err := sqliteStorageQuantity(installation.Spec.WorkflowStore)
	if err != nil {
		return false, "controller persistent volume claim has an invalid storage request", err
	}
	requestedStorage, ok := claim.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok || requestedStorage.Cmp(wantedStorage) < 0 {
		return false, "controller persistent volume claim does not contain the requested storage size", nil
	}
	capacity, ok := claim.Status.Capacity[corev1.ResourceStorage]
	if !ok || capacity.Cmp(requestedStorage) < 0 {
		return false, "controller persistent volume claim resize is not complete", nil
	}
	for _, condition := range claim.Status.Conditions {
		if condition.Status != corev1.ConditionFalse {
			return false, fmt.Sprintf("controller persistent volume claim has active %s condition", condition.Type), nil
		}
	}
	if status := claim.Status.AllocatedResourceStatuses[corev1.ResourceStorage]; status != "" {
		return false, fmt.Sprintf("controller persistent volume claim resize status is %s", status), nil
	}
	return true, "", nil
}

// workloadsReady checks the controller Deployment and agent DaemonSet.
func (r *KubeNeuronReconciler) workloadsReady(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron) (bool, string, error) {
	var deployment appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: installation.Name + "-controller", Namespace: installation.Spec.Namespace}, &deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "controller deployment not found", nil
		}
		return false, "controller deployment could not be read", err
	}
	if ready, message := managedObjectReady(installation, &deployment, "controller deployment"); !ready {
		return false, message, nil
	}
	if deployment.Status.ObservedGeneration < deployment.Generation {
		return false, "controller deployment has not observed its current generation", nil
	}
	if ready, message, err := r.controllerReplicasReady(ctx, installation, &deployment, time.Now()); !ready || err != nil {
		return false, message, err
	}
	// Every agent DaemonSet must be fully available. A journal variant may
	// have no node to run on; the fleet as a whole must have one agent.
	desiredFleet := int32(0)
	for _, wanted := range agentDaemonSets(installation, &Snapshot{}) {
		var agents appsv1.DaemonSet
		if err := r.Get(ctx, types.NamespacedName{Name: wanted.Name, Namespace: installation.Spec.Namespace}, &agents); err != nil {
			if apierrors.IsNotFound(err) {
				return false, "agent daemonset " + wanted.Name + " not found", nil
			}
			return false, "agent daemonset " + wanted.Name + " could not be read", err
		}
		if ready, message := managedObjectReady(installation, &agents, "agent daemonset "+wanted.Name); !ready {
			return false, message, nil
		}
		if agents.Status.ObservedGeneration < agents.Generation {
			return false, "agent daemonset " + wanted.Name + " has not observed its current generation", nil
		}
		desiredAgents := agents.Status.DesiredNumberScheduled
		desiredFleet += desiredAgents
		if agents.Status.UpdatedNumberScheduled != desiredAgents ||
			agents.Status.CurrentNumberScheduled != desiredAgents ||
			agents.Status.NumberAvailable != desiredAgents ||
			agents.Status.NumberUnavailable != 0 ||
			agents.Status.NumberMisscheduled != 0 {
			return false, r.agentsNotAvailable(ctx, &agents), nil
		}
	}
	if desiredFleet == 0 {
		return false, "agent daemonset has no desired pods", nil
	}

	return true, "runtime is available", nil
}

func managedObjectReady(installation *kubeneuronv1alpha1.KubeNeuron, object client.Object, description string) (bool, string) {
	if object.GetDeletionTimestamp() != nil {
		return false, description + " is terminating"
	}
	if !metav1.IsControlledBy(object, installation) {
		return false, description + " is not controlled by this KubeNeuron installation"
	}
	return true, ""
}

// runtimeUnavailableMessage is the message of Ready=False when nothing more
// exact is known.
const runtimeUnavailableMessage = "controller or agents are not yet available"

func (r *KubeNeuronReconciler) updateStatus(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, snapshot *Snapshot, validationErr error, runtimeReady bool, runtimeMessage string, observability ...observabilityCondition) error {
	before := installation.DeepCopy()
	installation.Status.ObservedGeneration = installation.Generation
	r.setInventoryConditions(ctx, installation, installation.Spec.Safety.NodeLevelActions)
	if visibility := meta.FindStatusCondition(installation.Status.Conditions, "GPUVisibility"); visibility != nil && visibility.Reason == "HostToolingNotConfigured" {
		if previous := meta.FindStatusCondition(before.Status.Conditions, "GPUVisibility"); previous == nil || previous.Reason != visibility.Reason {
			r.event(installation, corev1.EventTypeWarning, visibility.Reason, visibility.Message)
		}
	}
	recovery := cloudRecoveryCondition(installation)
	if status, message := r.grantNotPermitted(installation); message != "" {
		recovery.Status, recovery.Reason, recovery.Message = status, namespaceNotPermitted, message
	}
	meta.SetStatusCondition(&installation.Status.Conditions, recovery)
	kernelLog := metav1.Condition{
		Type: "KernelLogSource", ObservedGeneration: installation.Generation,
		Status: metav1.ConditionFalse, Reason: "KernelLogNotMounted",
		Message: "The agent has no host kernel log. NVIDIA XID codes are unavailable unless DCGM field 230 is readable. AMD kernel ring timeouts and PCIe errors are unavailable.",
	}
	switch {
	case installation.Spec.Safety.NodeLevelActions:
		kernelLog.Status = metav1.ConditionUnknown
		kernelLog.Reason = "KernelLogAccessUnverified"
		kernelLog.Message = "The agent mounts /dev/kmsg. The operator has no confirmation that the agent can read it."
	case journalMounted(installation):
		kernelLog.Status = metav1.ConditionUnknown
		kernelLog.Reason = "JournalAccessUnverified"
		kernelLog.Message = "The agent reads kernel entries from the node's systemd journal on accelerator nodes with a recognised OS image. The operator has no confirmation that the agent can read it. kubeneuronctl health shows each node's kernel log source and, when it is unavailable, why: disabled, os-image-not-recognized, journal-mount-failed, journal-unreadable or kernel-log-unavailable."
	default:
		kernelLog.Reason = "KernelLogDisabled"
		kernelLog.Message = "spec.agent.kernelLog.journal.enabled is false. " + kernelLog.Message
	}
	meta.SetStatusCondition(&installation.Status.Conditions, kernelLog)
	if validationErr != nil {
		meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type:               "ConfigurationValid",
			Status:             metav1.ConditionFalse,
			Reason:             "ValidationFailed",
			Message:            compileFailureText(validationErr),
			ObservedGeneration: installation.Generation,
			LastTransitionTime: metav1.Now(),
		})
		meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "ConfigurationInvalid",
			Message:            "runtime resources are not updated until configuration is valid",
			ObservedGeneration: installation.Generation,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		installation.Status.ConfigDigest = snapshot.Digest
		installation.Status.RuntimeConfigMap = installation.Name + RuntimeConfigSuffix
		installation.Status.PlaybooksConfigMap = installation.Name + PlaybooksConfigSuffix
		meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type:               "ConfigurationValid",
			Status:             metav1.ConditionTrue,
			Reason:             "Compiled",
			Message:            "custom resources compiled into an immutable runtime snapshot",
			ObservedGeneration: installation.Generation,
			LastTransitionTime: metav1.Now(),
		})
		setTLSMaterialCondition(installation, nil)
		meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type:               "DependenciesConfigured",
			Status:             metav1.ConditionTrue,
			Reason:             "ReferencesValidated",
			Message:            "external dependencies are declared; their upstream operators own readiness",
			ObservedGeneration: installation.Generation,
			LastTransitionTime: metav1.Now(),
		})
		meta.SetStatusCondition(&installation.Status.Conditions, storeRetentionCondition(installation))
		meta.SetStatusCondition(&installation.Status.Conditions, notificationChannelsCondition(installation))
		if signIn, ok := signInCondition(installation); ok {
			meta.SetStatusCondition(&installation.Status.Conditions, signIn)
		} else {
			meta.RemoveStatusCondition(&installation.Status.Conditions, "SignInActive")
		}
		status := metav1.ConditionFalse
		reason := "RuntimeUnavailable"
		message := runtimeMessage
		if message == "" {
			message = runtimeUnavailableMessage
		}
		if runtimeReady {
			status = metav1.ConditionTrue
			reason = "RuntimeAvailable"
		}
		applyObservabilityConditions(installation, observability)
		meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             status,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: installation.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}
	if reflect.DeepEqual(before.Status, installation.Status) {
		return nil
	}
	return r.Status().Patch(ctx, installation, client.MergeFrom(before))
}

// tlsMaterialValidCondition is False while the TLS material needs a person:
// with the reason CARotationRequired from setTLSMaterialCondition, or with
// LeafNotSignedByCA from setLeavesNotSigned.
const (
	tlsMaterialValidCondition = "TLSMaterialValid"
	caRotationRequiredReason  = "CARotationRequired"
)

// setTLSMaterialCondition raises TLSMaterialValid=False when the failure is a
// CA that needs rotating, and clears it otherwise.
//
// It is its own condition because it is the one reconcile failure a human must
// act on, and the action is a documented procedure rather than a bug report.
// It also blocks EVERYTHING — no ConfigMap, Deployment or DaemonSet converges
// while it stands — for up to maxRenewalLead before the certificate actually
// expires. That is deliberate: replacing a trust root in place leaves a fleet
// that cannot mutually authenticate. But "Ready=False, reason
// ReconciliationFailed" is indistinguishable from a transient apiserver blip,
// so an operator could watch configuration changes silently fail to land for
// weeks with nothing to alert on.
func setTLSMaterialCondition(installation *kubeneuronv1alpha1.KubeNeuron, reconcileErr error) {
	var caErr *CARotationRequiredError
	if !errors.As(reconcileErr, &caErr) {
		// Clearing it is only honest when the PKI was actually reconciled.
		//
		// Two paths above call this with an unrelated error — a failure to list
		// child configuration, an invalid compile — after renewing TLS material
		// best-effort. Removing the condition there would flap the one signal
		// that exists to be alerted on: red, then absent for one pass on an
		// apiserver blip, then red again. A non-nil error that is not a CA
		// rotation says nothing about the CA, so leave whatever the last
		// PKI-bearing pass concluded.
		// Another reason is ReconcilePKI's, which clears it itself.
		current := meta.FindStatusCondition(installation.Status.Conditions, tlsMaterialValidCondition)
		if reconcileErr == nil && current != nil && current.Reason == caRotationRequiredReason {
			meta.RemoveStatusCondition(&installation.Status.Conditions, tlsMaterialValidCondition)
		}
		return
	}
	advice := caErr.Advice
	if advice == "" {
		// hack/tls-rotate.sh does not take the material the operator issued,
		// so the expand/activate/retire procedure is no way out here.
		advice = "Nothing else in this installation converges until new CAs are issued. " +
			`Issue new CAs as docs/operations.md describes in "Issuing new CAs".`
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               tlsMaterialValidCondition,
		Status:             metav1.ConditionFalse,
		Reason:             caRotationRequiredReason,
		Message:            fmt.Sprintf("%s: %s. %s", caErr.Secret, caErr.Reason, advice),
		ObservedGeneration: installation.Generation,
		LastTransitionTime: metav1.Now(),
	})
}

func (r *KubeNeuronReconciler) updateReconcileFailure(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	snapshot *Snapshot,
	reconcileErr error,
) error {
	if apierrors.IsConflict(reconcileErr) {
		// A transient write conflict is not an installation failure: the
		// next pass retries with a fresh read. Flipping Ready/Configured
		// here would churn status on every busy cluster.
		return reconcileErr
	}
	// Ready names the failed step. A long Event points to Ready or
	// the operator log. The returned error carries the underlying
	// client or webhook text to the log separately.
	message := reconcileFailureText(reconcileErr)
	before := installation.DeepCopy()
	installation.Status.ObservedGeneration = installation.Generation
	configurationStatus := metav1.ConditionUnknown
	configurationReason := "ConfigurationReadFailed"
	configurationMessage := "configuration could not be read and compiled"
	if snapshot != nil {
		configurationStatus = metav1.ConditionTrue
		configurationReason = "Compiled"
		configurationMessage = "custom resources compiled successfully; runtime reconciliation failed"
	}
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               "ConfigurationValid",
		Status:             configurationStatus,
		Reason:             configurationReason,
		Message:            configurationMessage,
		ObservedGeneration: installation.Generation,
		LastTransitionTime: metav1.Now(),
	})
	meta.SetStatusCondition(&installation.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             "ReconciliationFailed",
		Message:            message,
		ObservedGeneration: installation.Generation,
		LastTransitionTime: metav1.Now(),
	})

	// A CA that needs rotating gets its own condition, because it is the one
	// reconcile failure a human must act on and the action is a documented
	// procedure rather than a bug report.
	//
	// It also blocks EVERYTHING — no ConfigMap, Deployment or DaemonSet
	// converges while it stands — for up to maxRenewalLead before the CA
	// actually expires. That is deliberate (a trust root replaced in place
	// leaves a fleet that cannot mutually authenticate), but "Ready=False,
	// reason ReconciliationFailed" is indistinguishable from a transient
	// apiserver blip, so an operator could watch configuration changes
	// silently not land for weeks. Naming it makes it alertable.
	setTLSMaterialCondition(installation, reconcileErr)

	if reflect.DeepEqual(before.Status, installation.Status) {
		r.event(installation, corev1.EventTypeWarning, "ReconcileFailed", message)
		return reconcileErr
	}
	if statusErr := r.patchReadyWithEvent(ctx, installation, before, "ReconcileFailed", message); statusErr != nil {
		return errors.Join(reconcileErr, fmt.Errorf("update KubeNeuron failure status: %w", statusErr))
	}
	return reconcileErr
}

// reportTLSFailure reports a failure to settle the TLS material in a pass that
// ends with another error. A write conflict is no failure: the next pass reads
// again.
func (r *KubeNeuronReconciler) reportTLSFailure(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, err error) {
	if apierrors.IsConflict(err) {
		return
	}
	ctrl.LoggerFrom(ctx).Error(err, "the TLS material could not be settled")
	r.event(installation, corev1.EventTypeWarning, "ReconcileFailed", reconcileFailureText(err))
}

// installationCompileFailed is the Ready message of a child configuration
// object while the installation it joins does not compile. The compile error
// can be about another object, so it stays on the root's ConfigurationValid
// condition, which readers of a child are not assumed to have.
const installationCompileFailed = "the configuration of the KubeNeuron installation named in spec.kubeNeuronRef did not compile; its ConfigurationValid condition says why"

// updateChildConfigurationStatuses makes child CR status a projection of the
// same compilation result used to produce the runtime snapshot. It never
// reports stale success for a new child generation: a failed installation
// compilation marks every participating playbook and policy invalid until a
// complete snapshot can be compiled again. AcceleratorRuntimeProfile status
// means only that its desired contract was compiled; it never claims runtime
// observation freshness or remediation eligibility.
func (r *KubeNeuronReconciler) updateChildConfigurationStatuses(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	policies []kubeneuronv1alpha1.GPURemediationPolicy,
	playbooks []kubeneuronv1alpha1.GPUPlaybook,
	mappings []kubeneuronv1alpha1.GPUSignalMapping,
	acceleratorProfiles []kubeneuronv1alpha1.AcceleratorRuntimeProfile,
	maintenance []kubeneuronv1alpha1.GPUMaintenanceWindow,
	nodeConfigs []kubeneuronv1alpha1.GPUNodeConfig,
	snapshot *Snapshot,
	validationErr error,
) error {
	var books map[string]*playbook.Playbook
	if validationErr == nil {
		var err error
		books, err = compilePlaybookIndex(installation, playbooks)
		if err != nil {
			return fmt.Errorf("rebuild compiled playbook index for status: %w", err)
		}
	}

	// One refused status write does not hold back the others: on a server
	// without CRD validation ratcheting (Kubernetes 1.29) the API refuses every
	// write to a stored object that breaks a newer admission rule, the status
	// write included. Each object is attempted and the errors are returned
	// together, so the pass is still retried and the cause logged.
	var errs []error
	for i := range playbooks {
		book := &playbooks[i]
		if book.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateGPUPlaybookStatus(ctx, book, snapshot, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	profileNames := make(map[string]bool, len(acceleratorProfiles))
	for _, profile := range acceleratorProfiles {
		if profile.Spec.KubeNeuronRef == installation.Name {
			profileNames[profile.Name] = true
		}
	}
	for i := range policies {
		policy := &policies[i]
		if policy.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateGPURemediationPolicyStatus(ctx, installation, policy, books, profileNames, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range acceleratorProfiles {
		profile := &acceleratorProfiles[i]
		if profile.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateAcceleratorRuntimeProfileStatus(ctx, profile, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range mappings {
		mapping := &mappings[i]
		if mapping.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateGPUSignalMappingStatus(ctx, installation, mapping, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	// The two kinds below compile into the snapshot and can fail the whole
	// installation, and until now neither ever received a status.
	//
	// Both have a Conditions array in their CRD that nothing wrote. The cost
	// is not cosmetic: a GPUMaintenanceWindow that fails to compile — a
	// nodeSelector spelled with matchExpressions, which admission accepts —
	// leaves the live windows.yaml unchanged, so automation is NOT paused
	// while a technician works the row, and remediation cordons, drains and
	// reboots nodes somebody is physically handling. Meanwhile the status
	// signal pointed at the wrong objects entirely: three innocent siblings
	// went Ready=False with CompilationFailed and the window that caused it
	// looked clean.
	//
	// The same shape applies to GPUNodeConfig{paused: true}, the per-node
	// "leave this node alone" switch.
	for i := range maintenance {
		window := &maintenance[i]
		if window.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateGPUMaintenanceWindowStatus(ctx, installation, window, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range nodeConfigs {
		nodeConfig := &nodeConfigs[i]
		if nodeConfig.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		if err := r.updateGPUNodeConfigStatus(ctx, installation, nodeConfig, validationErr); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// updateGPUMaintenanceWindowStatus publishes whether a window actually reached
// the runtime. A window an operator can see in kubectl but that never landed is
// the one failure in this controller where "looks applied" and "is applied"
// diverge silently, and the divergence is only visible during the outage the
// window was opened for.
func (r *KubeNeuronReconciler) updateGPUMaintenanceWindowStatus(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	window *kubeneuronv1alpha1.GPUMaintenanceWindow,
	validationErr error,
) error {
	before := window.DeepCopy()
	window.Status.ObservedGeneration = window.Generation
	condition := metav1.Condition{
		Type:               "Ready",
		ObservedGeneration: window.Generation,
		LastTransitionTime: metav1.Now(),
	}
	if _, err := compileMaintenanceWindows(installation.Name,
		[]kubeneuronv1alpha1.GPUMaintenanceWindow{*window}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "maintenance window did not compile", "window", window.Name)
		// This window is the one that cannot compile. Say so HERE, on the
		// object an operator would look at, rather than only on the root.
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionFalse, "CompilationFailed", compileFailureText(err)
	} else if validationErr != nil {
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionFalse, "CompilationFailed", installationCompileFailed
	} else {
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionTrue, "Compiled", "maintenance window compiled into the immutable runtime snapshot"
	}
	meta.SetStatusCondition(&window.Status.Conditions, condition)
	if reflect.DeepEqual(before.Status, window.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, window, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update GPUMaintenanceWindow %q status: %w", window.Name, err)
	}
	return nil
}

// updateGPUNodeConfigStatus is the same contract for the per-node switch.
func (r *KubeNeuronReconciler) updateGPUNodeConfigStatus(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	nodeConfig *kubeneuronv1alpha1.GPUNodeConfig,
	validationErr error,
) error {
	before := nodeConfig.DeepCopy()
	nodeConfig.Status.ObservedGeneration = nodeConfig.Generation
	condition := metav1.Condition{
		Type:               "Ready",
		ObservedGeneration: nodeConfig.Generation,
		LastTransitionTime: metav1.Now(),
	}
	if _, err := compileNodeConfigs(installation.Name,
		[]kubeneuronv1alpha1.GPUNodeConfig{*nodeConfig}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "node configuration did not compile", "nodeConfig", nodeConfig.Name)
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionFalse, "CompilationFailed", compileFailureText(err)
	} else if validationErr != nil {
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionFalse, "CompilationFailed", installationCompileFailed
	} else {
		condition.Status, condition.Reason, condition.Message =
			metav1.ConditionTrue, "Compiled", "node configuration compiled into the immutable runtime snapshot"
	}
	meta.SetStatusCondition(&nodeConfig.Status.Conditions, condition)
	if reflect.DeepEqual(before.Status, nodeConfig.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, nodeConfig, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update GPUNodeConfig %q status: %w", nodeConfig.Name, err)
	}
	return nil
}

// updateGPUSignalMappingStatus publishes whether a selected mapping joined the
// immutable runtime snapshot — the same generation-bound Ready contract the
// other child configuration kinds have had since they became consumable. A
// selected-but-invalid mapping already fails the whole installation closed;
// this is the positive half, so an operator (or a harness) can wait on the
// mapping itself instead of inferring from the root.
func (r *KubeNeuronReconciler) updateGPUSignalMappingStatus(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	mapping *kubeneuronv1alpha1.GPUSignalMapping,
	validationErr error,
) error {
	before := mapping.DeepCopy()
	mapping.Status.ObservedGeneration = mapping.Generation
	if validationErr != nil {
		mapping.Status.Digest = ""
		meta.SetStatusCondition(&mapping.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "CompilationFailed",
			Message:            installationCompileFailed,
			ObservedGeneration: mapping.Generation,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		data, err := compileSignalMappings(installation.Name, []kubeneuronv1alpha1.GPUSignalMapping{*mapping})
		if err != nil {
			return fmt.Errorf("compile GPUSignalMapping %q for status: %w", mapping.Name, err)
		}
		mapping.Status.Digest = sha256Hex(data)
		meta.SetStatusCondition(&mapping.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Compiled",
			Message:            "signal mapping compiled into the immutable runtime snapshot",
			ObservedGeneration: mapping.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}
	if reflect.DeepEqual(before.Status, mapping.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, mapping, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update GPUSignalMapping %q status: %w", mapping.Name, err)
	}
	return nil
}

func (r *KubeNeuronReconciler) updateGPUPlaybookStatus(
	ctx context.Context,
	book *kubeneuronv1alpha1.GPUPlaybook,
	snapshot *Snapshot,
	validationErr error,
) error {
	before := book.DeepCopy()
	book.Status.ObservedGeneration = book.Generation
	if validationErr != nil {
		book.Status.Digest = ""
		meta.SetStatusCondition(&book.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "CompilationFailed",
			Message:            installationCompileFailed,
			ObservedGeneration: book.Generation,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		data, ok := snapshot.Playbooks[book.Name+".yaml"]
		if !ok {
			return fmt.Errorf("playbook %q was compiled but is absent from the snapshot", book.Name)
		}
		book.Status.Digest = sha256Hex(data)
		meta.SetStatusCondition(&book.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Compiled",
			Message:            "playbook compiled into the immutable runtime snapshot",
			ObservedGeneration: book.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}
	meta.SetStatusCondition(&book.Status.Conditions, paramsReadCondition(book))
	if reflect.DeepEqual(before.Status, book.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, book, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update GPUPlaybook %q status: %w", book.Name, err)
	}
	return nil
}

// paramsReadCondition reports the params of the playbook's steps that their
// actions do not read. They are a warning, not a compilation failure: a
// playbook written before the params were checked still compiles and runs, and
// the condition says what in it has no effect. It is computed from the spec
// alone, so it reads the same on every pass, whether or not the installation
// compiles.
func paramsReadCondition(book *kubeneuronv1alpha1.GPUPlaybook) metav1.Condition {
	var warnings []string
	for _, step := range book.Spec.Steps {
		def, ok := action.ByPlaybookAction(step.Action)
		if !ok {
			continue
		}
		for _, name := range def.UnreadParams(step.Params) {
			warnings = append(warnings, playbook.UnreadParam{Step: step.Name, Action: string(step.Action), Param: name}.String())
		}
	}
	condition := metav1.Condition{
		Type:               "ParamsRead",
		Status:             metav1.ConditionTrue,
		Reason:             "AllParamsRead",
		Message:            "every step param is read by its action",
		ObservedGeneration: book.Generation,
		LastTransitionTime: metav1.Now(),
	}
	if len(warnings) > 0 {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "UnreadParams"
		condition.Message = strings.Join(warnings, "\n")
	}
	return condition
}

func (r *KubeNeuronReconciler) updateGPURemediationPolicyStatus(
	ctx context.Context,
	installation *kubeneuronv1alpha1.KubeNeuron,
	policy *kubeneuronv1alpha1.GPURemediationPolicy,
	books map[string]*playbook.Playbook,
	profileNames map[string]bool,
	validationErr error,
) error {
	before := policy.DeepCopy()
	setProfileReferencesCondition(policy, profileNames)
	policy.Status.ObservedGeneration = policy.Generation
	if validationErr != nil {
		policy.Status.ResolvedPlaybook = ""
		policy.Status.Digest = ""
		policy.Status.Mode = ""
		policy.Status.EffectiveMode = ""
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "CompilationFailed",
			Message:            installationCompileFailed,
			ObservedGeneration: policy.Generation,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		compiled, err := compilePolicies(installation, []kubeneuronv1alpha1.GPURemediationPolicy{*policy}, books)
		if err != nil {
			return fmt.Errorf("compile GPURemediationPolicy %q for status: %w", policy.Name, err)
		}
		data, err := yaml.Marshal(compiled[0])
		if err != nil {
			return fmt.Errorf("marshal GPURemediationPolicy %q for status digest: %w", policy.Name, err)
		}
		policy.Status.ResolvedPlaybook = policy.Spec.PlaybookRef
		policy.Status.Digest = sha256Hex(data)
		policy.Status.Mode = policyModeName(compiled[0].Mode)
		policy.Status.EffectiveMode = effectivePolicyMode(installation, compiled[0].Mode)
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Resolved",
			Message:            "policy resolved to an immutable compiled playbook",
			ObservedGeneration: policy.Generation,
			LastTransitionTime: metav1.Now(),
		})
		setAutomaticReplacementCondition(policy, compiled[0].Mode)
	}
	if reflect.DeepEqual(before.Status, policy.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, policy, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update GPURemediationPolicy %q status: %w", policy.Name, err)
	}
	return nil
}

// updateAcceleratorRuntimeProfileStatus records only whether the desired
// contract joined a coherent immutable snapshot. It deliberately does not
// represent agent report freshness, detected hardware, or remediation
// eligibility; those are controller-time observations.
func (r *KubeNeuronReconciler) updateAcceleratorRuntimeProfileStatus(
	ctx context.Context,
	profile *kubeneuronv1alpha1.AcceleratorRuntimeProfile,
	validationErr error,
) error {
	before := profile.DeepCopy()
	profile.Status.ObservedGeneration = profile.Generation
	if validationErr != nil {
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "CompilationFailed",
			Message:            installationCompileFailed,
			ObservedGeneration: profile.Generation,
			LastTransitionTime: metav1.Now(),
		})
	} else {
		meta.SetStatusCondition(&profile.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Compiled",
			Message:            "accelerator runtime profile compiled into the immutable runtime snapshot",
			ObservedGeneration: profile.Generation,
			LastTransitionTime: metav1.Now(),
		})
	}
	if reflect.DeepEqual(before.Status, profile.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, profile, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("update AcceleratorRuntimeProfile %q status: %w", profile.Name, err)
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (r *KubeNeuronReconciler) ensureConfigMap(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *corev1.ConfigMap) error {
	actual := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "ConfigMap"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Data = copyStringMap(wanted.Data)
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func (r *KubeNeuronReconciler) ensureServiceAccount(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *corev1.ServiceAccount) error {
	actual := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "ServiceAccount"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		// Merge annotations rather than replace: the IRSA role annotation comes
		// from the CR, but a cluster tool may have added its own that must
		// survive a reconcile.
		if len(wanted.Annotations) != 0 {
			if actual.Annotations == nil {
				actual.Annotations = map[string]string{}
			}
			for k, v := range wanted.Annotations {
				actual.Annotations[k] = v
			}
		}
		actual.AutomountServiceAccountToken = wanted.AutomountServiceAccountToken
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func (r *KubeNeuronReconciler) ensureClusterRoleBinding(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *rbacv1.ClusterRoleBinding) error {
	actual := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "ClusterRoleBinding"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.RoleRef = wanted.RoleRef
		actual.Subjects = append([]rbacv1.Subject(nil), wanted.Subjects...)
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func (r *KubeNeuronReconciler) ensureService(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *corev1.Service) error {
	actual := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "Service"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Spec.Selector = copyStringMap(wanted.Spec.Selector)
		actual.Spec.Ports = append([]corev1.ServicePort(nil), wanted.Spec.Ports...)
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func (r *KubeNeuronReconciler) ensurePersistentVolumeClaim(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *corev1.PersistentVolumeClaim) error {
	actual := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if actual.DeletionTimestamp != nil {
			return fmt.Errorf("PVC %s is being deleted; cannot retain or adopt its state", actual.Name)
		}
		retainedName := actual.Annotations[retainedForNameAnnotation]
		retainedUID := actual.Annotations[retainedForUIDAnnotation]
		retained := retainedName == installation.Name && retainedUID != ""
		// Only a deliberately retained, completely orphaned claim may be
		// adopted by a replacement root of the same name. Other existing
		// volumes still require the ordinary ownership check.
		if !retained || len(actual.OwnerReferences) != 0 {
			if err := ensureControlledBy(installation, actual, "PersistentVolumeClaim"); err != nil {
				return err
			}
		}
		if retained && retainedUID == string(installation.UID) {
			if len(actual.OwnerReferences) > 1 {
				return fmt.Errorf("refusing to retain PVC %s with additional owners", actual.Name)
			}
			actual.OwnerReferences = nil
			return nil
		}
		actual.Labels = copyStringMap(wanted.Labels)
		if actual.ResourceVersion == "" {
			actual.Spec = *wanted.Spec.DeepCopy()
			actual.Annotations = copyStringMap(wanted.Annotations)
		} else {
			wantedIntent := wanted.Annotations[storageClassIntentAnnotation]
			if recordedIntent, ok := actual.Annotations[storageClassIntentAnnotation]; ok && recordedIntent != wantedIntent {
				return fmt.Errorf(
					"spec.workflowStore.sqlite.storageClassName is immutable: recorded intent %q, requested intent %q",
					recordedIntent,
					wantedIntent,
				)
			}
			if err := reconcilePersistentVolumeClaimSpec(actual, wanted); err != nil {
				return err
			}
			if actual.Annotations == nil {
				actual.Annotations = make(map[string]string)
			}
			actual.Annotations[storageClassIntentAnnotation] = wantedIntent
		}
		delete(actual.Annotations, retainedForNameAnnotation)
		delete(actual.Annotations, retainedForUIDAnnotation)
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func reconcilePersistentVolumeClaimSpec(actual, wanted *corev1.PersistentVolumeClaim) error {
	if !reflect.DeepEqual(actual.Spec.AccessModes, wanted.Spec.AccessModes) {
		return fmt.Errorf("PersistentVolumeClaim %s/%s access modes are immutable", actual.Namespace, actual.Name)
	}
	if !reflect.DeepEqual(actual.Spec.VolumeMode, wanted.Spec.VolumeMode) {
		return fmt.Errorf("PersistentVolumeClaim %s/%s volumeMode is immutable", actual.Namespace, actual.Name)
	}
	if wanted.Spec.StorageClassName != nil &&
		(actual.Spec.StorageClassName == nil || *actual.Spec.StorageClassName != *wanted.Spec.StorageClassName) {
		return fmt.Errorf("PersistentVolumeClaim %s/%s storageClassName is immutable", actual.Namespace, actual.Name)
	}

	current, ok := actual.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return fmt.Errorf("PersistentVolumeClaim %s/%s has no storage request", actual.Namespace, actual.Name)
	}
	wantedSize, ok := wanted.Spec.Resources.Requests[corev1.ResourceStorage]
	if !ok {
		return fmt.Errorf("desired PersistentVolumeClaim %s/%s has no storage request", wanted.Namespace, wanted.Name)
	}
	switch wantedSize.Cmp(current) {
	case -1:
		return fmt.Errorf(
			"spec.workflowStore.sqlite.size cannot decrease existing PersistentVolumeClaim %s/%s from %s to %s",
			actual.Namespace,
			actual.Name,
			current.String(),
			wantedSize.String(),
		)
	case 1:
		actual.Spec.Resources.Requests[corev1.ResourceStorage] = wantedSize
	}
	return nil
}

func (r *KubeNeuronReconciler) ensureDeployment(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *appsv1.Deployment) error {
	_, err := r.replaceDeployment(ctx, installation, wanted)
	return err
}

// replaceDeployment applies wanted and returns the Deployment it replaced, as
// read for the write, or nil when it created one. The write is conditional on
// that read, so a success means nothing changed the Deployment in between.
func (r *KubeNeuronReconciler) replaceDeployment(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *appsv1.Deployment) (*appsv1.Deployment, error) {
	actual := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	var replaced *appsv1.Deployment
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "Deployment"); err != nil {
			return err
		}
		if actual.ResourceVersion != "" {
			replaced = actual.DeepCopy()
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Annotations = annotationsPreservingPrefixes(actual.Annotations, wanted.Annotations, deploymentSystemAnnotationPrefix)
		restartedAt, restarted := actual.Spec.Template.Annotations[restartedAtAnnotation]
		actual.Spec = *wanted.Spec.DeepCopy()
		if restarted {
			metav1.SetMetaDataAnnotation(&actual.Spec.Template.ObjectMeta, restartedAtAnnotation, restartedAt)
		}
		return setOwner(r.Scheme, installation, actual)
	})
	if err != nil {
		return nil, err
	}
	return replaced, nil
}

// reportIncidentRetention records an Event when the controller Deployment
// changes the incidents window it passes, a first window and a removed one
// included: the controller deletes by it from its next retention pass, and a
// deletion cannot be undone.
func (r *KubeNeuronReconciler) reportIncidentRetention(installation *kubeneuronv1alpha1.KubeNeuron, replaced, applied *appsv1.Deployment) {
	before, after := passedIncidentRetention(replaced), passedIncidentRetention(applied)
	if before == after {
		return
	}
	eventType, message := incidentRetentionChange(before, after)
	r.event(installation, eventType, "IncidentRetentionChanged", message)
}

func (r *KubeNeuronReconciler) ensureDaemonSet(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *appsv1.DaemonSet) error {
	actual := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "DaemonSet"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Annotations = annotationsPreservingPrefixes(actual.Annotations, wanted.Annotations, daemonSetSystemAnnotationPrefix)
		restartedAt, restarted := actual.Spec.Template.Annotations[restartedAtAnnotation]
		actual.Spec = *wanted.Spec.DeepCopy()
		if restarted {
			metav1.SetMetaDataAnnotation(&actual.Spec.Template.ObjectMeta, restartedAtAnnotation, restartedAt)
		}
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

// removeOwnedDaemonSet deletes a DaemonSet this installation controls, and
// only then: an unowned object with the same name is reported, never deleted.
// Absence is success. Like removeOwned, it does not see a DaemonSet without
// the managed-by label.
func (r *KubeNeuronReconciler) removeOwnedDaemonSet(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, name string) error {
	var actual appsv1.DaemonSet
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: installation.Spec.Namespace}, &actual)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(&actual, installation) {
		return ownedf("DaemonSet %s exists but is not controlled by this installation; refusing to delete it", name)
	}
	return client.IgnoreNotFound(r.Delete(ctx, &actual))
}

func (r *KubeNeuronReconciler) ensurePDB(ctx context.Context, installation *kubeneuronv1alpha1.KubeNeuron, wanted *policyv1.PodDisruptionBudget) error {
	actual := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: wanted.Name, Namespace: wanted.Namespace}}
	_, err := r.createOrUpdate(ctx, actual, func() error {
		if err := ensureControlledBy(installation, actual, "PodDisruptionBudget"); err != nil {
			return err
		}
		actual.Labels = copyStringMap(wanted.Labels)
		actual.Spec = *wanted.Spec.DeepCopy()
		return setOwner(r.Scheme, installation, actual)
	})
	return err
}

func annotationsPreservingPrefixes(actual, wanted map[string]string, prefixes ...string) map[string]string {
	result := copyStringMap(wanted)
	for key, value := range actual {
		for _, prefix := range prefixes {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			if result == nil {
				result = make(map[string]string)
			}
			result[key] = value
			break
		}
	}
	return result
}

func ensureControlledBy(installation *kubeneuronv1alpha1.KubeNeuron, object client.Object, kind string) error {
	if object.GetResourceVersion() == "" || metav1.IsControlledBy(object, installation) {
		return nil
	}
	name := object.GetName()
	if object.GetNamespace() != "" {
		name = object.GetNamespace() + "/" + name
	}
	return ownedf("%s %q already exists and is not controlled by KubeNeuron %q", kind, name, installation.Name)
}

func (r *KubeNeuronReconciler) mapConfigurationToKubeNeuron(_ context.Context, object client.Object) []reconcile.Request {
	var kubeNeuronRef string
	switch value := object.(type) {
	case *kubeneuronv1alpha1.GPURemediationPolicy:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	case *kubeneuronv1alpha1.GPUPlaybook:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	case *kubeneuronv1alpha1.GPUSignalMapping:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	case *kubeneuronv1alpha1.GPUMaintenanceWindow:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	case *kubeneuronv1alpha1.GPUNodeConfig:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	case *kubeneuronv1alpha1.AcceleratorRuntimeProfile:
		kubeNeuronRef = value.Spec.KubeNeuronRef
	}
	if kubeNeuronRef == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: kubeNeuronRef}}}
}

// retries paces the passes after a failed one. The library would let the pause
// grow to 1000 seconds, but a pass also ends what a time limit ends: the right
// to patch Pods after checkpoint coordination is switched off.
func (r *KubeNeuronReconciler) retries() workqueue.TypedRateLimiter[reconcile.Request] {
	longest := reconcileRetry
	if r.longestRetry > 0 {
		longest = r.longestRetry
	}
	return workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Millisecond, longest)
}

// SetupWithManager registers the root reconciler and maps configuration CR
// changes back to the referenced KubeNeuron installation.
//
// Secrets, cluster roles and their bindings are not watched (see
// UncachedObjects): a TLS Secret deleted or replaced, by cert-manager for
// example, is seen at the next reconcile, at the latest at the periodic one.
func (r *KubeNeuronReconciler) SetupWithManager(mgr ctrl.Manager) error {
	watches := ctrl.NewControllerManagedBy(mgr).For(&kubeneuronv1alpha1.KubeNeuron{}).
		WithOptions(controller.Options{RateLimiter: r.retries()})
	// With no namespace to work in, nothing of a namespace is watched: an
	// informer there could not list, and an empty cache namespace list would
	// be the whole cluster.
	if r.watchesNamespaces() {
		for _, object := range ownedObjects() {
			watches = watches.Owns(object)
		}
	}
	for _, object := range configurationObjects() {
		watches = watches.Watches(object, handler.EnqueueRequestsFromMapFunc(r.mapConfigurationToKubeNeuron))
	}
	return watches.Complete(r)
}

// configurationObjects are the kinds that name an installation in
// spec.kubeNeuronRef; a change to one reconciles that installation.
func configurationObjects() []client.Object {
	return []client.Object{
		&kubeneuronv1alpha1.GPURemediationPolicy{}, &kubeneuronv1alpha1.GPUPlaybook{}, &kubeneuronv1alpha1.GPUSignalMapping{},
		&kubeneuronv1alpha1.GPUMaintenanceWindow{}, &kubeneuronv1alpha1.GPUNodeConfig{}, &kubeneuronv1alpha1.AcceleratorRuntimeProfile{},
	}
}

var _ reconcile.Reconciler = (*KubeNeuronReconciler)(nil)

// The operator can establish configuration presence, not live per-node repair
// policy, identity, permissions or replacement capacity. Never turn configured
// credentials into an affirmative recovery capability claim.
func cloudRecoveryCondition(installation *kubeneuronv1alpha1.KubeNeuron) metav1.Condition {
	condition := metav1.Condition{
		Type: "CloudRecoveryAvailable", Status: metav1.ConditionUnknown,
		Reason:             "EligibilityNotEstablished",
		Message:            "cloud provider configured; per-node identity, permissions, repair policy and replacement strategy must pass runtime eligibility checks",
		ObservedGeneration: installation.Generation, LastTransitionTime: metav1.Now(),
	}
	if installation.Spec.Cloud == nil || installation.Spec.Cloud.Provider == "" {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "ProviderNotConfigured"
		condition.Message = "cloud recovery unavailable: spec.cloud.provider is not configured; detection and incident reporting remain enabled"
	}
	if installation.Spec.Cloud != nil && installation.Spec.Cloud.Provider == "azure" {
		// AKS auto-repair cannot be turned off; say which mode that leaves.
		condition.Reason = "NotReadyOnlyRepair"
		condition.Message = "experimental, not validated on accelerator hardware; start in DryRun: AKS node auto-repair is always on and acts on NotReady nodes, so cloud recovery runs only on nodes that stay Ready with no recent auto-repair event; each node must still pass runtime eligibility checks"
	}
	if installation.Spec.Cloud != nil && installation.Spec.Cloud.Provider == "gcp" {
		condition.Reason = "NotReadyOnlyRepair"
		condition.Message = "experimental, not validated on accelerator hardware; start in DryRun: GKE node auto-repair acts on nodes that are not Ready, so cloud recovery runs only on Ready nodes with no GKE operation running on their node pool; Autopilot is observe-only; each node must still pass runtime eligibility checks"
	}
	if installation.Labels["kubeneuron.io/policy-pack"] == "cloud" {
		condition.Message += ". The default cloud pack supports observation and dry-run; live replacement requires an eligible provider with add-first support."
	}
	return condition
}

// setAutomaticReplacementCondition shows on an Automatic policy, before any
// incident, whether it can replace a node without approval at all: only on
// nodes of the profiles it lists, and only when the fault is located on the
// node. Other modes carry no such condition.
func setAutomaticReplacementCondition(policy *kubeneuronv1alpha1.GPURemediationPolicy, mode recoverymode.Mode) {
	const conditionType = "AutomaticReplacement"
	if mode.Effective() != recoverymode.Automatic || policy.Spec.Automatic == nil {
		meta.RemoveStatusCondition(&policy.Status.Conditions, conditionType)
		return
	}
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             metav1.ConditionFalse,
		Reason:             "NoQualifiedProfiles",
		Message:            "spec.automatic.qualifiedProfiles lists no node profile: every replacement waits for approval",
		ObservedGeneration: policy.Generation,
		LastTransitionTime: metav1.Now(),
	}
	if profiles := policy.Spec.Automatic.QualifiedProfiles; len(profiles) > 0 {
		condition.Status, condition.Reason = metav1.ConditionTrue, "QualifiedProfilesListed"
		condition.Message = "replaces without approval only nodes of the listed profiles (" + strings.Join(profiles, ", ") +
			") when the fault is located on the node; anything else waits for approval"
	}
	meta.SetStatusCondition(&policy.Status.Conditions, condition)
}

// setProfileReferencesCondition checks names independently of whether any
// particular node matches the profile selector.
func setProfileReferencesCondition(policy *kubeneuronv1alpha1.GPURemediationPolicy, names map[string]bool) {
	const key = "QualifiedProfilesResolved"
	auto := policy.Spec.Automatic
	if policy.Spec.Mode != "Automatic" || auto == nil || len(auto.QualifiedProfiles) == 0 {
		meta.RemoveStatusCondition(&policy.Status.Conditions, key)
		return
	}
	var missing []string
	for _, name := range auto.QualifiedProfiles {
		if !names[name] {
			missing = append(missing, name)
		}
	}
	condition := metav1.Condition{Type: key, Status: metav1.ConditionTrue, Reason: "ProfilesFound", Message: "All listed AcceleratorRuntimeProfile objects exist for this installation.", ObservedGeneration: policy.Generation}
	if len(missing) > 0 {
		condition.Status, condition.Reason = metav1.ConditionFalse, "MissingQualifiedProfiles"
		condition.Message = "Missing AcceleratorRuntimeProfile references: " + strings.Join(missing, ", ") + ". Create the profiles or correct spec.automatic.qualifiedProfiles."
	}
	meta.SetStatusCondition(&policy.Status.Conditions, condition)
}
