// SPDX-License-Identifier: Apache-2.0

// Package evidence builds the incident evidence block from what the Kubernetes
// API shows about a node: where the fault most likely is, the vendor software
// state and the node's network resource. Everything here is shown and recorded;
// nothing here starts, authorises or skips a step.
package evidence

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Window is how close in time incidents of one class on several nodes must
// open to be read as one shared cause.
const Window = 10 * time.Minute

// Component is a vendor component pod recognised by one of its labels.
type Component struct {
	Name string
	// Values are matched against the pod's app, name, k8s-app and
	// app.kubernetes.io/name labels.
	Values []string
	// Required components must run for the software state to be ok: without
	// them pods cannot be given the device.
	Required bool
}

// acceleratorResources are the extended resources a device plugin advertises
// for an accelerator, by prefix.
var acceleratorResources = []string{
	"nvidia.com/gpu",
	"nvidia.com/mig-",
	"amd.com/gpu",
	"aws.amazon.com/neuron",
	"google.com/tpu",
	"gpu.intel.com/",
}

// softwareComponents are the NVIDIA GPU Operator's component pods, the
// device plugin and driver installer GKE manages (k8s-app
// nvidia-gpu-device-plugin and nvidia-driver-installer in kube-system), and
// the standalone device plugins of the other vendors. Only the device plugin
// is required: the driver and the toolkit may come with the node image, and
// the others do not decide whether a pod can see the device.
var softwareComponents = []Component{
	{Name: "driver", Values: []string{"nvidia-driver-daemonset", "nvidia-driver-installer"}},
	{Name: "container-toolkit", Values: []string{"nvidia-container-toolkit-daemonset"}},
	{Name: "device-plugin", Required: true, Values: []string{
		"nvidia-device-plugin-daemonset", "nvidia-device-plugin", "nvidia-device-plugin-ds", "nvidia-gpu-device-plugin",
		"amdgpu-dp-ds", "amdgpu-device-plugin", "neuron-device-plugin-ds", "neuron-device-plugin",
		"intel-gpu-plugin",
	}},
	{Name: "feature-discovery", Values: []string{"gpu-feature-discovery"}},
	{Name: "dcgm", Values: []string{"nvidia-dcgm"}},
	{Name: "dcgm-exporter", Values: []string{"nvidia-dcgm-exporter"}},
	{Name: "validator", Values: []string{"nvidia-operator-validator"}},
}

// networkResources are high-performance network resources a node may
// advertise, by prefix, and networkPlugins the device plugins that advertise
// them.
var (
	networkResources = []string{"vpc.amazonaws.com/efa", "rdma/"}
	networkPlugins   = Component{Name: "network-device-plugin", Values: []string{
		"aws-efa-k8s-device-plugin", "aws-efa-k8s-device-plugin-daemonset", "rdma-shared-dp", "rdma-shared-dp-ds",
	}}
)

// Pod is what the evidence needs of one pod on the node: its labels and
// state, never its name.
type Pod struct {
	Labels map[string]string
	// Running is phase Running; Ready is the Ready condition True.
	Running, Ready bool
}

// Node is what the evidence needs of the node. A nil Node, or PodsErr set,
// is an unread signal.
type Node struct {
	Capacity, Allocatable map[string]int64
	Pods                  []Pod
	PodsErr               error
}

// Software summarises the vendor software state.
func Software(n *Node) types.SoftwareEvidence {
	if n == nil {
		return types.SoftwareEvidence{State: types.EvidenceUnknown, Reason: "the node could not be read"}
	}
	out := types.SoftwareEvidence{Resources: resources(n, acceleratorResources)}
	for _, r := range out.Resources {
		if r.Allocatable < r.Capacity {
			out.State = types.EvidenceDegraded
			out.Reason = fmt.Sprintf("%s: %d of %d devices allocatable; pods cannot use the rest", r.Name, r.Allocatable, r.Capacity)
		}
	}
	if n.PodsErr != nil {
		out.State, out.Reason = worse(out.State, out.Reason, types.EvidenceUnknown, "the pods on the node could not be read")
		return out
	}
	for _, c := range softwareComponents {
		obs, found := component(n.Pods, c)
		if !found {
			if c.Required {
				out.Components = append(out.Components, obs)
				out.State, out.Reason = worse(out.State, out.Reason, types.EvidenceUnknown, "no device plugin pod recognised on the node")
			}
			continue
		}
		out.Components = append(out.Components, obs)
		if obs.State != types.ComponentRunning {
			out.State, out.Reason = worse(out.State, out.Reason, types.EvidenceDegraded, fmt.Sprintf("the %s pod is %s", c.Name, obs.State))
		}
	}
	if len(out.Resources) == 0 {
		out.State, out.Reason = worse(out.State, out.Reason, types.EvidenceDegraded, "the node advertises no accelerator resource")
	}
	if out.State == "" {
		out.State = types.EvidenceOK
	}
	return out
}

// Network summarises the node's high-performance network resource: present
// when advertised and allocatable, missing when its plugin runs or its
// capacity is there but nothing is allocatable, unknown otherwise: a node
// without either may simply have none.
func Network(n *Node) types.NetworkEvidence {
	if n == nil {
		return types.NetworkEvidence{State: types.EvidenceUnknown, Reason: "the node could not be read"}
	}
	out := types.NetworkEvidence{Resources: resources(n, networkResources)}
	if n.PodsErr == nil {
		if obs, found := component(n.Pods, networkPlugins); found {
			out.Plugin = &obs
		}
	}
	allocatable := false
	for _, r := range out.Resources {
		if r.Allocatable > 0 {
			allocatable = true
		}
	}
	switch {
	case allocatable:
		out.State = types.EvidencePresent
	case len(out.Resources) > 0:
		out.State, out.Reason = types.EvidenceMissing, "the network resource has capacity but none is allocatable"
	case out.Plugin != nil:
		out.State, out.Reason = types.EvidenceMissing, "the network device plugin runs but the node advertises no network resource"
	case n.PodsErr != nil:
		out.State, out.Reason = types.EvidenceUnknown, "the pods on the node could not be read"
	default:
		out.State, out.Reason = types.EvidenceUnknown, "the node advertises no high-performance network resource and runs no plugin for one"
	}
	return out
}

// Peer is another open incident considered for grouping. Group is the group
// it already belongs to, if any.
type Peer struct {
	ID       string
	Node     string
	Class    types.ProblemClass
	OpenedAt time.Time
	Group    string
}

// deviceClasses are faults the node's own accelerator reports about itself.
var deviceClasses = map[types.ProblemClass]bool{
	types.ClassECCDBE: true, types.ClassECCSBERate: true, types.ClassECCContained: true,
	types.ClassRowRemapOK: true, types.ClassRowRemapFailure: true, types.ClassRowRemapBudget: true,
	types.ClassNVLink: true, types.ClassFellOffBus: true, types.ClassGSPError: true,
	types.ClassThermal: true, types.ClassPower: true, types.ClassPCIe: true,
	types.ClassDriverHang: true, types.ClassDiagFailure: true,
	types.ClassAcceleratorFault: true,
}

// unknownClasses never place a fault on the node by themselves.
var unknownClasses = map[types.ProblemClass]string{
	types.ClassXIDApp:                   "an application XID is usually the workload, not the node",
	types.ClassAgentDown:                "the agent stopped reporting; that says nothing about the device",
	types.ClassExporterDown:             "the metrics exporter stopped reporting; that says nothing about the device",
	types.ClassECCDBEHistory:            "a count of errors over the GPU's lifetime; that says nothing about a fault now",
	types.ClassAcceleratorUnallocatable: "fewer allocatable devices than the node's capacity; a stopped device plugin and a failed device look the same",
}

// Locate places the fault of an incident of class on node opened at, given
// the other open incidents and the node's software state. The rule, per
// class:
//
//   - the same class on another node within Window: shared. The group is the
//     one a member already belongs to, else the earliest incident; once set
//     it does not change, even when that incident closes;
//   - a device fault (ECC, row remap, NVLink, fell off the bus, GSP, thermal,
//     power, PCIe, driver hang, diagnostic failure): this node;
//   - a lost GPU: this node only while the vendor software is ok, since a
//     device plugin that stopped also loses the device for pods;
//   - an application XID, a silent agent or exporter, a lifetime error
//     count, any other class: unknown.
func Locate(id string, class types.ProblemClass, node string, at time.Time, peers []Peer, software types.SoftwareEvidence) types.LocationEvidence {
	group := []Peer{{ID: id, Node: node, Class: class, OpenedAt: at}}
	nodes := map[string]bool{node: true}
	for _, p := range peers {
		if p.ID == id || p.Class != class || p.Node == "" || p.Node == node {
			continue
		}
		if d := p.OpenedAt.Sub(at); d > Window || d < -Window {
			continue
		}
		group = append(group, p)
		nodes[p.Node] = true
	}
	if len(nodes) > 1 {
		sort.Slice(group, func(i, j int) bool {
			if !group[i].OpenedAt.Equal(group[j].OpenedAt) {
				return group[i].OpenedAt.Before(group[j].OpenedAt)
			}
			return group[i].ID < group[j].ID
		})
		id := group[0].ID
		for _, p := range group {
			if p.Group != "" {
				id = p.Group
				break
			}
		}
		members := make([]string, 0, len(group))
		names := make([]string, 0, len(nodes))
		for _, p := range group {
			members = append(members, p.ID)
		}
		for n := range nodes {
			names = append(names, n)
		}
		slices.Sort(names)
		return types.LocationEvidence{
			Location: types.LocationShared,
			Rule:     fmt.Sprintf("shared: %d nodes, same class, within %d min", len(nodes), int(Window.Minutes())),
			Evidence: []string{"nodes: " + strings.Join(names, ", ")},
			Group:    id,
			Members:  members,
		}
	}
	switch {
	case deviceClasses[class]:
		return types.LocationEvidence{Location: types.LocationThisNode, Rule: "evidence points to this node: its accelerator reported a device fault, and no other node has an open incident of the same class opened within " + fmt.Sprint(int(Window.Minutes())) + " minutes of this one"}
	case class == types.ClassGPULost && software.State == types.EvidenceOK:
		return types.LocationEvidence{Location: types.LocationThisNode, Rule: "evidence points to this node: fewer devices than the inventory while the vendor software is ok, and no other node has an open incident of the same class opened within " + fmt.Sprint(int(Window.Minutes())) + " minutes of this one"}
	case class == types.ClassGPULost:
		return types.LocationEvidence{Location: types.LocationUnknown, Rule: "fewer devices than the inventory while the vendor software is " + string(software.State) + "; pods may not see a device that is there",
			Evidence: nonEmpty(software.Reason)}
	}
	if why, ok := unknownClasses[class]; ok {
		return types.LocationEvidence{Location: types.LocationUnknown, Rule: why}
	}
	return types.LocationEvidence{Location: types.LocationUnknown, Rule: "no rule places this class on the node"}
}

// AgentDoesNotStart is loc with, for an agent-down incident whose fault
// location is unknown by the rule of its class, why the agent on the node
// does not start in place of that rule: the start refusal the controller
// reads from the exit code of its Pod, SMIMissing or DriverUnavailable. The
// location stays unknown. Any other location, class or value leaves loc as
// it is: a shared location keeps the rule of the group, and one for which
// the other open incidents could not be read keeps that rule.
func AgentDoesNotStart(loc types.LocationEvidence, class types.ProblemClass, refusal string) types.LocationEvidence {
	cause := inventory.StartRefusalCause(refusal)
	if class != types.ClassAgentDown || cause == "" || loc.Rule != unknownClasses[class] {
		return loc
	}
	says := "that says nothing about the device"
	if refusal == "DriverUnavailable" {
		says = "that does not tell a driver fault from a device fault"
	}
	loc.Rule = "the agent does not start: " + cause + "; " + says
	return loc
}

// manualRule is the rule of an incident a manual signal opened: an operator
// or a simulation named the class, and nothing on the node reported it.
const manualRule = "a manual signal names the class but does not locate a fault on the node"

// alertRule is the rule of an incident a metric alert opened, until the
// node itself reports the class: whoever holds the webhook token can post
// an alert, and an alert is not the node's own report.
const alertRule = "a metric alert alone does not place the fault on the node; neither the agent nor the node's health profile has reported this class there"

// AlertOnly says whether loc is that of an incident only a metric alert
// reported.
func AlertOnly(loc types.LocationEvidence) bool { return loc.Rule == alertRule }

// ConfirmAction is the audit action of the row that records that a signal
// from the node itself joined an incident a metric alert opened.
const ConfirmAction = "node-confirmed"

// Confirms says whether a signal from source is the node's own report: the
// agent on the node, or the health profile read from its Node.
func Confirms(source types.SignalSource) bool {
	return source == types.SourceAgentEvent || source == types.SourceNodeHealth
}

// Build assembles the evidence block for an incident that a signal from
// source opened. A manual signal never places the fault on the node: the
// class it names is what someone asked for, not what the node reported. A
// metric alert places it there only once the node reports the class too
// (see Latest).
func Build(inc *types.Incident, source types.SignalSource, n *Node, peers []Peer, now time.Time) types.IncidentEvidence {
	sw := Software(n)
	location := Locate(inc.ID, inc.Class, inc.Target.Node, inc.OpenedAt, peers, sw)
	if location.Location == types.LocationThisNode {
		switch source {
		case types.SourceManual:
			location = types.LocationEvidence{Location: types.LocationUnknown, Rule: manualRule}
		case types.SourceAlertmanager:
			location = types.LocationEvidence{Location: types.LocationUnknown, Rule: alertRule}
		}
	}
	return types.IncidentEvidence{
		ObservedAt: now.UTC(),
		Location:   location,
		Software:   sw,
		Network:    Network(n),
	}
}

func resources(n *Node, prefixes []string) []types.ResourceObservation {
	var out []types.ResourceObservation
	for name, capacity := range n.Capacity {
		if capacity <= 0 || !hasPrefix(name, prefixes) {
			continue
		}
		out = append(out, types.ResourceObservation{Name: name, Capacity: capacity, Allocatable: n.Allocatable[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func hasPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if name == p || strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

var componentLabels = []string{"app", "name", "k8s-app", "app.kubernetes.io/name"}

// component finds the component's pod on the node; a running and ready one
// wins over one that is not.
func component(pods []Pod, c Component) (types.ComponentObservation, bool) {
	out := types.ComponentObservation{Name: c.Name, State: types.ComponentMissing}
	found := false
	for _, pod := range pods {
		if !matches(pod.Labels, c.Values) {
			continue
		}
		state := types.ComponentNotReady
		if pod.Running && pod.Ready {
			state = types.ComponentRunning
		}
		if !found || state == types.ComponentRunning {
			out.State = state
		}
		found = true
	}
	return out, found
}

func matches(labels map[string]string, values []string) bool {
	for _, key := range componentLabels {
		if v, ok := labels[key]; ok && slices.Contains(values, v) {
			return true
		}
	}
	return false
}

// worse keeps the first degraded reason: degraded outranks unknown, which
// outranks ok.
func worse(state types.EvidenceState, reason string, next types.EvidenceState, why string) (types.EvidenceState, string) {
	rank := map[types.EvidenceState]int{"": 0, types.EvidenceOK: 0, types.EvidenceUnknown: 1, types.EvidenceDegraded: 2}
	if rank[next] > rank[state] {
		return next, why
	}
	return state, reason
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// regrouped is the fault location of a regrouping row, nil when it does not
// decode. ok is false for any other row.
func regrouped(entry *types.AuditEntry) (loc *types.LocationEvidence, ok bool) {
	raw, ok := entry.Params["fault_location"]
	if !ok {
		return nil, false
	}
	loc = &types.LocationEvidence{}
	if json.Unmarshal([]byte(raw), loc) != nil || loc.Location == "" {
		return nil, true
	}
	return loc, true
}

// UnreadableLocation reports whether the trail has a regrouping row that does
// not decode, for which Latest falls back to an earlier one.
func UnreadableLocation(audit []*types.AuditEntry) bool {
	for _, entry := range audit {
		if entry == nil || !auditRow(entry).Control(AuditAction) {
			continue
		}
		if loc, ok := regrouped(entry); ok && loc == nil {
			return true
		}
	}
	return false
}

// AuditAction is the audit action of an evidence row.
const AuditAction = "evidence"

// Latest returns the last evidence block of an audit trail, with the fault
// location of a later regrouping row. Only the controller's own rows count: a
// playbook step may be named evidence and its start row has the parameters of
// the playbook. A row that does not decode is skipped:
// the earlier block stands, and nothing is invented in its place. Nil when
// none was recorded.
func Latest(audit []*types.AuditEntry) *types.IncidentEvidence {
	var out *types.IncidentEvidence
	var location *types.LocationEvidence
	for i := len(audit) - 1; i >= 0 && out == nil; i-- {
		entry := audit[i]
		if entry == nil || !auditRow(entry).Control(AuditAction) {
			continue
		}
		if location == nil {
			location, _ = regrouped(entry)
		}
		if raw, ok := entry.Params["incident_evidence"]; ok {
			var ev types.IncidentEvidence
			if json.Unmarshal([]byte(raw), &ev) == nil && !ev.ObservedAt.IsZero() {
				out = &ev
			}
		}
	}
	if out != nil && location != nil {
		out.Location = *location
	}
	// The node's own report places the fault of an alert-opened incident on
	// the node, whichever came first: the row is written when the signal
	// joins, the evidence when the incident opens. The other nodes are not
	// read again then, so the rule does not speak of them.
	if out != nil && out.Location.Rule == alertRule {
		if _, who := Confirmer(audit); who != "" {
			out.Location = types.LocationEvidence{Location: types.LocationThisNode,
				Rule: "evidence points to this node: a metric alert reported the class and " + who + " confirmed it on the node"}
		}
	}
	return out
}

// Confirmer returns the source of the node's own report of the class, and
// who that is in the words of the documentation, or "" when the node has not
// reported it.
func Confirmer(audit []*types.AuditEntry) (source, who string) {
	for _, entry := range audit {
		if entry == nil || !confirmationRow(entry) {
			continue
		}
		source = entry.Params["source"]
		if source == string(types.SourceNodeHealth) {
			return source, "the node's health profile"
		}
		return source, "the agent"
	}
	return "", ""
}

func confirmationRow(e *types.AuditEntry) bool {
	return auditRow(e).Control(ConfirmAction)
}

func auditRow(e *types.AuditEntry) auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}
