// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Agent-side metrics, served from the agent's health listener. The shared
// default registry also exports Go runtime and process collectors.
var (
	// AgentEventsPosted counts fault events the controller accepted, from
	// every detection source, posted live or replayed from the spool.
	AgentEventsPosted = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_agent_events_posted_total",
		Help: "Agent events successfully posted to the controller.",
	})

	// AgentEventsSpooled counts events diverted to the durable spool after a
	// failed post; a growing rate means the controller is unreachable.
	AgentEventsSpooled = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_agent_events_spooled_total",
		Help: "Agent events written to the local spool after a failed post.",
	})

	// AgentSpoolDepth is the current number of spooled, undelivered events.
	AgentSpoolDepth = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "kubeneuron_agent_spool_depth",
		Help: "Events currently queued in the agent's durable spool.",
	})

	// AgentEventsRejected counts events the controller permanently rejected
	// and the agent therefore dropped instead of spooling or replaying: only
	// an answer that carries types.AgentEventRejectedHeader, which the
	// controller sets on a verdict about the payload (conflicting-identity,
	// invalid-vendor, invalid-gpu-index). Any other refusal, a bare 400 or 413 included, is
	// spooled and retried. A nonzero rate means an agent is emitting payloads
	// the controller refuses and detections are being discarded.
	AgentEventsRejected = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_agent_events_rejected_total",
		Help: "Agent events permanently rejected by the controller and dropped.",
	})

	// AgentJournalUnreadableEntries counts journal entries the agent could
	// not read and skipped; the kernel faults in them are lost. No node label:
	// the scrape target names the node.
	AgentJournalUnreadableEntries = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_agent_journal_unreadable_entries_total",
		Help: "Journal entries, files and saved positions the agent could not read and skipped; kernel faults in them are lost.",
	})

	// AgentRegistrationAcks counts durable controller registration
	// acknowledgments; staleness here mirrors the /readyz probe.
	AgentRegistrationAcks = promauto.NewCounter(prometheus.CounterOpts{
		Name: "kubeneuron_agent_registration_acks_total",
		Help: "Durable controller registration acknowledgments received.",
	})

	// AgentDetections counts observed detection signals by their source:
	// "kmsg" (NVRM Xid lines), "kmsg-amd" (amdgpu kernel families),
	// "gpuhealth" (the DCGM/nvidia-smi poll), "amdhealth" (the
	// amd-smi/rocm-smi poll), "aws-neuron-sysfs" (the Neuron sysfs error
	// counters) and "adapter-<vendor>" (the detection stream of an accelerator
	// adapter whose vendor has no native source here; the NVIDIA adapter's
	// stream is not read, kmsg and gpuhealth see the same events). The vendor
	// paths are separate label values on purpose — a dead AMD source is
	// otherwise indistinguishable from a healthy AMD fleet. It counts
	// detections before agent-side deduplication, so the sources can be
	// compared independently.
	AgentDetections = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_agent_detections_total",
		Help: "Accelerator fault detections observed by the agent, by detection source (kmsg, kmsg-amd, gpuhealth, amdhealth, aws-neuron-sysfs).",
	}, []string{"source"})

	// AgentSignalSourceUnavailable describes access to an observation source.
	// A zero says nothing about whether the device itself is healthy.
	AgentSignalSourceUnavailable = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_agent_signal_source_unavailable",
		Help: "Whether an agent observation source is unavailable for the fault class and reason. Zero describes source access only.",
	}, []string{"source", "class", "reason"})

	// AgentHealthSource reports which second-source health probe actually
	// served the most recent poll: "dcgm", "nvidia-smi", or "none". Exactly
	// one label value is 1 at a time.
	//
	// It exists because nothing observable distinguished the three. DCGM is
	// PREFERRED and nvidia-smi is the fallback, so a fleet whose DCGM engine
	// is unreachable degrades silently to a narrower source and looks
	// identical from outside — and the hardware harness had no way to prove
	// the DCGM path had run at all, which is how a phase that proved nothing
	// was reported as evidence that it had.
	AgentHealthSource = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kubeneuron_agent_health_source",
		Help: "Which second-source GPU health probe (dcgm, nvidia-smi, none) served the last poll; 1 for the active source.",
	}, []string{"source"})

	// AgentDetectionsDeduplicated counts detections dropped because an
	// equivalent fault (same GPU and XID) was already emitted within the
	// dedup window — most often the same fault seen by both kmsg and DCGM.
	AgentDetectionsDeduplicated = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kubeneuron_agent_detections_deduplicated_total",
		Help: "Detections suppressed by agent-side deduplication, by the source that was dropped.",
	}, []string{"source"})
)

// SetXIDSourceUnavailable tracks each numeric-XID input separately so a
// working kernel reader does not mask an unavailable DCGM field or vice versa.
func SetXIDSourceUnavailable(source, reason string, unavailable float64) {
	SetXIDSourceVia(source, reason, "", unavailable)
}

// SetXIDSourceVia is SetXIDSourceUnavailable for a kernel source that says
// which kernel log it reads while available.
func SetXIDSourceVia(source, reason, via string, unavailable float64) {
	for _, class := range []types.ProblemClass{
		types.ClassXIDApp, types.ClassECCDBE, types.ClassECCSBERate, types.ClassECCContained,
		types.ClassFellOffBus, types.ClassGSPError, types.ClassNVLink, types.ClassRowRemapFailure, types.ClassRowRemapOK,
	} {
		SetSignalSourceVia(source, class, reason, via, unavailable)
	}
}

type sourceClass struct {
	source string
	class  types.ProblemClass
}

var agentSourceState = struct {
	sync.RWMutex
	rows map[sourceClass]types.AgentSignalSource
}{rows: make(map[sourceClass]types.AgentSignalSource)}

// SetSignalSourceUnavailable records the observation shared by heartbeat reports and metrics.
func SetSignalSourceUnavailable(source string, class types.ProblemClass, reason string, unavailable float64) {
	SetSignalSourceVia(source, class, reason, "", unavailable)
}

// SetSignalSourceVia is SetSignalSourceUnavailable for a kernel source that
// says which kernel log it reads while available. The metric is unchanged.
func SetSignalSourceVia(source string, class types.ProblemClass, reason, via string, unavailable float64) {
	agentSourceState.Lock()
	defer agentSourceState.Unlock()
	AgentSignalSourceUnavailable.WithLabelValues(source, string(class), reason).Set(unavailable)
	row := types.AgentSignalSource{Source: source, Class: class, Available: unavailable == 0, ReadAt: time.Now().UTC()}
	if row.Available {
		row.Via = via
	} else {
		row.Reason = reason
	}
	agentSourceState.rows[sourceClass{source, class}] = row
}

// AgentSignalSources snapshots observations without refreshing their timestamps.
func AgentSignalSources(node string) []types.AgentSignalSource {
	agentSourceState.RLock()
	defer agentSourceState.RUnlock()
	rows := make([]types.AgentSignalSource, 0, len(agentSourceState.rows))
	for _, row := range agentSourceState.rows {
		row.Node = node
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Source == rows[j].Source {
			return rows[i].Class < rows[j].Class
		}
		return rows[i].Source < rows[j].Source
	})
	return rows
}
