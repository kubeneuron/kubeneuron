// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// AlertmanagerWebhook is the payload Alertmanager POSTs to
// /api/v1/webhooks/alertmanager (webhook receiver format, version "4").
type AlertmanagerWebhook struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	Status            string            `json:"status"` // "firing" | "resolved"
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	Alerts            []Alert           `json:"alerts"`
}

// Alert is a single alert inside an Alertmanager webhook payload.
type Alert struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	Fingerprint  string            `json:"fingerprint"`
	GeneratorURL string            `json:"generatorURL"`
}

// alertClassMap maps vmalert rule names (configs/vmalert/gpu-rules.yaml) to
// problem classes. Rules and this map must stay in sync; the loader test
// cross-checks them.
var alertClassMap = map[string]types.ProblemClass{
	"GpuDoubleBitEccVolatile":  types.ClassECCDBE,
	"GpuDoubleBitEccAggregate": types.ClassECCDBEHistory,
	"GpuRowRemapPending":       types.ClassRowRemapOK,
	"GpuRowRemapFailure":       types.ClassRowRemapFailure,
	"GpuRemappedRowsHigh":      types.ClassRowRemapBudget,
	"GpuThermalThrottle":       types.ClassThermal,
	"GpuTempCritical":          types.ClassThermal,
	"GpuPowerBrake":            types.ClassPower,
	"GpuNvlinkCrcErrors":       types.ClassNVLink,
	"GpuPcieReplayHigh":        types.ClassPCIe,
	"GpuExporterDown":          types.ClassExporterDown,
	"KubeNeuronAgentDown":      types.ClassAgentDown,
	// GpuLost/GpuDriverHang/GpuDcgmDiagFailed return together with the agent
	// series that back them; classes ClassGPULost/ClassDriverHang/
	// ClassDiagFailure stay reachable through the XID paths meanwhile.
}

// observeOnlyClasses do not say that an accelerator fails now: agent-down
// and exporter-down report that data stopped arriving, and ecc-dbe-history
// counts errors over the GPU's life. The controller only records and notifies
// them, in every mode and whatever policy binds them: every rung above
// observe would act on a node whose state is unknown (for agent-down through
// the very agent that stopped answering), or on a count of past errors.
var observeOnlyClasses = map[types.ProblemClass]observeOnly{
	types.ClassAgentDown:    {reason: "no data from the node: the agent stopped reporting"},
	types.ClassExporterDown: {reason: "no GPU metrics from the node: the metrics exporter stopped reporting"},
	// The number is the threshold of GpuDoubleBitEccAggregate in
	// configs/vmalert/gpu-rules.yaml; a test reads it from there.
	types.ClassECCDBEHistory: {
		reason:   "the GPU has recorded more than 4 double-bit ECC errors over its lifetime, a record of past errors and not an active fault",
		advice:   "Watch the GPU's remapped rows and plan to replace it. The incident resolves by itself after the alert stops.",
		lifetime: true,
	},
}

// observeOnly is what a class that never starts recovery says about itself.
type observeOnly struct {
	// reason says in one clause why no step runs.
	reason string
	// advice, when set, says what a person can do instead.
	advice string
	// lifetime: the class counts errors over the device's life, so an
	// incident of it can stay open for as long as the GPU stays in the node.
	lifetime bool
}

// ObserveOnly reports whether class never starts recovery, and the one
// sentence that says why.
func ObserveOnly(class types.ProblemClass) (string, bool) {
	c, ok := observeOnlyClasses[class]
	return c.reason, ok
}

// ObserveOnlyAdvice is what a person can do about an incident of an
// observe-only class, or "" when its reason says all there is.
func ObserveOnlyAdvice(class types.ProblemClass) string {
	return observeOnlyClasses[class].advice
}

// AgentStartRefusalParam is the audit parameter in which the controller
// records, on the row that sends an agent-down incident to OBSERVING, the
// start refusal that AgentDoesNotStart says the incident's reason and advice
// for.
const AgentStartRefusalParam = "agent_start_refusal"

// AgentDoesNotStart is the reason and the advice of an agent-down incident
// whose agent does not start, for the start refusal the controller reads
// from the exit code of its Pod: SMIMissing or DriverUnavailable. ok is
// false for any other value, and the incident says what ObserveOnly says.
// The text is the code's, never the agent's own output.
func AgentDoesNotStart(refusal string) (reason, advice string, ok bool) {
	cause := inventory.StartRefusalCause(refusal)
	if cause == "" {
		return "", "", false
	}
	return "no data from the node because its agent does not start: " + cause,
		inventory.StartRefusalIncidentAdvice(refusal) + ".", true
}

// LifetimeCount reports whether class counts errors over the device's life
// instead of reporting a fault now. An incident of such a class can stay open
// for as long as the GPU stays in the node, so it does not mark the node as
// degraded (spec.safety.taintDegradedNodes): the mark would stay as long,
// though the count says nothing about a fault now.
func LifetimeCount(class types.ProblemClass) bool {
	return observeOnlyClasses[class].lifetime
}

// ObservedLifetimeCount reports whether inc only records a lifetime count:
// its class is one and it is observed, with no step to run. Such an incident
// can stay open for months, so kubeneuronctl status and the overview of the
// panel do not count it with the other incidents or colour its GPU; they say
// on one line, LifetimeCountLine, how many GPUs have one. In any other state
// it counts as any incident.
func ObservedLifetimeCount(inc *types.Incident) bool {
	return LifetimeCount(inc.Class) && inc.State == types.StateObserving
}

// LifetimeCountLine is that line for n GPUs. It names double-bit ECC errors,
// the one lifetime count; the panel builds the same text.
func LifetimeCountLine(n int) string {
	list := "kubeneuronctl incidents --class " + string(types.ClassECCDBEHistory) + " --state OBSERVING"
	if n == 1 {
		return "1 GPU has a history of double-bit ECC errors (observed, no action), not counted above. To list its incident, run: " + list
	}
	return strconv.Itoa(n) + " GPUs have a history of double-bit ECC errors (observed, no action), not counted above. To list their incidents, run: " + list
}

// AlertClasses returns every problem class the metric-alert path can produce.
// It is the third detection source beside XIDTable and FaultTable, and it
// exists so a coverage audit can ask "what can this build emit?" without
// hard-coding a list that goes stale the next time a rule is mapped.
func AlertClasses() []types.ProblemClass {
	out := make([]types.ProblemClass, 0, len(alertClassMap))
	seen := make(map[types.ProblemClass]bool, len(alertClassMap))
	for _, class := range alertClassMap {
		if !seen[class] {
			seen[class] = true
			out = append(out, class)
		}
	}
	return out
}

// SignalFromAlert converts a firing alert into a Signal. Resolved alerts and
// unknown alert names return ok=false (unknown names are still worth logging
// by the caller — they usually mean rules and code drifted apart).
func SignalFromAlert(a Alert) (types.Signal, bool) {
	if a.Status != "firing" {
		return types.Signal{}, false
	}
	class, ok := alertClassMap[a.Labels["alertname"]]
	if !ok {
		return types.Signal{}, false
	}
	return signalFromAlertWithClass(a, class, types.SeverityWarning)
}

// signalFromAlertWithClass builds the signal once the class is decided; the
// alert's own severity label wins over the supplied default.
func signalFromAlertWithClass(a Alert, class types.ProblemClass, defaultSeverity types.Severity) (types.Signal, bool) {
	name := a.Labels["alertname"]

	// The alert's own severity label may override the default, but only when it
	// names a severity we actually know. An unknown or spoofed value (e.g. a
	// hand-crafted "emergency" posted at the webhook) must not become an
	// authoritative severity that could drive escalation: fall back to the
	// validated default instead of trusting arbitrary caller-supplied text.
	sev := defaultSeverity
	if s := a.Labels["severity"]; s != "" {
		if candidate := types.Severity(s); validSeverity(candidate) {
			sev = candidate
		}
	}

	gpuIndex, indexKnown := 0, false
	if s := a.Labels["gpu"]; s != "" {
		// 32 bits, as PostgreSQL stores it.
		if n, err := strconv.ParseInt(s, 10, 32); err == nil {
			gpuIndex, indexKnown = int(n), true
		}
	}

	// A device PostgreSQL cannot store would refuse the alert's whole batch,
	// each time the sender repeats it. It is left out rather than cut, as an
	// agent event's is: the alert is then taken as one that did not carry it.
	uuid := a.Labels["UUID"]
	if len(uuid) > maxEventDevice || strings.ContainsRune(uuid, 0) {
		uuid = ""
	}

	// The evidence goes into the audit trail. Only the annotations the
	// shipped rules write are kept, each cut to a bounded length: whoever
	// can post to the webhook chooses the rest.
	evidence := map[string]string{"alertname": name}
	for _, k := range alertEvidenceKeys {
		if v := a.Annotations[k]; v != "" {
			evidence[k] = clip(v, maxAlertEvidence)
		}
	}

	return types.Signal{
		Target: types.Target{
			// dcgm-exporter labels: Hostname/node via relabeling, UUID, gpu
			// index. The instance label is host:port; normalize it to a bare
			// host so alert-path targets match agent-registered node names —
			// otherwise the two ingestion paths open two incidents for one
			// node.
			Node:     firstNonEmpty(a.Labels["node"], a.Labels["Hostname"], hostFromInstance(a.Labels["instance"])),
			GPUUUID:  uuid,
			GPUIndex: gpuIndex,
		},
		Class:      class,
		Severity:   sev,
		Source:     types.SourceAlertmanager,
		Evidence:   evidence,
		ObservedAt: a.StartsAt,

		GPUIndexUnknown: !indexKnown,
	}, true
}

// alertEvidenceKeys are the annotations of the shipped alert rules.
var alertEvidenceKeys = []string{"summary", "description", "runbook_url"}

// maxAlertEvidence bounds one annotation kept from an alert, in bytes.
const maxAlertEvidence = 512

// clip cuts v to limit bytes on a rune boundary and marks the cut with "…".
func clip(v string, limit int) string {
	if len(v) <= limit {
		return v
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(v[cut]) {
		cut--
	}
	return v[:cut] + "…"
}

// validSeverity reports whether s is one of the severities the pipeline
// recognises. It mirrors the set validated for declarative overrides, so an
// alert label can never smuggle in a severity the config plane would reject.
func validSeverity(s types.Severity) bool {
	switch s {
	case types.SeverityInfo, types.SeverityWarning, types.SeverityCritical:
		return true
	default:
		return false
	}
}

// KnownAlertNames returns the alert names this package can map, for
// cross-checking against the shipped vmalert rules.
func KnownAlertNames() []string {
	out := make([]string, 0, len(alertClassMap))
	for k := range alertClassMap {
		out = append(out, k)
	}
	return out
}

// hostFromInstance strips the port from a Prometheus instance label
// (host:port). Bare hosts pass through unchanged.
func hostFromInstance(instance string) string {
	if host, _, err := net.SplitHostPort(instance); err == nil {
		return host
	}
	return instance
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
