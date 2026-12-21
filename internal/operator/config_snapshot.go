// SPDX-License-Identifier: Apache-2.0

// Package operator compiles KubeNeuron custom resources into the immutable
// runtime configuration consumed by the current controller during migration.
package operator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	"github.com/kubeneuron/kubeneuron/internal/action"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/interruption"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	RuntimeConfigSuffix   = "-runtime"
	PlaybooksConfigSuffix = "-playbooks"
)

// Snapshot is the deterministic, operator-generated controller input. The
// config maps are immutable from the controller's perspective; a new digest
// creates a rollout rather than relying on in-process file reloads.
type Snapshot struct {
	PoliciesYAML []byte
	// WindowsYAML is the compiled maintenance-window set (may be an empty
	// document when no window selects the installation).
	WindowsYAML []byte
	// MappingsYAML is the compiled signal-override set.
	MappingsYAML []byte
	// NodeConfigsYAML is the compiled per-node configuration set.
	NodeConfigsYAML []byte
	Playbooks       map[string][]byte
	Digest          string
}

// CompileSnapshot validates the CRD configuration and turns the subset that
// the current controller understands into its legacy file format. Features
// without an execution implementation are rejected rather than ignored.
func CompileSnapshot(
	installation *kubeneuronv1alpha1.KubeNeuron,
	policies []kubeneuronv1alpha1.GPURemediationPolicy,
	playbooks []kubeneuronv1alpha1.GPUPlaybook,
	mappings []kubeneuronv1alpha1.GPUSignalMapping,
	maintenance []kubeneuronv1alpha1.GPUMaintenanceWindow,
	nodeConfigs []kubeneuronv1alpha1.GPUNodeConfig,
	acceleratorProfileSets ...[]kubeneuronv1alpha1.AcceleratorRuntimeProfile,
) (*Snapshot, error) {
	if err := validateInstallation(installation); err != nil {
		return nil, err
	}
	if len(acceleratorProfileSets) > 1 {
		return nil, invalidConfigf("at most one accelerator runtime profile set may be compiled")
	}
	var acceleratorProfiles []kubeneuronv1alpha1.AcceleratorRuntimeProfile
	if len(acceleratorProfileSets) == 1 {
		acceleratorProfiles = acceleratorProfileSets[0]
	}

	books, err := compilePlaybookIndex(installation, playbooks)
	if err != nil {
		return nil, err
	}
	if err := validateCloudCapabilities(installation, policies, playbooks); err != nil {
		return nil, err
	}

	compiledPolicies, err := compilePolicies(installation, policies, books)
	if err != nil {
		return nil, err
	}
	compiledAcceleratorProfiles, err := compileAcceleratorRuntimeProfiles(installation.Name, acceleratorProfiles)
	if err != nil {
		return nil, err
	}

	flapWindow, err := configDuration(installation.Spec.Safety.FlapWindow, "24h")
	if err != nil {
		return nil, configAt(err, "spec.safety.flapWindow")
	}
	quietWindow, err := configDuration(installation.Spec.Safety.VerifyQuietWindow, "10m")
	if err != nil {
		return nil, configAt(err, "spec.safety.verifyQuietWindow")
	}
	approvalTTL, err := configDuration(installation.Spec.Approvals.TTL, "12h")
	if err != nil {
		return nil, configAt(err, "spec.approvals.ttl")
	}
	checkpoint, err := checkpointCoordination(installation.Spec.Safety.CheckpointCoordination)
	if err != nil {
		return nil, err
	}
	impactPreview, err := impactPreview(installation.Spec.Safety.ImpactPreview)
	if err != nil {
		return nil, err
	}

	// Dry-run is the default and stays on for every mode except Enabled,
	// which validateRuntimeSupport has already confined to the declared
	// destructive-execution nodes.
	cfg := config.Config{
		Safety: config.Safety{
			NodeLevelActions:          installation.Spec.Safety.NodeLevelActions,
			DryRun:                    effectiveExecutionMode(installation.Spec.Safety) != kubeneuronv1alpha1.ExecutionModeEnabled,
			MaxConcurrentRemediations: effectivePositive(installation.Spec.Safety.MaxConcurrentRemediations, 2),
			MaxConcurrentReboots:      effectivePositive(installation.Spec.Safety.MaxConcurrentReboots, 1),
			Flap: config.Flap{
				Count:  effectivePositive(installation.Spec.Safety.FlapCount, 3),
				Window: flapWindow,
			},
			VerifyQuietWindow:                quietWindow,
			QuiesceForbidResetWhenPresent:    quiesceForbiddenHolders(installation.Spec.Safety.Quiesce),
			DestructiveExecutionNodeSelector: destructiveNodeSelector(installation.Spec.Safety),
			TaintDegradedNodes:               degradedNodeTaint(installation.Spec.Safety.TaintDegradedNodes),
			CheckpointCoordination:           checkpoint,
			TopologyClassifier:               topologyClassifier(installation.Spec.Safety.TopologyClassifier),
			AcceleratorHealth:                acceleratorHealth(installation.Spec.Safety.AcceleratorHealth),
			ImpactPreview:                    impactPreview,
		},
		Approvals: config.Approvals{
			Channels: append([]string(nil), installation.Spec.Approvals.Channels...),
			TTL:      approvalTTL,
		},
		Policies:            compiledPolicies,
		AcceleratorProfiles: compiledAcceleratorProfiles,
		AgentJournal:        agentJournal(installation),
	}
	if value := installation.Spec.ManualRecoveryBaseline; value != "" {
		d, err := configDuration(value, "")
		if err != nil {
			return nil, configAt(err, "manualRecoveryBaseline")
		}
		cfg.ManualRecoveryBaseline = &d
	}
	if rates := installation.Spec.RecoveryCostRates; rates != nil {
		cfg.RecoveryCostRates = &config.CostRates{Currency: rates.Currency, PerDeviceHour: map[string]float64{}}
		for resource, value := range rates.PerDeviceHour {
			rate, err := strconv.ParseFloat(string(value), 64)
			if err != nil {
				return nil, configAt(err, "recoveryCostRates.perDeviceHour[%q]", resource)
			}
			cfg.RecoveryCostRates.PerDeviceHour[resource] = rate
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, configAt(configurationRule(err), "compiled policies")
	}

	policiesYAML, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, configAt(err, "policies")
	}
	windowsYAML, err := compileMaintenanceWindows(installation.Name, maintenance)
	if err != nil {
		return nil, err
	}
	mappingsYAML, err := compileSignalMappings(installation.Name, mappings)
	if err != nil {
		return nil, err
	}
	nodeConfigsYAML, err := compileNodeConfigs(installation.Name, nodeConfigs)
	if err != nil {
		return nil, err
	}

	output := &Snapshot{
		PoliciesYAML:    policiesYAML,
		WindowsYAML:     windowsYAML,
		MappingsYAML:    mappingsYAML,
		NodeConfigsYAML: nodeConfigsYAML,
		Playbooks:       make(map[string][]byte, len(books)),
	}
	bookNames := make([]string, 0, len(books))
	for name := range books {
		bookNames = append(bookNames, name)
	}
	sort.Strings(bookNames)
	for _, name := range bookNames {
		data, err := yaml.Marshal(books[name])
		if err != nil {
			return nil, configAt(err, "playbook %q", name)
		}
		output.Playbooks[name+".yaml"] = data
	}

	h := sha256.New()
	_, _ = h.Write(output.PoliciesYAML)
	_, _ = h.Write(output.WindowsYAML)
	_, _ = h.Write(output.MappingsYAML)
	_, _ = h.Write(output.NodeConfigsYAML)
	for _, name := range bookNames {
		_, _ = h.Write([]byte(name))
		_, _ = h.Write(output.Playbooks[name+".yaml"])
	}
	output.Digest = hex.EncodeToString(h.Sum(nil))
	return output, nil
}

// compileMaintenanceWindows validates the windows selecting this
// installation and serializes them for the controller. Only the implemented
// subset is accepted: matchLabels selectors and pauseAutomation=true;
// everything else fails closed.
func compileMaintenanceWindows(installationName string, maintenance []kubeneuronv1alpha1.GPUMaintenanceWindow) ([]byte, error) {
	var windows []config.MaintenanceWindow
	for i := range maintenance {
		w := &maintenance[i]
		if w.Spec.KubeNeuronRef != installationName {
			continue
		}
		if w.Spec.StartsAt == nil || w.Spec.EndsAt == nil {
			return nil, invalidConfigf("maintenance window %q: startsAt and endsAt are required", w.Name)
		}
		if !w.Spec.StartsAt.Time.Before(w.Spec.EndsAt.Time) {
			return nil, invalidConfigf("maintenance window %q: startsAt must be before endsAt", w.Name)
		}
		if !w.Spec.PauseAutomation {
			return nil, invalidConfigf("maintenance window %q: pauseAutomation false has no runtime meaning; omit the window instead", w.Name)
		}
		if len(w.Spec.NodeSelector.MatchExpressions) > 0 {
			return nil, invalidConfigf("maintenance window %q: nodeSelector.matchExpressions is not supported by the current runtime; use matchLabels", w.Name)
		}
		windows = append(windows, config.MaintenanceWindow{
			Name:        w.Name,
			StartsAt:    w.Spec.StartsAt.UTC(),
			EndsAt:      w.Spec.EndsAt.UTC(),
			MatchLabels: w.Spec.NodeSelector.MatchLabels,
		})
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].Name < windows[j].Name })
	data, err := yaml.Marshal(struct {
		Windows []config.MaintenanceWindow `yaml:"windows"`
	}{Windows: windows})
	if err != nil {
		return nil, configAt(err, "maintenance windows")
	}
	return data, nil
}

// validateCloudCapabilities fails a compile closed when a playbook uses a cloud
// primitive the configured provider does not declare. It is the compile-time
// half of the fail-closed boundary: a provider that cannot reinitialize an
// instance in place must not admit a RecycleNode playbook, rather than the
// controller discovering the gap in the middle of an incident.
//
// The capability axis is provider-side: the required primitive comes from the
// action registry, and whether the provider has it comes from that provider's
// own declaration (pkg/cloud), queried by name without any credentials.
// Without a configured provider, keep the snapshot usable for detection and
// incident reporting. The controller's cloud eligibility gate holds before
// cordon/drain and exposes recovery as unavailable. A named but unknown or
// incapable provider remains a configuration error.
//
// Only playbooks an incident can run are checked: those a policy of the
// installation names, and the onFailure escalations they lead to. An
// incident starts only from a policy, so a playbook no policy reaches, such
// as the cloud pack's optional recycle ladder, never runs and does not make
// the installation invalid.
func validateCloudCapabilities(installation *kubeneuronv1alpha1.KubeNeuron, policies []kubeneuronv1alpha1.GPURemediationPolicy, playbooks []kubeneuronv1alpha1.GPUPlaybook) error {
	byName := make(map[string]*kubeneuronv1alpha1.GPUPlaybook, len(playbooks))
	for i := range playbooks {
		if playbooks[i].Spec.KubeNeuronRef == installation.Name {
			byName[playbooks[i].Name] = &playbooks[i]
		}
	}
	reachable := map[string]bool{}
	for i := range policies {
		if policies[i].Spec.KubeNeuronRef != installation.Name {
			continue
		}
		// The escalation graph is acyclic (compilePlaybookIndex), and
		// reachable stops a walk at a playbook already seen.
		for name := policies[i].Spec.PlaybookRef; name != "" && !reachable[name]; {
			reachable[name] = true
			pb := byName[name]
			if pb == nil || pb.Spec.OnFailure == nil {
				break
			}
			name = pb.Spec.OnFailure.PlaybookRef
		}
	}
	cloudSpec := installation.Spec.Cloud
	providerConfigured := cloudSpec != nil && cloudSpec.Provider != ""
	var caps cloud.Capabilities
	var known bool
	if providerConfigured {
		caps, known = cloud.DeclaredCapabilities(cloudSpec.Provider)
	}
	for i := range playbooks {
		pb := &playbooks[i]
		if pb.Spec.KubeNeuronRef != installation.Name || !reachable[pb.Name] {
			continue
		}
		for _, step := range pb.Spec.Steps {
			def, found := action.ByPlaybookAction(step.Action)
			if !found || def.CloudPrimitive == action.CloudPrimitiveNone {
				continue
			}
			if !providerConfigured {
				continue
			}
			if !known {
				return invalidConfigf("playbook %q step %q: action %s needs cloud provider %q, which is not a known provider", pb.Name, step.Name, step.Action, cloudSpec.Provider)
			}
			if !cloudCapabilitySatisfied(def.CloudPrimitive, caps) {
				return invalidConfigf("playbook %q step %q: action %s requires the %q capability, which cloud provider %q does not declare", pb.Name, step.Name, step.Action, def.CloudPrimitive, cloudSpec.Provider)
			}
		}
	}
	return nil
}

// cloudCapabilitySatisfied maps a required cloud primitive to the provider's
// declared capability. An unknown primitive is treated as satisfied: it names
// no gate, so it cannot be the thing that fails a compile.
func cloudCapabilitySatisfied(primitive action.CloudPrimitive, caps cloud.Capabilities) bool {
	switch primitive {
	case action.CloudPrimitiveReinitializeInPlace:
		return caps.ReinitializeInPlace
	case action.CloudPrimitiveReplace:
		return caps.Replace
	default:
		return true
	}
}

func validateInstallation(s *kubeneuronv1alpha1.KubeNeuron) error {
	if s.Name == "" {
		return invalidConfigf("installation name is required")
	}
	if s.Spec.Namespace == "" {
		return invalidConfigf("spec.namespace is required")
	}
	if s.Spec.Controller.Image == "" {
		return invalidConfigf("spec.controller.image is required")
	}
	if s.Spec.Agent.Image == "" {
		return invalidConfigf("spec.agent.image is required")
	}
	if s.Spec.WorkflowStore.Type == "" {
		return invalidConfigf("spec.workflowStore.type is required")
	}
	if err := validateRuntimeSupport(s); err != nil {
		return err
	}
	if s.Spec.WorkflowStore.Type != "SQLite" && s.Spec.WorkflowStore.Type != "Postgres" {
		return invalidConfigf("unsupported workflow store %q", s.Spec.WorkflowStore.Type)
	}
	if s.Spec.WorkflowStore.Type == "SQLite" {
		if s.Spec.WorkflowStore.SQLite == nil {
			return invalidConfigf("spec.workflowStore.sqlite is required for SQLite")
		}
		if _, err := sqliteStorageQuantity(s.Spec.WorkflowStore); err != nil {
			return err
		}
	}
	if _, err := storeRetentionArgs(s.Spec.WorkflowStore); err != nil {
		return err
	}
	return nil
}

// validateRuntimeSupport rejects API values reserved for future runtime
// implementations. Keep this check separate from structural validation so
// resource construction can apply the same fail-closed boundary.
// destructiveExecutionAcknowledgement is the exact sentence an operator
// must type to arm real destructive execution. Deliberately long and
// unambiguous: it cannot be produced by a stray `true`.
const destructiveExecutionAcknowledgement = "I understand these nodes may be reset, rebooted, or destroyed"

// destructiveNodeSelector returns the compiled blast-radius selector the
// controller confines its own destructive platform steps to. It is populated
// only for an Enabled install with a destructiveExecution block —
// validateRuntimeSupport has already proven that block names a non-empty
// selector — so an empty result means "no confinement configured".
//
// That reading is only safe because the CONTROLLER re-checks the live gate
// before executing a step. It used to be justified with "every other mode is
// globally dry-run", which is not true of an incident already open: dry-run is
// stamped at open, so switching a running install to DryRun emptied this
// selector while in-flight ladders kept their live flag — and an empty
// selector is read downstream as no confinement. The documented emergency stop
// widened the blast radius of everything already in flight to the whole
// cluster. See Controller.effectiveDryRun; do not weaken that check on the
// strength of this comment.
func destructiveNodeSelector(safety kubeneuronv1alpha1.SafetySpec) map[string]string {
	if effectiveExecutionMode(safety) != kubeneuronv1alpha1.ExecutionModeEnabled || safety.DestructiveExecution == nil {
		return nil
	}
	return copyStringMap(safety.DestructiveExecution.NodeSelector)
}

// degradedNodeTaint compiles spec.safety.taintDegradedNodes, emitting the key
// ONLY for an installation that explicitly enabled it. An absent block, and an
// explicit enabled=false, both compile to nothing at all — so the controller's
// own default (no taint) is the one in force, and switching the field back off
// removes the whole key rather than leaving a disabled-but-present setting for
// a future reader to misinterpret.
//
// The effect is deliberately NOT defaulted here: the CRD defaults it to
// PreferNoSchedule, and config.Validate defaults an empty value the same way,
// so the weak effect is the answer at every layer that could be reached first.
func degradedNodeTaint(spec *kubeneuronv1alpha1.TaintDegradedNodesSpec) *config.TaintDegradedNodes {
	if spec == nil || !spec.Enabled {
		return nil
	}
	return &config.TaintDegradedNodes{Enabled: true, Effect: string(spec.Effect)}
}

// checkpointCoordination compiles spec.safety.checkpointCoordination, emitting
// the key ONLY for an installation that explicitly enabled it. An absent block
// and an explicit enabled=false both compile to nothing at all, exactly like
// the degraded taint: the snapshot digest of every installation that never
// asked for coordination is unchanged, and switching it back off removes the
// whole key.
//
// Everything an enabled block says is checked here, not left to the CRD: the
// waits must be positive, defaultWait may not exceed maxWait, maxWait may not
// exceed the ceiling, and the allowlist must name at least one namespace. The
// controller's config.Validate repeats the same checks on the way in, so the
// same policy is refused at every layer that could be reached first.
//
// skipClasses distinguishes absent from empty, as the CRD does: a nil list
// (the apiserver normally fills it with the CRD default, so this is mostly the
// path for objects that bypassed admission defaulting) becomes
// checkpoint.DefaultSkipClasses, while an explicit list, including an explicit
// empty one, is taken as written. The compiled key is always emitted, so the
// controller sees the resolved list and never re-defaults it.
func checkpointCoordination(spec *kubeneuronv1alpha1.CheckpointCoordinationSpec) (*config.CheckpointCoordination, error) {
	if spec == nil || !spec.Enabled {
		return nil, nil
	}
	defaultWait, err := configDuration(spec.DefaultWait, "5m")
	if err != nil {
		return nil, configAt(err, "spec.safety.checkpointCoordination.defaultWait")
	}
	maxWait, err := configDuration(spec.MaxWait, "15m")
	if err != nil {
		return nil, configAt(err, "spec.safety.checkpointCoordination.maxWait")
	}
	if maxWait > config.CheckpointMaxWaitCeiling {
		return nil, invalidConfigf("spec.safety.checkpointCoordination.maxWait %v exceeds the %v ceiling",
			maxWait.Std(), config.CheckpointMaxWaitCeiling.Std())
	}
	if defaultWait > maxWait {
		return nil, invalidConfigf("spec.safety.checkpointCoordination.defaultWait %v exceeds maxWait %v",
			defaultWait.Std(), maxWait.Std())
	}
	namespaces := normalizedStrings(spec.Namespaces)
	if len(namespaces) == 0 {
		return nil, invalidConfigf("spec.safety.checkpointCoordination.namespaces must name the namespaces allowed to opt in; an enabled policy without an allowlist is rejected")
	}
	skip := []types.ProblemClass{}
	if spec.SkipClasses == nil {
		skip = checkpoint.DefaultSkipClasses()
	}
	for _, class := range normalizedStrings(spec.SkipClasses) {
		if err := configuredClass(class); err != nil {
			return nil, configAt(err, "spec.safety.checkpointCoordination.skipClasses")
		}
		skip = append(skip, types.ProblemClass(class))
	}
	advisory, err := checkpointAdvisory(spec.Advisory)
	if err != nil {
		return nil, err
	}
	groups, err := checkpointGroups(spec.Groups)
	if err != nil {
		return nil, err
	}
	return &config.CheckpointCoordination{
		Enabled:     true,
		DefaultWait: defaultWait,
		MaxWait:     maxWait,
		SkipClasses: skip,
		Namespaces:  namespaces,
		Advisory:    advisory,
		Groups:      groups,
	}, nil
}

// checkpointGroups compiles spec.safety.checkpointCoordination.groups, emitted
// only when enabled, with the size bound repeated from the CRD.
func checkpointGroups(spec *kubeneuronv1alpha1.CheckpointGroupsSpec) (*config.CheckpointGroups, error) {
	if spec == nil || !spec.Enabled {
		return nil, nil
	}
	size := spec.MaxGroupSize
	if size == 0 {
		size = checkpoint.DefaultMaxGroupSize
	}
	if size < 1 || size > checkpoint.MaxGroupSizeCeiling {
		return nil, invalidConfigf("spec.safety.checkpointCoordination.groups.maxGroupSize %d is outside 1..%d", size, checkpoint.MaxGroupSizeCeiling)
	}
	return &config.CheckpointGroups{Enabled: true, MaxGroupSize: size, CrossNode: spec.CrossNode}, nil
}

// checkpointAdvisory compiles spec.safety.checkpointCoordination.advisory.
// The key is emitted only when the advisory is enabled, so an absent block,
// an empty block and an explicit enabled=false compile to the same digest as
// a configuration written before the field existed. The caller has already
// established that coordination itself is enabled; an advisory inside a
// disabled block never reaches here because the whole block compiles to nil,
// which is exactly the CEL rule's effect restated in the compiler.
func checkpointAdvisory(spec *kubeneuronv1alpha1.CheckpointAdvisorySpec) (*config.CheckpointAdvisory, error) {
	if spec == nil || !spec.Enabled {
		return nil, nil
	}
	budget, err := configDuration(spec.Budget, "10s")
	if err != nil {
		return nil, configAt(err, "spec.safety.checkpointCoordination.advisory.budget")
	}
	if budget > config.CheckpointAdvisoryBudgetCeiling {
		return nil, invalidConfigf("spec.safety.checkpointCoordination.advisory.budget %v exceeds the %v ceiling",
			budget.Std(), config.CheckpointAdvisoryBudgetCeiling.Std())
	}
	return &config.CheckpointAdvisory{Enabled: true, Budget: budget}, nil
}

// impactPreview applies the installation defaults before compiling the controller configuration.
func impactPreview(spec *kubeneuronv1alpha1.ImpactPreviewSpec) (*config.ImpactPreview, error) {
	if spec == nil {
		spec = &kubeneuronv1alpha1.ImpactPreviewSpec{}
	}
	if !ptr.Deref(spec.Enabled, true) {
		if spec.RequireForApproval {
			return nil, invalidConfigf("spec.safety.impactPreview.requireForApproval requires impactPreview.enabled")
		}
		return nil, nil
	}
	budget, err := configDuration(spec.Budget, "15s")
	if err != nil {
		return nil, configAt(err, "spec.safety.impactPreview.budget")
	}
	if budget > config.ImpactPreviewBudgetCeiling {
		return nil, invalidConfigf("spec.safety.impactPreview.budget %v exceeds the %v ceiling", budget.Std(), config.ImpactPreviewBudgetCeiling.Std())
	}
	maxItems := spec.MaxItems
	if maxItems == 0 {
		maxItems = config.ImpactPreviewDefaultItems
	}
	if maxItems < config.ImpactPreviewMinItems || maxItems > config.ImpactPreviewMaxItems {
		return nil, invalidConfigf("spec.safety.impactPreview.maxItems %d is outside %d..%d", maxItems, config.ImpactPreviewMinItems, config.ImpactPreviewMaxItems)
	}
	compiled := &config.ImpactPreview{Enabled: true, Budget: budget, MaxItems: maxItems, RequireForApproval: spec.RequireForApproval}
	if wc := spec.WorkloadContext; wc != nil {
		compiled.WorkloadContext = config.ImpactWorkloadContext{BatchJobs: wc.BatchJobs, Kueue: wc.Kueue, KubeRay: wc.KubeRay}
	}
	return compiled, nil
}

// impactContextSelection is the single predicate behind the compiled
// workload-context keys AND the conditional read-only RBAC rules, so the
// two can never disagree: a resolver is granted exactly while it is
// compiled, which is exactly while the preview is enabled and the resolver
// selected.
func impactContextSelection(installation *kubeneuronv1alpha1.KubeNeuron) (batchJobs, kueue, kuberay bool) {
	spec := installation.Spec.Safety.ImpactPreview
	if spec == nil || !ptr.Deref(spec.Enabled, true) || spec.WorkloadContext == nil {
		return false, false, false
	}
	return spec.WorkloadContext.BatchJobs, spec.WorkloadContext.Kueue, spec.WorkloadContext.KubeRay
}

// topologyClassifier compiles spec.safety.topologyClassifier. The compiled
// key is emitted ONLY when DRA discovery is enabled: the classifier itself
// has no switch (it can only narrow the reset gate), so an absent block, an
// empty block and an explicit dra.enabled=false all compile to the same
// digest as a configuration written before the field existed, and no
// controller starts reading resource.k8s.io without being asked.
func topologyClassifier(spec *kubeneuronv1alpha1.TopologyClassifierSpec) *config.TopologyClassifier {
	if spec == nil || spec.DRA == nil || !spec.DRA.Enabled {
		return nil
	}
	return &config.TopologyClassifier{DRA: config.TopologyClassifierDRA{Enabled: true}}
}

// topologyDRADiscoveryEnabled reports whether the installation opted into the
// read-only Dynamic Resource Allocation observation. It is the single
// predicate behind both the compiled snapshot key and the conditional RBAC
// rule, so the two can never disagree.
func topologyDRADiscoveryEnabled(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	return topologyClassifier(installation.Spec.Safety.TopologyClassifier) != nil
}

// acceleratorHealth compiles spec.safety.acceleratorHealth. The key is
// emitted only when a source is enabled, so an absent or disabled block
// compiles to the digest of a configuration written before the field.
func acceleratorHealth(spec *kubeneuronv1alpha1.AcceleratorHealthSpec) *config.AcceleratorHealth {
	if spec == nil {
		return nil
	}
	var out config.AcceleratorHealth
	out.DRA.Enabled = spec.DRA != nil && spec.DRA.Enabled
	out.AWSNeuronSysfs.Enabled = spec.AWSNeuronSysfs != nil && spec.AWSNeuronSysfs.Enabled
	if out == (config.AcceleratorHealth{}) {
		return nil
	}
	return &out
}

// journalMounted reports whether the agent mounts a journal directory: the
// unprivileged agent with the journal enabled. The privileged agent reads
// /dev/kmsg instead.
func journalMounted(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	return !installation.Spec.Safety.NodeLevelActions && installation.Spec.Agent.JournalEnabled()
}

// agentJournal compiles the journal label settings for the controller. It is
// always emitted, so turning the journal off removes the labels.
func agentJournal(installation *kubeneuronv1alpha1.KubeNeuron) *config.AgentJournal {
	out := &config.AgentJournal{
		Enabled:           journalMounted(installation),
		KernelMessages:    installation.Spec.Safety.NodeLevelActions,
		Namespace:         installation.Spec.Namespace,
		Installation:      installation.Name,
		AgentNodeSelector: copyStringMap(installation.Spec.Agent.NodeSelector),
	}
	for _, o := range installation.Spec.Agent.JournalNodeOverrides() {
		out.NodeOverrides = append(out.NodeOverrides, config.JournalNodeOverride{
			NodeSelector: copyStringMap(o.NodeSelector), Dir: o.Dir,
		})
	}
	return out
}

// draHealthEnabled reports whether the installation opted into the DRA
// device taint read: the single predicate behind its snapshot key and its
// share of the conditional RBAC rule.
func draHealthEnabled(installation *kubeneuronv1alpha1.KubeNeuron) bool {
	h := acceleratorHealth(installation.Spec.Safety.AcceleratorHealth)
	return h != nil && h.DRA.Enabled
}

// normalizedStrings trims, drops blanks, de-duplicates and sorts, so two
// spellings of the same list compile to one digest.
func normalizedStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

// quiesceForbiddenHolders normalizes the declared process names, dropping blanks
// so a stray empty entry cannot forbid every reset by matching a blank command.
func quiesceForbiddenHolders(quiesce *kubeneuronv1alpha1.QuiesceSpec) []string {
	if quiesce == nil {
		return nil
	}
	var out []string
	for _, name := range quiesce.ForbidResetWhenPresent {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, truncateToComm(name))
		}
	}
	sort.Strings(out)
	return out
}

// commMax is the Linux limit on /proc/<pid>/comm, which is what the node
// reports and what these names are matched against exactly.
const commMax = 15

// truncateToComm cuts a declared process name to what the kernel will actually
// report, so a declaration longer than that is not silently inert.
//
// The CRD's own standing example, nv-fabricmanager, is 16 characters and
// arrives from the node as "nv-fabricmanage" — so the documented way to write
// this field could never match. The field doc did say to give the truncated
// form when it is longer, but nothing enforced it and the example broke its
// own advice.
//
// For fabricmanager the cost was only a misleading refusal message, since an
// unrecognised holder is refused anyway. It is genuinely permissive for any
// name that IS agent-releasable: forbidResetWhenPresent: [nvidia-persistenced]
// is 19 characters, never matched "nvidia-persiste", and the reset went ahead
// against an operator's explicit instruction that it must not.
func truncateToComm(name string) string {
	if len(name) > commMax {
		return name[:commMax]
	}
	return name
}

// validateHostTooling rejects host tooling that could not work at runtime.
//
// binDir is the only host directory mounted into the agent, so a dcgmiPath
// outside it names a file that would simply not exist in the container. Saying
// so at compile time beats a node whose attestation silently stays degraded.
func validateHostTooling(tooling *kubeneuronv1alpha1.HostToolingSpec) error {
	if tooling == nil {
		return nil
	}
	dcgmiPath := strings.TrimSpace(tooling.DCGMIPath)
	if dcgmiPath == "" {
		return nil
	}
	binDir := strings.TrimSpace(tooling.BinDir)
	if binDir == "" {
		binDir = "/usr/bin"
	}
	if filepath.Dir(filepath.Clean(dcgmiPath)) != filepath.Clean(binDir) {
		return invalidConfigf(
			"spec.agent.hostTooling.dcgmiPath %q must be directly inside binDir %q: binDir is the only host directory mounted into the agent",
			dcgmiPath, binDir)
	}
	return nil
}

func validateRuntimeSupport(s *kubeneuronv1alpha1.KubeNeuron) error {
	// Real side effects are confined to explicitly declared nodes: Enabled
	// without spec.safety.destructiveExecution stays rejected, and the block
	// itself must name those nodes. This is the compiler-side half of the
	// boundary; the CRD enforces the same rule at admission, and the
	// operator arms the agent only on nodes matching the selector. Paused
	// remains a dry-run belt-and-suspenders mode.
	if effectiveExecutionMode(s.Spec.Safety) == kubeneuronv1alpha1.ExecutionModeEnabled {
		destructive := s.Spec.Safety.DestructiveExecution
		if destructive == nil {
			return invalidConfigf("spec.safety.executionMode Enabled requires spec.safety.destructiveExecution: real reset and reboot are confined to explicitly declared nodes")
		}
		if len(destructive.NodeSelector) == 0 {
			return invalidConfigf("spec.safety.destructiveExecution.nodeSelector must name the permitted nodes; an empty selector would arm the whole fleet")
		}
		if destructive.Acknowledgement != destructiveExecutionAcknowledgement {
			return invalidConfigf("spec.safety.destructiveExecution.acknowledgement must read exactly %q", destructiveExecutionAcknowledgement)
		}
	}
	if err := validateHostTooling(s.Spec.Agent.HostTooling); err != nil {
		return err
	}
	if err := validateAgentAdapters("spec.agent.adapters", s.Spec.Agent.Adapters); err != nil {
		return err
	}
	if webhookTokenRef(s) == nil {
		return invalidConfigf("spec.notifications.webhookToken is required: Alertmanager ingress must be authenticated")
	}
	if effectiveExecutionMode(s.Spec.Safety) == kubeneuronv1alpha1.ExecutionModePaused && operatorAPITokenRef(s) == nil {
		return invalidConfigf("spec.notifications.operatorAPIToken is required for Paused mode so the gate can be resumed through the authenticated API")
	}
	if err := validateNotifications(s.Spec.Notifications); err != nil {
		return err
	}
	if s.Spec.WorkflowStore.Type == "Postgres" {
		ref := s.Spec.WorkflowStore.SecretRef
		if ref == nil || strings.TrimSpace(ref.Name) == "" {
			return invalidConfigf("spec.workflowStore.secretRef is required for Postgres: it selects the DSN Secret")
		}
		if ref.Namespace != "" {
			return invalidConfigf("spec.workflowStore.secretRef.namespace must be omitted; the DSN Secret lives in spec.namespace")
		}
		if s.Spec.WorkflowStore.SQLite != nil {
			return invalidConfigf("spec.workflowStore.sqlite is not supported for Postgres")
		}
	}
	if s.Spec.WorkflowStore.Type == "SQLite" {
		if s.Spec.WorkflowStore.SQLite == nil {
			return invalidConfigf("spec.workflowStore.sqlite is required for SQLite")
		}
		if s.Spec.WorkflowStore.SecretRef != nil {
			return invalidConfigf("spec.workflowStore.secretRef is not supported for SQLite")
		}
		if s.Spec.WorkflowStore.Database != "" {
			return invalidConfigf("spec.workflowStore.database is not supported for SQLite")
		}
	}
	if err := validateTLS(s); err != nil {
		return err
	}
	if err := validateObservability(s); err != nil {
		return err
	}
	if am := s.Spec.Observability.Alertmanager; am != nil {
		if err := validateDependency("alertmanager", *am); err != nil {
			return err
		}
	}
	if err := validateArchive(s.Spec.Archive); err != nil {
		return err
	}
	return nil
}

func validateTLS(s *kubeneuronv1alpha1.KubeNeuron) error {
	refs := []struct {
		name    string
		ref     *kubeneuronv1alpha1.SecretReference
		keyPair bool
	}{
		{name: "serverSecretRef", ref: s.Spec.TLS.ServerSecretRef, keyPair: true},
		{name: "clientCASecretRef", ref: s.Spec.TLS.ClientCASecretRef},
		{name: "clientSecretRef", ref: s.Spec.TLS.ClientSecretRef, keyPair: true},
		{name: "serverCASecretRef", ref: s.Spec.TLS.ServerCASecretRef},
	}
	if ref := s.Spec.TLS.PublicServerSecretRef; ref != nil {
		refs = append(refs, struct {
			name    string
			ref     *kubeneuronv1alpha1.SecretReference
			keyPair bool
		}{name: "publicServerSecretRef", ref: ref, keyPair: true})
	}
	// Each role must name a DISTINCT Secret.
	//
	// The PKI keys its material by role, not by Secret name, so two roles
	// pointing at one Secret with issuer: Operator mints two authorities and
	// writes both under the same name — the second wins, and the controller's
	// serving leaf is then signed by an authority the agents' mounted CA does
	// not contain. "One CA for everything" is a plausible simplification for
	// somebody to try, and nothing said no.
	//
	// With default keys it self-heals on the next pass, because the leaf
	// provenance check reissues on a mismatch. With distinct ref.Key values it
	// wedges permanently: the authority load fails, which raises
	// CARotationRequired, and that deliberately blocks everything in the
	// installation until a human runs the rotation procedure. Refusing the
	// configuration is far kinder than either.
	seen := map[string]string{}
	for _, item := range refs {
		if item.ref == nil {
			return invalidConfigf("spec.tls.%s is required", item.name)
		}
		name := strings.TrimSpace(item.ref.Name)
		if name == "" {
			return invalidConfigf("spec.tls.%s.name is required", item.name)
		}
		if item.ref.Namespace != "" {
			return invalidConfigf("spec.tls.%s.namespace must be omitted; TLS Secrets use spec.namespace", item.name)
		}
		if item.keyPair && item.ref.Key != "" {
			return invalidConfigf("spec.tls.%s.key is not supported for a TLS key-pair Secret", item.name)
		}
		if first, dup := seen[name]; dup {
			return invalidConfigf("spec.tls.%s and spec.tls.%s both name Secret %q; each TLS role needs its own Secret, "+
				"because the operator issues material per role and would overwrite one with the other",
				first, item.name, name)
		}
		seen[name] = item.name
	}
	// Nor may any reference of the spec name the Secret the operator keeps a
	// CA's signing key in: a Pod would then refer to it, and the kubelet of
	// its node could read the key.
	signing := map[string]string{
		strings.TrimSpace(s.Spec.TLS.ServerCASecretRef.Name) + signingKeySuffix: "serverCASecretRef",
		strings.TrimSpace(s.Spec.TLS.ClientCASecretRef.Name) + signingKeySuffix: "clientCASecretRef",
	}
	named := secretReferences(s)
	for _, path := range slices.Sorted(maps.Keys(named)) {
		if ca, taken := signing[named[path]]; taken {
			return invalidConfigf("%s names Secret %q, where the operator keeps the signing key of the CA "+
				"of spec.tls.%s; choose another name", path, named[path], ca)
		}
	}
	return nil
}

var secretReferenceType = reflect.TypeFor[kubeneuronv1alpha1.SecretReference]()

// secretReferences are the names of the Secrets in spec.namespace that the
// spec of s refers to, by the path of each reference, as
// spec.notifications.webhook. They are found by their type, so a reference
// added to the API later is among them as well.
func secretReferences(s *kubeneuronv1alpha1.KubeNeuron) map[string]string {
	refs := map[string]string{}
	var walk func(path string, value reflect.Value)
	walk = func(path string, value reflect.Value) {
		switch value.Kind() {
		case reflect.Pointer:
			if !value.IsNil() {
				walk(path, value.Elem())
			}
		case reflect.Struct:
			if value.Type() == secretReferenceType {
				if ref := value.Interface().(kubeneuronv1alpha1.SecretReference); ref.Namespace == "" || ref.Namespace == s.Spec.Namespace {
					refs[path] = strings.TrimSpace(ref.Name)
				}
				return
			}
			for i := range value.NumField() {
				field := value.Type().Field(i)
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				switch {
				case !field.IsExported() || name == "-":
				case name == "" && field.Anonymous:
					walk(path, value.Field(i))
				case name == "":
					walk(path+"."+field.Name, value.Field(i))
				default:
					walk(path+"."+name, value.Field(i))
				}
			}
		case reflect.Slice, reflect.Array:
			for i := range value.Len() {
				walk(fmt.Sprintf("%s[%d]", path, i), value.Index(i))
			}
		case reflect.Map:
			for entry := value.MapRange(); entry.Next(); {
				walk(fmt.Sprintf("%s[%v]", path, entry.Key()), entry.Value())
			}
		}
	}
	walk("spec", reflect.ValueOf(s.Spec))
	return refs
}

func validateNotifications(n *kubeneuronv1alpha1.NotificationsSpec) error {
	if n == nil {
		return nil
	}
	for _, item := range []struct {
		name string
		ref  *kubeneuronv1alpha1.SecretReference
	}{
		{name: "slack", ref: n.Slack},
		{name: "operatorAPIToken", ref: n.OperatorAPIToken},
		{name: "webhookToken", ref: n.WebhookToken},
		{name: "webhook", ref: n.Webhook},
		{name: "pagerduty", ref: n.PagerDuty},
	} {
		if item.ref == nil {
			continue
		}
		if strings.TrimSpace(item.ref.Name) == "" {
			return invalidConfigf("spec.notifications.%s.name is required", item.name)
		}
		if item.ref.Namespace != "" {
			return invalidConfigf("spec.notifications.%s.namespace must be omitted; notification Secrets use spec.namespace", item.name)
		}
	}
	return nil
}

// slackRef returns the Slack webhook Secret reference, or nil.
func slackRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Notifications == nil {
		return nil
	}
	return s.Spec.Notifications.Slack
}

func operatorAPITokenRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Notifications == nil {
		return nil
	}
	return s.Spec.Notifications.OperatorAPIToken
}

func webhookTokenRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Notifications == nil {
		return nil
	}
	return s.Spec.Notifications.WebhookToken
}

func authUsersRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Auth == nil {
		return nil
	}
	return s.Spec.Auth.Users
}

func authOIDC(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.OIDCSpec {
	if s.Spec.Auth == nil {
		return nil
	}
	return s.Spec.Auth.OIDC
}

// oidcClientSecretKey is the Secret key holding the OIDC client secret.
func oidcClientSecretKey(ref kubeneuronv1alpha1.SecretReference) string {
	if ref.Key != "" {
		return ref.Key
	}
	return "client-secret"
}

func notifyWebhookRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Notifications == nil {
		return nil
	}
	return s.Spec.Notifications.Webhook
}

func pagerdutyRef(s *kubeneuronv1alpha1.KubeNeuron) *kubeneuronv1alpha1.SecretReference {
	if s.Spec.Notifications == nil {
		return nil
	}
	return s.Spec.Notifications.PagerDuty
}

// pagerdutySecretKey is the Secret key holding the Events v2 routing key.
func pagerdutySecretKey(ref *kubeneuronv1alpha1.SecretReference) string {
	if ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "routing-key"
}

// slackSecretKey is the Secret key holding the webhook URL.
func slackSecretKey(ref *kubeneuronv1alpha1.SecretReference) string {
	if ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "webhook-url"
}

func tokenSecretKey(ref *kubeneuronv1alpha1.SecretReference) string {
	if ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "token"
}

func caSecretKey(ref *kubeneuronv1alpha1.SecretReference) string {
	if ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "ca.crt"
}

func dsnSecretKey(ref *kubeneuronv1alpha1.SecretReference) string {
	if ref != nil && ref.Key != "" {
		return ref.Key
	}
	return "dsn"
}

func validateDependency(name string, dependency kubeneuronv1alpha1.DependencySpec) error {
	mode := dependency.Mode
	if mode == "" {
		mode = kubeneuronv1alpha1.IntegrationModeExternal
	}
	if dependency.SecretRef != nil {
		return invalidConfigf("%s secretRef is not supported by the current runtime", name)
	}
	switch mode {
	case kubeneuronv1alpha1.IntegrationModeExternal:
		if strings.TrimSpace(dependency.Endpoint) == "" {
			return invalidConfigf("external %s requires a non-empty endpoint", name)
		}
	case kubeneuronv1alpha1.IntegrationModeManaged:
		return invalidConfigf("%s mode Managed is not supported: dependency discovery and readiness are not implemented", name)
	case kubeneuronv1alpha1.IntegrationModeDisabled:
		return invalidConfigf("%s cannot be disabled", name)
	default:
		return invalidConfigf("%s has unsupported mode %q", name, mode)
	}
	return nil
}

func validateArchive(archive *kubeneuronv1alpha1.ArchiveSpec) error {
	if archive == nil || archive.ClickHouse == nil {
		return nil
	}
	dependency := archive.ClickHouse
	if dependency.Mode != kubeneuronv1alpha1.IntegrationModeDisabled {
		return invalidConfigf("spec.archive.clickHouse is not supported: archive ingestion is not implemented")
	}
	if dependency.Endpoint != "" || dependency.SecretRef != nil {
		return invalidConfigf("disabled clickHouse cannot set endpoint or secretRef")
	}
	return nil
}

func effectiveExecutionMode(s kubeneuronv1alpha1.SafetySpec) kubeneuronv1alpha1.ExecutionMode {
	if s.ExecutionMode == "" {
		return kubeneuronv1alpha1.ExecutionModeDryRun
	}
	return s.ExecutionMode
}

func configDuration(value, defaultValue string) (config.Duration, error) {
	if value == "" {
		value = defaultValue
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	// These are windows and TTLs (flap, verify quiet, approval). A negative value
	// silently subverts the declared intent — a negative flapWindow disables flap
	// quarantine entirely instead of tightening it — and a zero window/TTL is
	// meaningless, so both are rejected here rather than compiling into a snapshot
	// that behaves nothing like what was written.
	if duration <= 0 {
		return 0, invalidConfigf("duration must be positive, got %q", value)
	}
	return config.Duration(duration), nil
}

func effectivePositive(value int32, defaultValue int) int {
	if value <= 0 {
		return defaultValue
	}
	return int(value)
}

func compilePolicies(
	installation *kubeneuronv1alpha1.KubeNeuron,
	policies []kubeneuronv1alpha1.GPURemediationPolicy,
	books map[string]*playbook.Playbook,
) ([]config.Policy, error) {
	sorted := make([]kubeneuronv1alpha1.GPURemediationPolicy, 0, len(policies))
	for i := range policies {
		if policies[i].Spec.KubeNeuronRef == installation.Name {
			sorted = append(sorted, policies[i])
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Spec.Priority != sorted[j].Spec.Priority {
			return sorted[i].Spec.Priority < sorted[j].Spec.Priority
		}
		return sorted[i].Name < sorted[j].Name
	})

	seenClass := map[string]int32{}
	result := make([]config.Policy, 0, len(sorted))
	for i := range sorted {
		policy := &sorted[i]
		if err := configuredClass(policy.Spec.Match.Class); err != nil {
			return nil, configAt(err, "policy %q: spec.match.class", policy.Name)
		}
		if policy.Spec.Match.Source != "" || policy.Spec.Match.Severity != "" || policy.Spec.Match.NodeSelector != nil {
			return nil, invalidConfigf("policy %q uses match fields not supported by the current runtime", policy.Name)
		}
		if previous, exists := seenClass[policy.Spec.Match.Class]; exists && previous == policy.Spec.Priority {
			return nil, invalidConfigf("policies for class %q have duplicate priority %d", policy.Spec.Match.Class, policy.Spec.Priority)
		}
		seenClass[policy.Spec.Match.Class] = policy.Spec.Priority
		if _, ok := books[policy.Spec.PlaybookRef]; !ok {
			return nil, invalidConfigf("policy %q references missing playbook %q", policy.Name, policy.Spec.PlaybookRef)
		}
		mode, automatic, err := compileRecoveryMode(policy)
		if err != nil {
			return nil, err
		}
		if err := playbook.ValidatePolicyActions(types.ProblemClass(policy.Spec.Match.Class), mode, policy.Spec.PlaybookRef, books); err != nil {
			return nil, configAt(configurationRule(err), "policy %q", policy.Name)
		}
		if automatic != nil && automatic.CheckpointWait > 0 &&
			(installation.Spec.Safety.CheckpointCoordination == nil || !installation.Spec.Safety.CheckpointCoordination.Enabled) {
			return nil, invalidConfigf("policy %q: spec.automatic.checkpointWait needs spec.safety.checkpointCoordination enabled", policy.Name)
		}
		replacement, err := compileReplacement(policy.Spec.Replacement)
		if err != nil {
			return nil, configAt(err, "policy %q", policy.Name)
		}
		lead, err := compileInterruption(policy.Spec.Interruption)
		if err != nil {
			return nil, configAt(err, "policy %q", policy.Name)
		}
		result = append(result, config.Policy{
			Name: policy.Name,
			Match: config.Match{
				Class:  types.ProblemClass(policy.Spec.Match.Class),
				Vendor: types.AcceleratorVendor(policy.Spec.Match.Vendor),
			},
			Playbook:     policy.Spec.PlaybookRef,
			Params:       copyStringMap(policy.Spec.Parameters),
			Mode:         mode,
			Automatic:    automatic,
			Replacement:  replacement,
			Recycle:      config.Recycle{Enabled: policy.Spec.Recycle != nil && policy.Spec.Recycle.Enabled},
			Interruption: lead,
		})
	}
	if len(result) == 0 {
		return nil, invalidConfigf("at least one GPURemediationPolicy must reference installation %q", installation.Name)
	}
	return result, nil
}

// compilePlaybookIndex compiles the playbooks referenced by one installation
// and validates their escalation graph. Keeping this as the one compilation
// path lets child-CR status expose exactly the same effective playbook that
// the runtime snapshot receives.
func compilePlaybookIndex(installation *kubeneuronv1alpha1.KubeNeuron, playbooks []kubeneuronv1alpha1.GPUPlaybook) (map[string]*playbook.Playbook, error) {
	books := make(map[string]*playbook.Playbook, len(playbooks))
	for i := range playbooks {
		candidate := &playbooks[i]
		if candidate.Spec.KubeNeuronRef != installation.Name {
			continue
		}
		book, err := compilePlaybook(candidate)
		if err != nil {
			return nil, err
		}
		if !installation.Spec.Safety.NodeLevelActions {
			for _, step := range book.Steps {
				if playbook.IsNodeLevelAction(step.Action) {
					return nil, invalidConfigf("playbook %q uses %q while spec.safety.nodeLevelActions is disabled", book.Name, step.Action)
				}
			}
		}
		if _, exists := books[book.Name]; exists {
			return nil, invalidConfigf("duplicate playbook %q", book.Name)
		}
		books[book.Name] = book
	}
	if err := playbook.ValidateEscalationGraph(books); err != nil {
		return nil, configurationRule(err)
	}
	return books, nil
}

func compilePlaybook(in *kubeneuronv1alpha1.GPUPlaybook) (*playbook.Playbook, error) {
	if in.Name == "" {
		return nil, invalidConfigf("playbook name is required")
	}
	if in.Spec.Target != kubeneuronv1alpha1.PlaybookTargetGPU && in.Spec.Target != kubeneuronv1alpha1.PlaybookTargetNode {
		return nil, invalidConfigf("playbook %q: target must be GPU or Node", in.Name)
	}
	if len(in.Spec.Steps) == 0 {
		return nil, invalidConfigf("playbook %q: at least one step is required", in.Name)
	}
	nodeScoped := false
	cooldown, err := playbookDuration(in.Spec.Cooldown)
	if err != nil {
		return nil, configAt(err, "playbook %q cooldown", in.Name)
	}
	steps := make([]playbook.Step, 0, len(in.Spec.Steps))
	for _, step := range in.Spec.Steps {
		action, scope, err := legacyAction(step.Action)
		if err != nil {
			return nil, configAt(err, "playbook %q step %q", in.Name, step.Name)
		}
		if scope == "node" {
			nodeScoped = true
		}
		approval := "none"
		switch step.Approval {
		case "", kubeneuronv1alpha1.ApprovalNone:
		case kubeneuronv1alpha1.ApprovalRequired:
			approval = "required"
		default:
			return nil, invalidConfigf("playbook %q step %q: unknown approval requirement %q", in.Name, step.Name, step.Approval)
		}
		// Every whole-VM action requires an explicit human decision: they
		// restart or destroy the instance, not just a process on it.
		if requiresApproval(step.Action) && approval != "required" {
			return nil, invalidConfigf("playbook %q step %q: %s requires approval Required", in.Name, step.Name, step.Action)
		}
		timeout, err := playbookDuration(step.Timeout)
		if err != nil {
			return nil, configAt(err, "playbook %q step %q timeout", in.Name, step.Name)
		}
		steps = append(steps, playbook.Step{
			Name:     step.Name,
			Action:   action,
			Approval: approval,
			Timeout:  timeout,
			Params:   copyStringMap(step.Params),
		})
	}
	if in.Spec.Target == kubeneuronv1alpha1.PlaybookTargetGPU && nodeScoped && !hasEffect(in.Spec.Effects, "nodeScheduling") {
		return nil, invalidConfigf("playbook %q: GPU target with node-scoped steps requires effects: [nodeScheduling]", in.Name)
	}
	if in.Spec.Target == kubeneuronv1alpha1.PlaybookTargetNode && !nodeScoped && !hasEffect(in.Spec.Effects, "node") {
		return nil, invalidConfigf("playbook %q: Node target requires a node-scoped step or effects: [node]", in.Name)
	}

	target := "gpu"
	if in.Spec.Target == kubeneuronv1alpha1.PlaybookTargetNode {
		target = "node"
	}
	book := &playbook.Playbook{
		Name:     in.Name,
		Target:   target,
		Cooldown: cooldown,
		Steps:    steps,
	}
	if in.Spec.OnFailure != nil {
		book.OnFailure.EscalateTo = in.Spec.OnFailure.PlaybookRef
	}
	if err := book.Validate(); err != nil {
		return nil, configurationRule(err)
	}
	return book, nil
}

// requiresApproval reports whether an action restarts or destroys a whole node
// and therefore must not run without a human decision. It reads the registry's
// ForcesApproval flag so the whole-VM set lives in exactly one place.
func requiresApproval(a kubeneuronv1alpha1.PlaybookAction) bool {
	def, ok := action.ByPlaybookAction(a)
	return ok && def.ForcesApproval
}

// legacyAction maps a CRD enum action to its runtime wire string and
// failure-domain scope, both taken from the action registry.
func legacyAction(a kubeneuronv1alpha1.PlaybookAction) (wire string, scope string, err error) {
	def, ok := action.ByPlaybookAction(a)
	if !ok {
		return "", "", invalidConfigf("unsupported action %q", a)
	}
	return def.Wire, string(def.Scope), nil
}

func playbookDuration(value string) (playbook.Duration, error) {
	if value == "" {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	// Zero is the legitimate "unset" for a cooldown or step timeout, but a
	// negative duration is nonsense that would otherwise compile — a negative
	// cooldown never gates, a negative timeout diverges from the declared budget.
	if duration < 0 {
		return 0, invalidConfigf("duration must not be negative, got %q", value)
	}
	return playbook.Duration(duration), nil
}

func hasEffect(effects []string, effect string) bool {
	for _, candidate := range effects {
		if strings.EqualFold(candidate, effect) {
			return true
		}
	}
	return false
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// compileAcceleratorRuntimeProfiles turns Kubernetes-native profile resources
// into the controller's digest-covered, server-owned configuration. Profiles
// are selectors, not priorities: any possible overlap is rejected here so a
// node can never receive a capability decision based on object/list order.
//
// The current CRD deliberately supports only matchLabels. Should a future API
// need matchExpressions, it must add a complete selector-intersection proof
// before this fail-closed compiler can accept it.
func compileAcceleratorRuntimeProfiles(
	installationName string,
	profiles []kubeneuronv1alpha1.AcceleratorRuntimeProfile,
) ([]config.AcceleratorRuntimeProfile, error) {
	selected := make([]kubeneuronv1alpha1.AcceleratorRuntimeProfile, 0, len(profiles))
	for i := range profiles {
		profile := profiles[i]
		if profile.Spec.KubeNeuronRef == installationName {
			selected = append(selected, profile)
		}
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })

	seenNames := make(map[string]struct{}, len(selected))
	compiled := make([]config.AcceleratorRuntimeProfile, 0, len(selected))
	for i := range selected {
		profile := &selected[i]
		if _, duplicate := seenNames[profile.Name]; duplicate {
			return nil, invalidConfigf("accelerator runtime profiles contain duplicate name %q", profile.Name)
		}
		seenNames[profile.Name] = struct{}{}
		if len(profile.Spec.NodeSelector.MatchExpressions) != 0 {
			return nil, invalidConfigf("accelerator runtime profile %q: nodeSelector.matchExpressions is not supported; use non-empty matchLabels", profile.Name)
		}
		if len(profile.Spec.NodeSelector.MatchLabels) == 0 {
			return nil, invalidConfigf("accelerator runtime profile %q: nodeSelector.matchLabels is required and cannot select every node", profile.Name)
		}
		if _, err := metav1.LabelSelectorAsSelector(&profile.Spec.NodeSelector); err != nil {
			return nil, configAt(err, "accelerator runtime profile %q: spec.nodeSelector", profile.Name)
		}

		candidate := config.AcceleratorRuntimeProfile{
			Name:              profile.Name,
			NodeSelector:      copyStringMap(profile.Spec.NodeSelector.MatchLabels),
			Vendor:            types.AcceleratorVendor(profile.Spec.Vendor),
			ProfileDigest:     profile.Spec.ProfileDigest,
			DriverVersion:     profile.Spec.DriverVersion,
			RuntimeVersion:    profile.Spec.RuntimeVersion,
			ProfileUID:        string(profile.UID),
			ProfileGeneration: profile.Generation,
			MaxReportAge:      config.Duration(profile.Spec.MaxReportAge.Duration),
			AllowedActions: make([]config.AcceleratorActionPolicy, 0,
				len(profile.Spec.AllowedActions)),
		}
		for _, allowed := range profile.Spec.AllowedActions {
			compiledPolicy := config.AcceleratorActionPolicy{
				Action:                               types.AcceleratorAction(allowed.Action),
				RequireVerifiedUnpartitionedTopology: allowed.RequireVerifiedUnpartitionedTopology,
				Scopes:                               make([]types.AcceleratorTargetScope, 0, len(allowed.Scopes)),
			}
			for _, scope := range allowed.Scopes {
				compiledPolicy.Scopes = append(compiledPolicy.Scopes, types.AcceleratorTargetScope(scope))
			}
			candidate.AllowedActions = append(candidate.AllowedActions, compiledPolicy)
		}
		if err := candidate.Validate(); err != nil {
			return nil, configAt(configurationRule(err), "accelerator runtime profile %q", profile.Name)
		}
		compiled = append(compiled, candidate)
	}

	for i := range compiled {
		for j := 0; j < i; j++ {
			if compiled[i].Vendor == compiled[j].Vendor && selectorsMayOverlap(compiled[i].NodeSelector, compiled[j].NodeSelector) {
				return nil, invalidConfigf("accelerator runtime profiles %q and %q have overlapping node selectors for vendor %q", compiled[j].Name, compiled[i].Name, compiled[i].Vendor)
			}
		}
	}
	return compiled, nil
}

// selectorsMayOverlap is exact for nonempty Kubernetes matchLabels selectors:
// their intersection is nonempty unless they require different values for the
// same key. The caller has already rejected matchExpressions.
func selectorsMayOverlap(left, right map[string]string) bool {
	for key, leftValue := range left {
		if rightValue, found := right[key]; found && leftValue != rightValue {
			return false
		}
	}
	return true
}

// compileSignalMappings validates the mappings selecting this installation
// and serializes them as detection-catalog overrides. Only the implemented
// subset is accepted: source "xid" with xidCodes, source "alertmanager" with
// alertName, or source "fault" with faults (vendor-neutral codes); label
// matchers stay fail-closed.
func compileSignalMappings(installationName string, mappings []kubeneuronv1alpha1.GPUSignalMapping) ([]byte, error) {
	var overrides []config.SignalOverride
	for i := range mappings {
		m := &mappings[i]
		if m.Spec.KubeNeuronRef != installationName {
			continue
		}
		if len(m.Spec.Labels) > 0 {
			return nil, invalidConfigf("signal mapping %q: label matchers are not supported by the current runtime", m.Name)
		}
		if err := configuredClass(m.Spec.Class); err != nil {
			return nil, configAt(err, "signal mapping %q: spec.class", m.Name)
		}
		override := config.SignalOverride{
			Name:      m.Name,
			AlertName: m.Spec.AlertName,
			Class:     types.ProblemClass(m.Spec.Class),
			Severity:  types.Severity(m.Spec.Severity),
		}
		for _, code := range m.Spec.XIDCodes {
			override.XIDCodes = append(override.XIDCodes, int(code))
		}
		for _, f := range m.Spec.Faults {
			override.Faults = append(override.Faults, config.FaultOverride{Vendor: f.Vendor, Code: f.Code})
		}
		switch m.Spec.Source {
		case "xid":
			if len(override.XIDCodes) == 0 {
				return nil, invalidConfigf("signal mapping %q: source xid requires xidCodes", m.Name)
			}
		case "alertmanager":
			if override.AlertName == "" {
				return nil, invalidConfigf("signal mapping %q: source alertmanager requires alertName", m.Name)
			}
		case "fault":
			if len(override.Faults) == 0 {
				return nil, invalidConfigf("signal mapping %q: source fault requires faults", m.Name)
			}
		default:
			return nil, invalidConfigf("signal mapping %q: source must be \"xid\", \"alertmanager\", or \"fault\", got %q", m.Name, m.Spec.Source)
		}
		if err := override.Validate(); err != nil {
			return nil, configurationRule(err)
		}
		overrides = append(overrides, override)
	}
	sort.Slice(overrides, func(i, j int) bool { return overrides[i].Name < overrides[j].Name })
	// A catalog build catches cross-mapping conflicts (duplicate XIDs/alerts).
	if _, err := detect.NewCatalog(overrides); err != nil {
		return nil, configurationRule(err)
	}
	data, err := yaml.Marshal(struct {
		Overrides []config.SignalOverride `yaml:"overrides"`
	}{Overrides: overrides})
	if err != nil {
		return nil, configAt(err, "signal mappings")
	}
	return data, nil
}

// compileNodeConfigs validates the node configs selecting this installation.
// SSH/BMC credential references stay fail-closed until an actuator consumes
// them.
func compileNodeConfigs(installationName string, nodeConfigs []kubeneuronv1alpha1.GPUNodeConfig) ([]byte, error) {
	var nodes []config.NodeConfig
	seen := map[string]string{}
	for i := range nodeConfigs {
		n := &nodeConfigs[i]
		if n.Spec.KubeNeuronRef != installationName {
			continue
		}
		if n.Spec.SSHSecretRef != nil || n.Spec.BMCSecretRef != nil {
			return nil, invalidConfigf("node config %q: sshSecretRef/bmcSecretRef are not supported: no actuator consumes them yet", n.Name)
		}
		if other, dup := seen[n.Spec.NodeName]; dup {
			return nil, invalidConfigf("node configs %q and %q both configure node %q", other, n.Name, n.Spec.NodeName)
		}
		seen[n.Spec.NodeName] = n.Name
		nodes = append(nodes, config.NodeConfig{NodeName: n.Spec.NodeName, Paused: n.Spec.Paused})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeName < nodes[j].NodeName })
	data, err := yaml.Marshal(struct {
		Nodes []config.NodeConfig `yaml:"nodes"`
	}{Nodes: nodes})
	if err != nil {
		return nil, configAt(err, "node configurations")
	}
	return data, nil
}

// compileRecoveryMode compiles spec.mode and spec.automatic. The CRD admits
// the same rules; the compiler applies them again so a policy written before
// the schema (or with validation off) cannot mean more than it says.
func compileRecoveryMode(policy *kubeneuronv1alpha1.GPURemediationPolicy) (recoverymode.Mode, *recoverymode.Settings, error) {
	var mode recoverymode.Mode
	switch policy.Spec.Mode {
	case "":
		mode = recoverymode.Unset
	case "DryRun":
		mode = recoverymode.DryRun
	case "Approval":
		mode = recoverymode.Approval
	case "Automatic":
		mode = recoverymode.Automatic
	default:
		return "", nil, invalidConfigf("policy %q: unknown spec.mode %q", policy.Name, policy.Spec.Mode)
	}
	var settings *recoverymode.Settings
	if auto := policy.Spec.Automatic; auto != nil {
		checkpointWait := time.Duration(0)
		if auto.CheckpointWait != "" {
			d, err := time.ParseDuration(auto.CheckpointWait)
			if err != nil {
				return "", nil, configAt(err, "policy %q: spec.automatic.checkpointWait", policy.Name)
			}
			checkpointWait = d
		}
		cooldown, err := time.ParseDuration(auto.NodeCooldown)
		if err != nil {
			return "", nil, configAt(err, "policy %q: spec.automatic.nodeCooldown", policy.Name)
		}
		settings = &recoverymode.Settings{
			NodeSelector:              copyStringMap(auto.NodeSelector),
			PoolLabel:                 auto.PoolLabel,
			MaxConcurrentNodes:        int(auto.MaxConcurrentNodes),
			MaxConcurrentNodesPerPool: int(auto.MaxConcurrentNodesPerPool),
			CheckpointWait:            checkpointWait,
			NodeCooldown:              cooldown,
			MaxUnhealthyPercent:       int(auto.MaxUnhealthyPercent),
			MinUnhealthyNodes:         int(auto.MinUnhealthyNodes),
			MaxCheckpointAgeMinutes:   auto.MaxCheckpointAgeMinutes,
			AllowUnknownCheckpoint:    auto.AllowUnknownCheckpoint,
			QualifiedProfiles:         slices.Clone(auto.QualifiedProfiles),
			Generation:                policy.Generation,
			EnabledBy:                 auto.EnabledBy,
			EnabledAt:                 auto.EnabledAt.UTC(),
			Acknowledgement:           auto.Acknowledgement,
		}
	}
	if err := recoverymode.Validate(mode, settings); err != nil {
		return "", nil, configAt(configurationRule(err), "policy %q", policy.Name)
	}
	return mode, settings, nil
}

// policyModeName is the CRD spelling of a compiled mode, for status.
func policyModeName(mode recoverymode.Mode) string {
	switch mode.Effective() {
	case recoverymode.DryRun:
		return "DryRun"
	case recoverymode.Automatic:
		return "Automatic"
	default:
		return "Approval"
	}
}

// compileReplacement maps the CRD replacement settings to the runtime ones.
func compileReplacement(spec *kubeneuronv1alpha1.ReplacementSpec) (config.Replacement, error) {
	out := config.Replacement{Strategy: compileStrategy(spec)}
	if spec == nil {
		return out, nil
	}
	out.SuccessorZone = recoverymode.SuccessorZone(spec.SuccessorZone)
	if err := out.SuccessorZone.Validate(); err != nil {
		return out, configurationRule(err)
	}
	if spec.SuccessorTimeout == "" {
		return out, nil
	}
	d, err := time.ParseDuration(spec.SuccessorTimeout)
	if err != nil {
		return out, configAt(err, "replacement.successorTimeout")
	}
	if err := recoverymode.ValidateSuccessorTimeout(d); err != nil {
		return out, configurationRule(err)
	}
	out.SuccessorTimeout = d
	return out, nil
}

// compileInterruption maps the CRD interruption timing to the runtime one.
func compileInterruption(spec *kubeneuronv1alpha1.InterruptionSpec) (config.Interruption, error) {
	if spec == nil || spec.Lead == "" {
		return config.Interruption{}, nil
	}
	d, err := time.ParseDuration(spec.Lead)
	if err != nil {
		return config.Interruption{}, configAt(err, "interruption.lead")
	}
	if err := interruption.ValidateLead(d); err != nil {
		return config.Interruption{}, configurationRule(err)
	}
	return config.Interruption{Lead: d}, nil
}

// compileStrategy maps the CRD spelling to the runtime strategy.
func compileStrategy(spec *kubeneuronv1alpha1.ReplacementSpec) recoverymode.Strategy {
	if spec != nil && spec.Strategy == "RemoveFirst" {
		return recoverymode.RemoveFirst
	}
	return recoverymode.AddFirst
}

// effectivePolicyMode is what a policy's incidents actually get: dry-run while
// the installation is not Enabled, whatever the policy's own mode.
func effectivePolicyMode(installation *kubeneuronv1alpha1.KubeNeuron, mode recoverymode.Mode) string {
	if effectiveExecutionMode(installation.Spec.Safety) != kubeneuronv1alpha1.ExecutionModeEnabled {
		return "DryRun"
	}
	return policyModeName(mode)
}
