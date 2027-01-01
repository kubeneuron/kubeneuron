// SPDX-License-Identifier: Apache-2.0

// Package agent wires the kubeneuron-agent: the kmsg kernel-fault watcher
// (NVRM Xid and amdgpu families), the NVML driver, the polled second sources
// (DCGM/nvidia-smi and amd-smi/rocm-smi), the local action executor, and the
// event push loop toward the controller (with a file-backed spool for
// outages).
package agent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	scheduleRand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	// Registers the built-in accelerator adapters.
	_ "github.com/kubeneuron/kubeneuron/internal/accelerator/adapters"
	"github.com/kubeneuron/kubeneuron/internal/accelerator/nvidia"
	"github.com/kubeneuron/kubeneuron/internal/agent/actionjournal"
	"github.com/kubeneuron/kubeneuron/internal/agent/amdhealth"
	"github.com/kubeneuron/kubeneuron/internal/agent/executor"
	"github.com/kubeneuron/kubeneuron/internal/agent/gpuhealth"
	"github.com/kubeneuron/kubeneuron/internal/agent/kmsg"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/agent/spool"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/journal"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/serverlog"
	"github.com/kubeneuron/kubeneuron/pkg/accelerator"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	defaultHealthListenAddress    = ":9402"
	defaultRegistrationInterval   = 30 * time.Second
	defaultRegistrationStaleAfter = 90 * time.Second
	healthShutdownTimeout         = 5 * time.Second
	registrationCapabilityLimit   = 128
	spoolReplayBatchSize          = 64
	// spoolFlushBudget bounds how long one heartbeat tick may spend draining
	// the spool, so a large backlog is drained in minutes without ever
	// starving the registration loop.
	spoolFlushBudget  = 15 * time.Second
	maxTokenFileBytes = 1 << 20
	// nvidiaReportTimeout bounds one observation-only preflight. A wedged
	// driver must leave a failed report to retry later, not hold the agent's
	// registration/event loop indefinitely.
	nvidiaReportTimeout = 15 * time.Second
	// acceleratorProfileResponseLimit bounds a controller response before it
	// is decoded into the narrow profile-binding wire type.
	acceleratorProfileResponseLimit = 64 << 10
	// actionPollInterval is the initial delay after a poll finds no
	// queued work. Polling rides the authenticated channel, so the node
	// needs no listener or serving certificate of its own.
	actionPollInterval       = 5 * time.Second
	maxActionBytes           = 1 << 20
	defaultActionJournalPath = "/var/lib/kube-neuron/actions.jsonl"
	// detectionDedupWindow is how long one underlying fault (same GPU + XID)
	// is remembered so a second detection source cannot re-report it. It is
	// short: a genuinely recurrent fault after this window is a new signal the
	// controller's escalation ladder should still see.
	detectionDedupWindow = 2 * time.Minute
	// startRegistrationRetry and startRegistrationRetries bound how often an
	// agent that has just started registers again while the controller does
	// not see its Pod running yet.
	startRegistrationRetry   = time.Second
	startRegistrationRetries = 5
	// registrationRetryFirst and registrationRetryCeiling bound the quick tries
	// after a registration the controller did not answer, or answered as
	// unavailable: the wait doubles from the first to the ceiling, and is
	// never longer than the registration interval.
	registrationRetryFirst   = 2 * time.Second
	registrationRetryCeiling = 8 * time.Second
)

// NVIDIAObservationConfig explicitly opts a real NVIDIA runtime into the
// versioned, observation-only accelerator report protocol. Enabled alone is
// deliberately insufficient: New also requires the actual nvidia-smi driver,
// so the development Fake driver can never be reported as NVIDIA hardware.
//
// DriverVersion and RuntimeVersion are display/profile metadata. The real
// nvidia-smi driver attests DriverVersion on every preflight, but configured
// RuntimeVersion is never itself runtime evidence: a dedicated local DCGM
// probe must attest an exact match before the report can be ready.
// PartitionTopology is a fail-closed fallback for drivers without a current
// topology probe. The real nvidia-smi driver reads current MIG mode each
// preflight and overrides this configured value.
type NVIDIAObservationConfig struct {
	Enabled        bool
	DriverVersion  string
	RuntimeVersion string
	// DCGMPath identifies the reviewed dcgmi binary used for a bounded local
	// runtime attestation. Empty means dcgmi from PATH.
	DCGMPath string
	// DCGMEndpoint is this node's DCGM host engine, e.g. "10.0.1.7:5555".
	// Empty uses dcgmi's local default. It must name this node: attestation
	// from another node's engine is evidence about the wrong hardware.
	DCGMEndpoint         string
	PartitionTopology    nvidia.PartitionTopology
	ProfileDigest        string
	UseControllerProfile bool
}

// Config configures the agent.
type Config struct {
	// NodeName defaults to the hostname.
	NodeName string
	// ControllerURL is the controller's base URL, e.g. https://controller:8443.
	ControllerURL string
	// Token authenticates requests. TokenFile is preferred because Kubernetes
	// rotates projected Pod-bound tokens in place.
	Token string
	// TokenFile is reread for every request so projected-token rotation does not
	// require an agent restart.
	TokenFile string
	// TLSCAFile verifies the controller's serving certificate. TLSCertFile and
	// TLSKeyFile identify this installation's agent fleet to the controller.
	TLSCAFile   string
	TLSCertFile string
	TLSKeyFile  string
	// AllowInsecureHTTP exists only for explicitly configured local development
	// stacks. The operator never enables it.
	AllowInsecureHTTP bool
	// SpoolPath is the on-disk event queue, default /var/lib/kube-neuron/spool.jsonl.
	SpoolPath string
	// JournalDir is the read-only mount of the node's systemd journal
	// directory, or empty when the agent has none. The agent reads kernel
	// entries from it when it cannot read /dev/kmsg.
	JournalDir string
	// JournalOpen opens the journal reader; nil when the build has none.
	JournalOpen journal.OpenReader
	// ActionJournalPath is the crash-safe write-ahead journal for remediation
	// actions, default /var/lib/kube-neuron/actions.jsonl. It must remain on
	// durable node-local storage: a restarted agent uses it to avoid replaying
	// an action whose side effect may already have happened.
	ActionJournalPath string
	// NeuronSysfsRoot is where the AWS Neuron driver's devices are read,
	// default neuronsysfs.DefaultRoot; tests point it at a synthetic tree.
	NeuronSysfsRoot string
	// ScriptsDir holds operator-provisioned remediation scripts, default
	// /etc/kube-neuron/scripts.
	ScriptsDir string
	// RebootCommand overrides how the host is rebooted. Empty uses the default,
	// which enters PID 1's namespaces and asks systemd. Set it for hosts with a
	// different init; it is never derived from a playbook or action parameter.
	RebootCommand []string
	// EnableDestructiveActions statically PINS the agent armed for its whole
	// process lifetime (a bare-metal or lab override; it requires the real
	// nvidia-smi driver). When false — the operator-managed default — the
	// agent boots UNARMED and adopts the controller-served arming answer
	// delivered with every v2 registration response, computed from
	// spec.safety.destructiveExecution.nodeSelector against this node's
	// labels. Every action still passes the controller's safety, capability,
	// and approval gates; this is the node-local boundary.
	EnableDestructiveActions bool
	// NodeLevelActions permits queued host actions, independently of destructive arming.
	NodeLevelActions bool
	// HealthListenAddress is the address serving /livez and /readyz.
	HealthListenAddress string
	// RegistrationInterval controls durable registration retries/heartbeats.
	RegistrationInterval time.Duration
	// RegistrationStaleAfter is how long the most recent durable controller
	// acknowledgment keeps /readyz ready.
	RegistrationStaleAfter time.Duration
	// NVIDIAObservation controls an optional NVIDIA runtime report. It has no
	// relationship to action execution or /readyz: report delivery failures
	// are retried independently and can never make this agent ready or execute
	// a remediation action.
	NVIDIAObservation NVIDIAObservationConfig
	// Adapters enables registered accelerator adapters by vendor (see
	// internal/accelerator/adapters). A vendor absent from this map, or
	// present with Enabled false, is not built. NVIDIA is also enabled by
	// NVIDIAObservation.Enabled, whose settings keep working unchanged; its
	// Options are merged over the NVIDIA settings. Like NVIDIAObservation,
	// adapters are observation-only and can never make this agent ready or
	// execute an action.
	Adapters map[accelerator.Vendor]AdapterConfig
	// AMDDetection controls the optional AMD detection source. Like every
	// other second source it is observation-only and can never execute an
	// action.
	AMDDetection AMDDetectionConfig
}

// AMDDetectionConfig opts a node into the AMD detection source. Enabled alone
// is deliberately insufficient: New also requires amd-smi or rocm-smi to
// actually resolve on the node, so a declaration in a DaemonSet manifest can
// never turn a node with no AMD tooling into a source of AMD faults. That is
// the same real-binary-evidence rule the NVIDIA paths follow — there is no fake
// AMD driver to fall back to, by design.
type AMDDetectionConfig struct {
	Enabled bool
	// AMDSMIPath and ROCmSMIPath name the binaries; empty uses PATH lookup of
	// "amd-smi" / "rocm-smi". A binary that does not resolve stays disabled.
	AMDSMIPath  string
	ROCmSMIPath string
	// ThermalCriticalC is the hotspot temperature at or above which a reading
	// becomes a thermal fault. Zero (the
	// default) means a bare temperature is never promoted to a fault, because
	// the critical value is SKU-specific and this code cannot know it.
	ThermalCriticalC float64
	// CorrectableRateMinDelta is how many new corrected ECC errors must
	// accumulate before the rate fault reports again; zero uses the package
	// default.
	CorrectableRateMinDelta uint64
	// XGMILinkMinDelta is kept for configuration compatibility. It has no
	// effect in this release: XGMI link errors are not read from amd-smi.
	XGMILinkMinDelta uint64
	// BadPageThreshold is the retired-page count at or above which the device
	// is reported as out of spare memory rather than as having retired a page
	// successfully. Zero (the default) never makes that claim, because the
	// bad-page budget is SKU-specific and this code cannot know it. Retired
	// pages are read only from rocm-smi in this release, so it has no effect
	// while amd-smi answers.
	BadPageThreshold uint64
}

// Agent is the per-node daemon.
type Agent struct {
	cfg      Config
	driver   nvml.GPUDriver
	executor *executor.Executor
	// servedArmedWithoutGPU is set once an agent without an NVIDIA GPU has
	// said that the controller served it an armed answer, and cleared by an
	// unarmed answer, so that it says so again only when the answer changes.
	servedArmedWithoutGPU atomic.Bool
	// servedArmedNotReal is the same for an agent whose GPU driver is not
	// the real nvidia-smi, as with node-level actions off.
	servedArmedNotReal atomic.Bool
	// dcgmAttested is whether the last accelerator report found DCGM's GPUs
	// to be the inventory's. Only then does quiesce read DCGM's persistence
	// mode; see dcgmPersistenceModeNow.
	dcgmAttested atomic.Bool
	// armed is the LIVE arming state the executor consults per dispatch.
	// Seeded from cfg.EnableDestructiveActions; when that flag is false, each
	// v2 registration response's controller-served answer is adopted here. A
	// true flag PINS it for the process lifetime (a bare-metal override).
	armed   *atomic.Bool
	spool   *spool.Spool
	journal *actionjournal.Journal
	// journalLock remains held for the Agent lifetime. It ensures two local
	// processes cannot concurrently act on the same durable journal.
	journalLock          *os.File
	missingKernelLogOnce sync.Once
	// journalOpenErr is the last journal open failure logged.
	journalOpenErr string
	watcher        *kmsg.Watcher
	// journalSource reads kernel entries from the journal mount; nil when
	// the agent has none.
	journalSource *kmsg.JournalSource
	// kernelBoot is the boot-read record both kernel log sources share; its
	// key names their events.
	kernelBoot *kmsg.BootRecord
	// kmsgReadable and journalReadable are the two kernel log sources'
	// last state, owned by the Run loop.
	kmsgReadable, journalReadable bool
	// journalSkip is when the journal source last skipped an entry it could
	// not read; the source reports journal-unreadable for journalSkipHold
	// after it. Written by the journal goroutine, read by the Run loop.
	journalSkipMu    sync.Mutex
	journalSkipAt    time.Time
	journalSkipped   chan struct{}
	journalSkipShown bool
	health           *gpuhealth.Watcher
	amdHealth        *amdhealth.Watcher
	neuron           *neuronSysfs
	client           *http.Client
	log              *slog.Logger
	nvidia           *nvidiaObservation

	// heldKernel is the /dev/kmsg events neither posted nor spooled, oldest
	// first, which the retry tick sends again. Only the Run loop uses it.
	heldKernel []kmsg.Event

	// adapters holds one entry per enabled, registered accelerator adapter,
	// in registry order, including adapters that failed to build (which fail
	// closed for their own vendor only).
	adapters []*adapterRuntime

	bootIDOnce sync.Once
	bootID     string
	// foreignVendorOnce keeps the "no inventory for this vendor" warning to one
	// line per process; the limitation is permanent, so repeating it per event
	// would only bury the events themselves.
	foreignVendorOnce sync.Once

	// detectionMu guards the short-window deduplication of detections across
	// every source (kmsg, the DCGM/nvidia-smi poll, the amd-smi/rocm-smi poll),
	// so one underlying fault seen by more than one does not open two
	// incidents.
	detectionMu   sync.Mutex
	detectionSeen map[string]time.Time

	registrationMu       sync.Mutex
	lastRegistrationAck  time.Time
	registrationAckSeq   uint64
	registrationLost     bool
	firstRegistrationTry time.Time
	// registrationFailedSince is when the registrations that failed since the
	// last acknowledged one began to fail; zero while the last one succeeded.
	registrationFailedSince time.Time
	startRetry              time.Duration
	now                     func() time.Time
	listen                  func(network, address string) (net.Listener, error)
}

// nvidiaPreflighter makes report construction testable without treating a
// Fake GPUDriver as an actual NVIDIA runtime. Production construction is
// guarded in New by the concrete nvidia-smi driver check below.
type nvidiaPreflighter interface {
	Preflight(context.Context) nvidia.PreflightReport
}

type runtimeVersionProber interface {
	Version(context.Context) (string, error)
	GPUCount(context.Context) (int, error)
}

// persistenceModeReader is the optional part of a runtime prober that reads
// each GPU's persistence mode by UUID as DCGM sees it. DiscoverGPUs stands in
// for GPUCount and also maps DCGM's GPU IDs to UUIDs for PersistenceModes.
type persistenceModeReader interface {
	DiscoverGPUs(context.Context) (int, map[int]string, error)
	PersistenceModes(context.Context, map[int]string) (map[string]bool, error)
}

// persistenceModeReadEvery is how long a DCGM persistence mode reading is
// reused before the next one. A reading takes `dcgmi dmon` about two
// seconds, and the mode seldom changes, so it is not taken at every report.
const persistenceModeReadEvery = 2 * time.Minute

type nvidiaObservation struct {
	preflight                nvidiaPreflighter
	runtimeProber            runtimeVersionProber
	dcgmPath                 string
	driverVersion            string
	runtimeVersion           string
	profileDigest            string
	useControllerProfile     bool
	useObservedDriverVersion bool

	// The last DCGM persistence mode reading, the GPU IDs it was read for,
	// and when; see dcgmPersistenceModes.
	persistenceModes  map[string]bool
	persistenceGPUIDs map[int]string
	persistenceReadAt time.Time
}

// New assembles an agent.
func New(cfg Config, driver nvml.GPUDriver, log *slog.Logger) (*Agent, error) {
	if cfg.EnableDestructiveActions {
		if _, realSMI := driver.(*nvml.SMI); !realSMI {
			// Defense in depth beside the CLI guard: no constructor path may
			// arm destructive actions against a driver that fakes success.
			return nil, fmt.Errorf("destructive actions require the real nvidia-smi driver")
		}
	}
	if cfg.NVIDIAObservation.UseControllerProfile && !cfg.NVIDIAObservation.Enabled {
		return nil, fmt.Errorf("NVIDIA controller profile requires NVIDIA observation to be enabled")
	}
	if cfg.NVIDIAObservation.UseControllerProfile && strings.TrimSpace(cfg.NVIDIAObservation.ProfileDigest) != "" {
		return nil, fmt.Errorf("NVIDIA controller profile and static profile digest are mutually exclusive")
	}
	if cfg.NodeName == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		cfg.NodeName = host
	}
	client, err := controllerHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.SpoolPath == "" {
		cfg.SpoolPath = "/var/lib/kube-neuron/spool.jsonl"
	}
	if cfg.ActionJournalPath == "" {
		cfg.ActionJournalPath = defaultActionJournalPath
	}
	if cfg.HealthListenAddress == "" {
		cfg.HealthListenAddress = defaultHealthListenAddress
	}
	if cfg.RegistrationInterval == 0 {
		cfg.RegistrationInterval = defaultRegistrationInterval
	}
	if cfg.RegistrationInterval < 0 {
		return nil, fmt.Errorf("registration interval must be positive")
	}
	if cfg.RegistrationStaleAfter == 0 {
		cfg.RegistrationStaleAfter = defaultRegistrationStaleAfter
	}
	if cfg.RegistrationStaleAfter < cfg.RegistrationInterval {
		return nil, fmt.Errorf("registration stale-after must be at least the registration interval")
	}
	// Acquire the node-singleton lock BEFORE opening (and self-healing) the spool.
	// The spool's torn-tail repair truncates an uncommitted tail; if a second
	// agent ran that repair while the first was mid-Append, it could truncate the
	// running agent's in-flight tail and the first agent's fsync would then
	// "succeed" on a record that no longer exists, letting the cursor ack an event
	// that was silently lost. Holding the exclusive lock first means only one
	// agent ever repairs or writes the spool. Linux releases the flock on process
	// death, so a genuinely dead prior agent does not wedge startup.
	journalLock, err := acquireActionJournalLock(cfg.ActionJournalPath)
	if err != nil {
		return nil, fmt.Errorf("locking action journal: %w", err)
	}
	sp, err := spool.Open(cfg.SpoolPath)
	if err != nil {
		_ = releaseActionJournalLock(journalLock)
		return nil, fmt.Errorf("opening spool: %w", err)
	}
	sp.Logger = log
	metrics.AgentSpoolDepth.Set(float64(sp.Len()))
	journal, err := actionjournal.Open(cfg.ActionJournalPath)
	if err != nil {
		_ = releaseActionJournalLock(journalLock)
		return nil, fmt.Errorf("opening action journal: %w", err)
	}
	if lines := journal.RecoveredLines(); len(lines) > 0 {
		// Where, not what: a record holds the action's lease token.
		log.Warn("recovered action journal lines that began with a failed append; rewrote the journal with one record per line",
			"path", cfg.ActionJournalPath, "lines", lines)
	}
	armed := &atomic.Bool{}
	armed.Store(cfg.EnableDestructiveActions)
	// The quiesce cross-check reads DCGM through the agent built below.
	var self *Agent
	exec := executor.NewWithOptions(driver, executor.Options{
		Armed: armed.Load,
		DCGMPersistenceMode: func(ctx context.Context, gpuUUID string) (bool, bool) {
			return self.dcgmPersistenceModeNow(ctx, gpuUUID)
		},
	})
	if cfg.ScriptsDir != "" {
		exec.ScriptsDir = cfg.ScriptsDir
	}
	if len(cfg.RebootCommand) != 0 {
		exec.RebootCommand = append([]string(nil), cfg.RebootCommand...)
	}
	// The diagnostic runs the client and engine that attestation uses.
	exec.DCGMClientPath = cfg.NVIDIAObservation.DCGMPath
	exec.DCGMEndpoint = cfg.NVIDIAObservation.DCGMEndpoint
	if cfg.EnableDestructiveActions {
		// A node that cannot reboot must say so now, not after an operator has
		// approved the most destructive step a playbook has. Reachability is
		// environment-specific, so this reports rather than refuses to start:
		// every other destructive action stays available.
		if err := exec.PreflightReboot(context.Background()); err != nil {
			log.Error("host reboot mechanism is not reachable; Reboot steps on this node will fail",
				"command", strings.Join(exec.RebootCommand, " "), "err", err)
		} else {
			log.Info("host reboot mechanism verified", "command", strings.Join(exec.RebootCommand, " "))
		}
	}
	watcher := kmsg.NewWatcher()
	// Persist the kmsg resume cursor beside the spool on durable node-local
	// storage, so a restart resumes from the last consumed XID instead of
	// seeking to the tail and silently dropping everything printed while down.
	watcher.CursorPath = filepath.Join(filepath.Dir(cfg.SpoolPath), "kmsg-cursor.json")
	watcher.Logger = log
	agent := &Agent{
		cfg:         cfg,
		driver:      driver,
		executor:    exec,
		armed:       armed,
		spool:       sp,
		journal:     journal,
		journalLock: journalLock,
		watcher:     watcher,
		client:      client,
		log:         log,
		startRetry:  startRegistrationRetry,
		now:         time.Now,
		listen:      net.Listen,
	}
	self = agent
	// Bind the kmsg cursor to the current boot. /dev/kmsg sequence numbers
	// restart near zero after a reboot, so a cursor from a prior boot must not
	// suppress the new boot's XIDs; a boot-ID mismatch makes the watcher fail
	// safe to tail-seek. Reuses the same host boot-ID source as registration.
	watcher.BootID = agent.currentBootID()
	if cfg.JournalDir != "" {
		agent.journalSource = &kmsg.JournalSource{
			Dir:        cfg.JournalDir,
			Open:       cfg.JournalOpen,
			CursorPath: filepath.Join(filepath.Dir(cfg.SpoolPath), "journal-cursor.json"),
			Logger:     log,
			BootID:     agent.currentBootID(),
		}
		agent.journalSkipped = make(chan struct{}, 1)
		agent.journalSource.Unreadable = agent.journalUnreadable
	}
	// A boot no agent has read yet is read from KernelLogCatchUp before the
	// first source opens, so a fault printed between boot and then opens an
	// incident. The record is written only when a source opens, so an agent
	// without a kernel log source leaves the boot to the next one.
	if cfg.SpoolPath != "" {
		boot := &kmsg.BootRecord{Path: filepath.Join(filepath.Dir(cfg.SpoolPath), "kernel-log-boot.json"), BootID: agent.currentBootID(), Logger: log}
		watcher.Boot = boot
		agent.kernelBoot = boot
		if agent.journalSource != nil {
			agent.journalSource.Boot = boot
		}
	}
	// An external hostengine can supply numeric XIDs without a local SMI driver.
	// Only use local inventory to resolve a GPU when that driver is real.
	smi, localSMI := driver.(*nvml.SMI)
	var smiPath string
	if localSMI {
		smiPath = smi.Path
	}
	health := gpuhealth.New(cfg.NodeName, cfg.NVIDIAObservation.DCGMPath, cfg.NVIDIAObservation.DCGMEndpoint, smiPath)
	if localSMI || (health.DCGMEndpoint != "" && health.DCGMPath != "") {
		health.Logger = log
		if localSMI {
			health.ResolveGPU = agent.resolveGPUByIndex
		}
		// Persist which retained XIDs have already been emitted, beside the spool
		// and kmsg cursor, boot-scoped like the cursor. Without this a routine
		// agent restart re-emits DCGM's retained last-XID on every node and
		// re-opens incidents for long-remediated faults.
		health.StatePath = filepath.Join(filepath.Dir(cfg.SpoolPath), "gpuhealth-state.json")
		health.BootID = agent.currentBootID()
		agent.health = health
	}
	if health.DCGMEndpoint != "" && health.DCGMPath == "" {
		// The endpoint alone reads nothing: only a DCGM client polls it.
		log.Warn("spec.agent.hostTooling.dcgmEndpoint is set but no DCGM client found; DCGM is not read on this node (spec.agent.hostTooling.dcgmiPath names the client)",
			"dcgmi_path", cfg.NVIDIAObservation.DCGMPath)
	}
	// The AMD detection source is independent of the NVIDIA driver: an AMD node
	// runs no nvidia-smi, so gating it on the NVIDIA runtime would make it
	// permanently dead exactly where it is needed. Its evidence gate is its own
	// tooling, checked below, and it never touches the executor.
	if cfg.AMDDetection.Enabled {
		amd := amdhealth.New(cfg.NodeName, amdToolPath(cfg.AMDDetection.AMDSMIPath, "amd-smi"),
			amdToolPath(cfg.AMDDetection.ROCmSMIPath, "rocm-smi"))
		if !amd.Enabled() {
			// Requested but impossible. A source that polls nothing forever
			// looks like coverage on a dashboard, so refuse it out loud instead
			// of wiring a permanently silent watcher.
			log.Warn("AMD detection requested but disabled: neither amd-smi nor rocm-smi is present on this node")
		} else {
			amd.Logger = log
			amd.ThermalCriticalC = cfg.AMDDetection.ThermalCriticalC
			amd.CorrectableRateMinDelta = cfg.AMDDetection.CorrectableRateMinDelta
			amd.XGMILinkMinDelta = cfg.AMDDetection.XGMILinkMinDelta
			amd.BadPageThreshold = cfg.AMDDetection.BadPageThreshold
			// Which standing faults were delivered in this boot, beside the
			// spool, so a restart does not report one that still stands again.
			amd.StatePath = filepath.Join(filepath.Dir(cfg.SpoolPath), "amdhealth-sent.json")
			amd.BootID = agent.currentBootID()
			agent.amdHealth = amd
			log.Info("AMD detection source enabled", "amd_smi", amd.AMDSMIPath, "rocm_smi", amd.ROCmSMIPath,
				"thermal_critical_c", cfg.AMDDetection.ThermalCriticalC)
		}
	}
	agent.buildAdapters(cfg, driver)
	agent.neuron = agent.newNeuronSysfs(cfg.NeuronSysfsRoot, filepath.Dir(cfg.ActionJournalPath))
	return agent, nil
}

// amdToolPath falls back to the bare tool name so amdhealth resolves it on
// PATH. An empty configured path must not disable the tool silently — that
// would make the default configuration a no-op source.
func amdToolPath(configured, defaultName string) string {
	if p := strings.TrimSpace(configured); p != "" {
		return p
	}
	return defaultName
}

// acquireActionJournalLock takes an exclusive, process-scoped lock on the
// companion journal lock file. Linux releases a flock automatically if the
// process dies, while a second live agent fails closed instead of racing the
// first agent's executor.
func acquireActionJournalLock(journalPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(journalPath), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(journalPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func releaseActionJournalLock(lock *os.File) error {
	if lock == nil {
		return nil
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		_ = lock.Close()
		return err
	}
	return lock.Close()
}

func controllerHTTPClient(cfg Config) (*http.Client, error) {
	parsed, err := url.Parse(cfg.ControllerURL)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("controller URL must be an absolute HTTP(S) URL")
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	switch parsed.Scheme {
	case "http":
		if !cfg.AllowInsecureHTTP {
			return nil, fmt.Errorf("plain HTTP controller URL requires explicit insecure development mode")
		}
		if cfg.TLSCAFile != "" || cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" {
			return nil, fmt.Errorf("TLS files cannot be combined with a plain HTTP controller URL")
		}
	case "https":
		if cfg.Token == "" && cfg.TokenFile == "" {
			return nil, fmt.Errorf("HTTPS controller authentication requires a token or token file")
		}
		if cfg.Token != "" && cfg.TokenFile != "" {
			return nil, fmt.Errorf("controller token and token file are mutually exclusive")
		}
		if cfg.TLSCAFile == "" || cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
			return nil, fmt.Errorf("HTTPS controller authentication requires CA, client certificate, and client key files")
		}
		caPEM, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("read controller CA: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("controller CA file contains no certificates")
		}
		metrics.RecordCertBundleExpiry("controller-server-ca", caPEM)
		certificate, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load agent client certificate: %w", err)
		}
		if leafPEM, err := os.ReadFile(cfg.TLSCertFile); err == nil {
			metrics.RecordCertBundleExpiry("fleet-client-leaf", leafPEM)
		}
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      roots,
			Certificates: []tls.Certificate{certificate},
		}}
	default:
		return nil, fmt.Errorf("controller URL scheme must be https")
	}
	return client, nil
}

var ErrDriverInitialization = errors.New("nvml init")

// Run starts the agent loops and blocks until ctx is done.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.driver.Init(); err != nil {
		return fmt.Errorf("%w: %w", ErrDriverInitialization, err)
	}
	defer func() { _ = a.driver.Shutdown() }()

	healthServer, healthErr, err := a.startHealthServer()
	if err != nil {
		return err
	}
	defer a.shutdownHealthServer(healthServer)

	if err := a.registerAtStart(ctx); err != nil {
		a.log.Warn("initial registration failed, will retry", "reason", registrationFailureReason(err))
	}
	a.reportNVIDIA(ctx)
	a.reportAdapters(ctx)
	a.readNeuron(ctx)
	adapterEvents := a.watchAdapterDetections(ctx)
	a.pollAdapterDetections(ctx)

	metrics.SetXIDSourceUnavailable("nvidia-dcgm", "xid-field-unavailable", 1)
	events, err := a.watcher.Watch(ctx)
	a.kmsgReadable = err == nil
	if err != nil {
		// Non-fatal: the retry tick below keeps reopening the watcher.
		a.logKernelOpenError(err)
	}
	journalEvents := a.openJournal(ctx)
	a.reportKernelLog()
	a.reportSignalSources(ctx)

	// The DCGM/nvidia-smi second source polls on its own schedule. It never
	// returns an error (an unusable source degrades to observed-only), and a
	// nil channel simply never fires in the select below.
	var healthEvents <-chan types.AgentEvent
	if a.health != nil {
		if ch, herr := a.health.Watch(ctx); herr != nil {
			a.log.Error("gpu health second source unavailable", "err", herr)
		} else {
			healthEvents = ch
		}
	}

	// The AMD source is wired exactly like the NVIDIA one: same event type,
	// same handler, same dedup. Its only distinction downstream is the metric
	// label, so a fleet can see which vendor's tooling is actually reporting.
	var amdEvents <-chan types.AgentEvent
	if a.amdHealth != nil {
		if ch, aerr := a.amdHealth.Watch(ctx); aerr != nil {
			a.log.Error("AMD detection source unavailable", "err", aerr)
		} else {
			amdEvents = ch
		}
	}

	// Queued actions execute on their own loop: a long-running action (a
	// reset or reboot) must not stall event capture or heartbeats.
	go a.actionLoop(ctx)
	go a.cleanActionJournal(ctx, actionJournalCleanInterval)

	retry := time.NewTimer(time.Duration(scheduleRand.Float64() * float64(a.cfg.RegistrationInterval)))
	defer retry.Stop()
	// After a registration the controller did not answer, or answered as
	// unavailable, the agent registers again when reregister fires, sooner than
	// the next tick, and the ticks leave registering to it until then.
	var reregister <-chan time.Time
	failedRegistrations := 0

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-healthErr:
			if err == nil {
				return fmt.Errorf("health server stopped unexpectedly")
			}
			return fmt.Errorf("health server: %w", err)
		case ev, ok := <-events:
			if !ok {
				// Watcher died; the retry tick reopens it. Detection must
				// never silently stay dark until an agent restart.
				events = nil
				a.kmsgReadable = false
				a.reportKernelLog()
				a.log.Error("kmsg watcher stopped, will reopen")
				continue
			}
			a.deliverKernelEvent(ctx, ev)
		case ev, ok := <-journalEvents:
			if !ok {
				journalEvents = nil
				a.journalReadable = false
				a.reportKernelLog()
				a.log.Error("journal kernel log source stopped, will reopen")
				continue
			}
			// The batch's cursor advances only when every event of it was
			// accepted or spooled; an abandoned one reads the batch again.
			if a.handleKernelEvent(ctx, ev) {
				_ = ev.Acknowledge()
			} else {
				ev.Abandon()
			}
		case <-a.journalSkipped:
			a.reportKernelLog()
		case ev, ok := <-healthEvents:
			if !ok {
				// The second source stopped; kmsg remains the primary path.
				// Detection must not silently go dark, so this is loud.
				healthEvents = nil
				a.log.Error("gpu health second source stopped")
				continue
			}
			a.deliverGPUHealthEvent(ctx, ev)
		case ev, ok := <-amdEvents:
			if !ok {
				// Same rule as the NVIDIA second source: a source going dark is
				// loud, because silence is indistinguishable from health.
				amdEvents = nil
				a.log.Error("AMD detection source stopped")
				continue
			}
			a.deliverAMDHealthEvent(ctx, ev)
		case ev, ok := <-adapterEvents:
			if !ok {
				// Every adapter stream has ended. Polling continues on the tick.
				adapterEvents = nil
				a.log.Error("accelerator adapter detection streams stopped")
				continue
			}
			a.handleDetection(ctx, ev.event, ev.source)
		case <-retry.C:
			retry.Reset(jitteredDelay(a.cfg.RegistrationInterval, a.cfg.RegistrationInterval/10, a.cfg.RegistrationInterval+a.cfg.RegistrationInterval/10, scheduleRand.Float64()))
			if events == nil && ctx.Err() == nil {
				if ch, err := a.watcher.Watch(ctx); err != nil {
					a.logKernelOpenError(err)
				} else {
					a.log.Info("kmsg watcher reopened")
					events = ch
					a.kmsgReadable = true
					a.reportKernelLog()
				}
			}
			if a.journalSource != nil && a.journalSkipHeld() != a.journalSkipShown {
				// The hold after the last skipped entry ended.
				a.reportKernelLog()
			}
			if journalEvents == nil && a.journalSource != nil && ctx.Err() == nil {
				if journalEvents = a.openJournal(ctx); journalEvents != nil {
					a.reportKernelLog()
				}
			}
			if reregister == nil {
				failedRegistrations, reregister = a.heartbeat(ctx, failedRegistrations)
			}
			a.reportSignalSources(ctx)
			a.reportNVIDIA(ctx)
			a.reportAdapters(ctx)
			a.readNeuron(ctx)
			a.pollAdapterDetections(ctx)
			a.retryKernelEvents(ctx)
			a.flushSpool(ctx)
		case <-reregister:
			failedRegistrations, reregister = a.heartbeat(ctx, failedRegistrations)
		}
	}
}

// actionJournalCleanInterval is how often the agent removes the content of the
// reported actions past their retention from its action journal: it is gone at
// most this long after the retention ends while the agent runs.
const actionJournalCleanInterval = time.Hour

// cleanActionJournal removes it once at the start, for the time the agent
// was not running, and then on every interval until ctx ends.
func (a *Agent) cleanActionJournal(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		if removed, err := a.journal.RemoveExpiredContent(); err != nil {
			a.log.Warn("removing the content of old reported actions from the action journal failed, will retry", "err", err)
		} else if removed > 0 {
			a.log.Info("removed the content of old reported actions from the action journal", "actions", removed)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

// heartbeat registers the agent and returns how many registrations in a row
// have failed. After one the controller did not answer, or answered as
// unavailable, it also returns when to try again: sooner than the next tick,
// so that the agent is acknowledged within seconds of the controller coming
// back. After any other failure, including an answer that asks the agent to
// wait with Retry-After, the next tick tries again.
func (a *Agent) heartbeat(ctx context.Context, failed int) (int, <-chan time.Time) {
	err := a.register(ctx)
	if err == nil {
		return 0, nil
	}
	a.log.Debug("registration heartbeat failed", "err", err)
	failed++
	if !controllerUnavailable(err) {
		return failed, nil
	}
	return failed, time.After(registrationRetryDelay(failed, a.cfg.RegistrationInterval, scheduleRand.Float64()))
}

// registrationRetryDelay is the wait before the quick registration try after
// failed ones in a row: registrationRetryFirst after the first, doubled after
// each further one up to registrationRetryCeiling but never longer than the
// registration interval, and up to a half shorter or longer at random but
// never longer than the ceiling. The wide spread keeps agents whose
// registrations failed at the same moment, such as at a common timeout, from
// all trying again in the same second.
func registrationRetryDelay(failed int, interval time.Duration, draw float64) time.Duration {
	ceiling := min(registrationRetryCeiling, interval)
	delay := registrationRetryFirst
	for i := 1; i < failed && delay < ceiling; i++ {
		delay *= 2
	}
	delay = min(delay, ceiling)
	return jitteredDelay(delay, delay/2, ceiling, draw)
}

// controllerUnavailable reports whether a failed registration means that the
// controller is not there to answer: the request got no answer, or a 5xx one
// that does not ask the agent to wait with Retry-After. A proxy in front of
// the controller may ask so.
func controllerUnavailable(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		return status.code >= http.StatusInternalServerError && !status.retryAfter
	}
	return noAnswer(err)
}

// noAnswer reports whether err is a request to the controller that got no
// answer: the agent could not connect, or the connection failed or timed out.
func noAnswer(err error) bool {
	var request *url.Error
	return errors.As(err, &request)
}

// registrationFailureReason says why a registration failed without the
// controller's address. A request that got no answer is named by its kind of
// failure; any other error is the agent's own, which names at most the path
// and the status the controller answered.
func registrationFailureReason(err error) string {
	var request *url.Error
	if !errors.As(err, &request) {
		return err.Error()
	}
	var name *net.DNSError
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	switch {
	case request.Timeout():
		return "the controller did not answer in time"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the controller refused the connection"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "the controller closed the connection"
	case errors.As(err, &name):
		return "the controller's name did not resolve"
	case errors.As(err, &certificate), errors.As(err, &record):
		return "the TLS handshake with the controller failed"
	default:
		return "the request to the controller failed"
	}
}

func (a *Agent) logKernelOpenError(err error) {
	if errors.Is(err, os.ErrNotExist) {
		a.missingKernelLogOnce.Do(func() { a.log.Info("kernel log not mounted") })
		return
	}
	a.log.Error("kmsg watcher unavailable, will retry", "err", err)
}

// openJournal opens the journal source, or returns nil when the agent has
// none or it cannot be opened now.
func (a *Agent) openJournal(ctx context.Context) <-chan kmsg.Event {
	if a.journalSource == nil {
		return nil
	}
	ch, err := a.journalSource.Watch(ctx)
	a.journalReadable = err == nil
	if err != nil {
		// The error names the directory, never journal content.
		if err.Error() != a.journalOpenErr {
			a.journalOpenErr = err.Error()
			a.log.Warn("journal kernel log unavailable, will retry", "err", err)
		}
		return nil
	}
	a.journalOpenErr = ""
	// The directory names the mount, never journal content.
	a.log.Info("journal kernel log source open", "dir", a.journalSource.Dir)
	return ch
}

// journalSkipHold is how long the journal source stays journal-unreadable
// after the last entry it skipped.
const journalSkipHold = 10 * time.Minute

// journalUnreadable records entries the journal source skipped. It warns
// once on entering the state, not on every batch, and never logs content.
func (a *Agent) journalUnreadable(entries int) {
	metrics.AgentJournalUnreadableEntries.Add(float64(entries))
	a.journalSkipMu.Lock()
	held := a.journalSkipHeldLocked()
	a.journalSkipAt = a.now()
	a.journalSkipMu.Unlock()
	if !held {
		a.log.Warn("journal entries could not be read and were skipped; kernel faults in them are lost", "entries", entries)
	}
	select {
	case a.journalSkipped <- struct{}{}:
	default:
	}
}

func (a *Agent) journalSkipHeld() bool {
	a.journalSkipMu.Lock()
	defer a.journalSkipMu.Unlock()
	return a.journalSkipHeldLocked()
}

func (a *Agent) journalSkipHeldLocked() bool {
	return !a.journalSkipAt.IsZero() && a.now().Sub(a.journalSkipAt) < journalSkipHold
}

// reportKernelLog publishes whether the agent reads kernel faults from
// either source. An agent with a journal mount that it cannot read says so,
// and so does one whose journal skipped an entry in the last
// journalSkipHold; the controller adds why a node has no mount at all.
func (a *Agent) reportKernelLog() {
	reason := "kernel-log-unavailable"
	journalOK := a.journalReadable
	if a.journalSource != nil {
		reason = "journal-unreadable"
		a.journalSkipShown = a.journalSkipHeld()
		journalOK = journalOK && !a.journalSkipShown
	}
	via := "kmsg"
	if journalOK {
		via = "journal"
	}
	reportKernelSource(a.kmsgReadable || journalOK, reason, via)
}

// stampDriverHealth marks each physical GPU with the time of the node health
// probe that passed in the same observation, through the real nvidia-smi
// only.
func (a *Agent) stampDriverHealth(devices []types.AgentAcceleratorDevice, snapshot nvidia.PreflightReport) {
	health := snapshot.NodeHealth
	target := accelerator.Target{NodeName: a.cfg.NodeName, Vendor: accelerator.VendorNVIDIA, Scope: accelerator.ScopeNode}
	if _, realDriver := a.driver.(*nvml.SMI); !realDriver || health.Target != target || health.Status != accelerator.HealthHealthy ||
		health.CheckedAt.IsZero() || snapshot.Inventory.ObservedAt.IsZero() || snapshot.Inventory.NodeName != target.NodeName ||
		snapshot.Inventory.Vendor != target.Vendor {
		return
	}
	for i := range devices {
		if devices[i].Kind == types.AcceleratorDevicePhysical && devices[i].Family == types.AcceleratorFamilyGPU {
			devices[i].DriverHealthyAt = &health.CheckedAt
		}
	}
}

// reportKernelSource publishes both kernel sources; via is the kernel log
// read while available, "journal" or "kmsg".
func reportKernelSource(available bool, reason, via string) {
	unavailable := 1.0
	if available {
		unavailable = 0
	}
	metrics.SetXIDSourceVia("nvidia-kmsg", reason, via, unavailable)
	for _, class := range []types.ProblemClass{types.ClassDriverHang, types.ClassPCIe} {
		metrics.SetSignalSourceVia("amd-kmsg", class, reason, via, unavailable)
	}
}

// handleKernelEvent maps a kernel fault line to a GPU and pushes it to the
// controller. Both vendors' kernel families arrive here; only the NVIDIA XID
// path may consult the NVML inventory for attribution.
func (a *Agent) handleKernelEvent(ctx context.Context, ev kmsg.Event) bool {
	detection := types.AgentEvent{
		Node:      a.cfg.NodeName,
		GPUIndex:  -1,
		PCIAddr:   ev.PCIAddr,
		XID:       ev.XID,
		Fault:     ev.Fault,
		Raw:       ev.Raw,
		Timestamp: ev.Timestamp,
		EventID:   kernelEventID(a.kernelBoot.EventKey(), a.cfg.NodeName, ev.Record),
	}
	if ev.Fault != nil && ev.Fault.Vendor != string(types.AcceleratorVendorNVIDIA) {
		// The only inventory this agent has is NVIDIA's. Asking it to resolve
		// an AMD PCI address could only ever produce a wrong answer or an
		// error, and an AMD fault filed against an NVIDIA GPU's index/UUID
		// would point every downstream decision — incident target, holder
		// check, remediation — at the wrong device. Vendor-scoped inventory is
		// §1.3 and does not exist yet, so the honest result is an event that is
		// addressed by PCI address and attributed to nothing.
		a.logForeignVendorKernelFault(ev)
		return a.handleDetection(ctx, detection, "kmsg-"+ev.Fault.Vendor)
	}
	gpu, err := a.driver.GPUByPCIAddr(ctx, ev.PCIAddr)
	if err != nil {
		a.log.Warn("cannot resolve GPU for XID", "pci", ev.PCIAddr, "xid", ev.XID, "err", err)
		// An unattributed event must say so: index 0 is a real GPU, and
		// evidence blaming it for another device's XID misleads operators.
		gpu.Index = -1
		gpu.UUID = ""
	}
	detection.GPUIndex = gpu.Index
	detection.GPUUUID = gpu.UUID
	return a.handleDetection(ctx, detection, "kmsg")
}

// logForeignVendorKernelFault records that a non-NVIDIA kernel fault could not
// be attributed to a device. The limitation is reported loudly ONCE — an
// operator must know this agent cannot name AMD devices — and then per event at
// debug, so a ring-timeout storm cannot drown the log.
func (a *Agent) logForeignVendorKernelFault(ev kmsg.Event) {
	a.foreignVendorOnce.Do(func() {
		a.log.Warn("kernel fault from a non-NVIDIA accelerator: this agent has no inventory for that vendor, so its events stay unattributed (addressed by PCI address only)",
			"vendor", ev.Fault.Vendor, "code", ev.Fault.Code, "pci", ev.PCIAddr)
	})
	a.log.Debug("unattributed vendor kernel fault",
		"vendor", ev.Fault.Vendor, "code", ev.Fault.Code, "pci", ev.PCIAddr, "raw", ev.Raw)
}

// maxHeldKernelEvents bounds the /dev/kmsg events kept for sending again.
const maxHeldKernelEvents = 256

// deliverKernelEvent sends a /dev/kmsg event and acknowledges it once it is
// accepted by the controller or fsynced to the local spool. One that is
// neither is held, and the retry tick sends it again.
func (a *Agent) deliverKernelEvent(ctx context.Context, ev kmsg.Event) {
	if !a.handleKernelEvent(ctx, ev) {
		a.holdKernelEvent(ev)
		return
	}
	// A cursor persistence failure is safe: the event can replay, whereas
	// acknowledging it early could lose it on restart.
	if err := ev.Acknowledge(); err != nil {
		a.log.Warn("kmsg cursor acknowledge failed; event may replay", "err", err)
	}
}

// holdKernelEvent keeps ev for the retry tick. Past maxHeldKernelEvents the
// oldest is let go; it is not acknowledged, so its record stays below the
// cursor and a restart in the same boot reads it again.
func (a *Agent) holdKernelEvent(ev kmsg.Event) {
	if len(a.heldKernel) >= maxHeldKernelEvents {
		a.log.Warn("kernel event neither sent nor spooled is no longer held; an agent restart in the same boot can read it again while the kernel log still holds it",
			"held", len(a.heldKernel), "xid", a.heldKernel[0].XID)
		a.heldKernel = a.heldKernel[1:]
	}
	a.heldKernel = append(a.heldKernel, ev)
}

// retryKernelEvents sends the held /dev/kmsg events again, oldest first, and
// stops at the first one that is still neither sent nor spooled. A held
// event has the ID of its record, so the controller drops a copy that was
// also read again after a reopen.
func (a *Agent) retryKernelEvents(ctx context.Context) {
	for len(a.heldKernel) > 0 && ctx.Err() == nil {
		ev := a.heldKernel[0]
		if !a.handleKernelEvent(ctx, ev) {
			return
		}
		a.heldKernel = a.heldKernel[1:]
		if err := ev.Acknowledge(); err != nil {
			a.log.Warn("kmsg cursor acknowledge failed; event may replay", "err", err)
		}
	}
	if len(a.heldKernel) == 0 {
		a.heldKernel = nil
	}
}

// deliverGPUHealthEvent sends an event of the NVIDIA second source. One that
// is neither accepted nor spooled is handed back to the watcher, which emits
// it again on a later poll that still reads the fault.
func (a *Agent) deliverGPUHealthEvent(ctx context.Context, ev types.AgentEvent) {
	if !a.handleDetection(ctx, ev, "gpuhealth") {
		a.health.Undelivered(ev)
	}
}

// deliverAMDHealthEvent sends an event of the AMD source and tells the
// watcher whether it was accepted or spooled, so that it records a delivered
// standing fault, or emits an undelivered one again on a later poll.
func (a *Agent) deliverAMDHealthEvent(ctx context.Context, ev types.AgentEvent) {
	if a.handleDetection(ctx, ev, "amdhealth") {
		a.amdHealth.Delivered(ev)
	} else {
		a.amdHealth.Undelivered(ev)
	}
}

// handleDetection is the shared path every detection source funnels through: it
// deduplicates a fault seen by more than one source within a short window, then
// posts (spooling on failure). The source label is observability only; it never
// changes handling or enables any action.
func (a *Agent) handleDetection(ctx context.Context, ev types.AgentEvent, source string) bool {
	metrics.AgentDetections.WithLabelValues(source).Inc()
	// The coarse node+XID cross-source anchor can only safely collapse an
	// unattributed observation into a later attributed one on a single-GPU node
	// (see duplicateDetection). Determine that off the driver inventory here,
	// OUTSIDE the dedup lock and only when it could matter (an attributed event),
	// so the bounded inventory probe never blocks the dedup fast path or holds the
	// lock across a subprocess.
	singleGPU := false
	if isAttributed(ev) {
		singleGPU = a.nodeIsSingleGPU(ctx)
	}
	if a.duplicateDetection(ev, a.now(), singleGPU) {
		metrics.AgentDetectionsDeduplicated.WithLabelValues(source).Inc()
		a.log.Debug("duplicate detection suppressed",
			"source", source, "xid", ev.XID, "gpu_index", ev.GPUIndex, "gpu_uuid", ev.GPUUUID)
		// The original equivalent detection was already accepted by the
		// controller or spool before it entered the dedup set, so treating this
		// duplicate as durably covered cannot lose an event.
		return true
	}
	if ev.EventID == "" {
		ev.EventID = newEventID()
	}
	durable := false
	if err := a.post(ctx, "/api/v1/events", ev); err != nil {
		if errors.Is(err, errEventRejected) {
			// The controller refused this exact payload; spooling it would put a
			// permanent head-of-line blocker in front of every later detection.
			// Drop it loudly. Deliberately NOT remembered into the dedup set: the
			// sibling source's representation of the same fault (a different,
			// controller-acceptable encoding) must stay deliverable — remembering
			// the rejected copy would silence the healthy source too, widening
			// the loss beyond the malformed payload. The re-emit/re-reject churn
			// this allows is bounded by the source's own detection pacing and is
			// visible in the rejected counter.
			metrics.AgentEventsRejected.Inc()
			a.log.Error("event permanently rejected by the controller; dropping it (NOT spooling)",
				"source", source, "xid", ev.XID, "gpu_index", ev.GPUIndex, "err", err)
			return true
		}
		a.log.Warn("event push failed, spooling", "source", source, "xid", ev.XID, "err", err)
		if err := a.spool.Append(ev); err != nil && !errors.Is(err, spool.ErrNotDurable) &&
			!errors.Is(err, spool.ErrOverBound) {
			a.log.Error("spool append failed", "err", err)
		} else {
			// ErrNotDurable and ErrOverBound: the event is on disk and only
			// the drop of the oldest events past the bound failed or may not
			// survive a crash, so the event counts as spooled and is not
			// appended again.
			switch {
			case errors.Is(err, spool.ErrNotDurable):
				a.log.Warn("spool replaced without a directory sync; a crash can bring back the dropped events",
					"err", err)
			case err != nil:
				a.log.Warn("spool holds more events than its bound; dropping the oldest failed",
					"err", err, "events", a.spool.Len())
			}
			metrics.AgentEventsSpooled.Inc()
			durable = true
		}
	} else {
		metrics.AgentEventsPosted.Inc()
		durable = true
	}
	if durable {
		a.rememberDetection(ev, a.now())
	}
	metrics.AgentSpoolDepth.Set(float64(a.spool.Len()))
	return durable
}

// duplicateDetection reports whether an equivalent fault (same GPU and XID) was
// already accepted by the controller or the durable spool within
// detectionDedupWindow. It deduplicates across sources — the kmsg watcher and
// the DCGM/nvidia-smi poll routinely observe the same underlying fault — so two
// sources cannot open two incidents for one event. Failed deliveries are never
// remembered, since suppressing their retry would lose the only copy.
func (a *Agent) duplicateDetection(ev types.AgentEvent, now time.Time, singleGPU bool) bool {
	a.detectionMu.Lock()
	defer a.detectionMu.Unlock()
	a.expireDetectionsLocked(now)
	// An event's own precise key is the per-GPU identity when it is attributed,
	// and the node+native fallback when it is not. This is source-native, so a
	// recurrence of the SAME fault from the same or another source collapses,
	// while two distinct XIDs that share a class do not.
	if a.seenWithinLocked(detectionKey(ev), now) {
		return true
	}
	if isAttributed(ev) {
		// Cross-source, cross-representation: an XID and the neutral fault for the
		// same condition on the same GPU share a ProblemClass. Probe the OTHER
		// representation's class anchor so a kmsg XID and the nvidia-smi neutral
		// fault collapse to one incident, while two XIDs of one class do not.
		if class, ok := detect.FaultClass(ev); ok &&
			a.seenWithinLocked(classAnchorKey(ev, otherRepresentationTag(ev), class), now) {
			return true
		}
		// Everything below this point exists to collapse this ATTRIBUTED
		// observation into a PRIOR UNATTRIBUTED one of the same fault (the XID-79
		// case: the device falls off the bus, so the fast kmsg path records index
		// -1/uuid "" while the later DCGM poll resolves index|uuid|79). Both keys
		// are only ever WRITTEN by unattributed events, so a hit here always means
		// "the vague observation went first".
		//
		// That collapse is not free, and for a long time this window paid for it
		// with the one thing the fleet could least afford to lose. Suppressing the
		// attributed observation here means the controller never learns the device's
		// UUID: the incident it already opened stays addressed by PCI address alone,
		// and an empty GPU UUID is read downstream as a PERMANENT infeasibility. The
		// playbook cordons the node, drains every tenant job off it, reaches the
		// reset rung, refuses it, and parks the node for a human — although the
		// exact device had been identified two seconds after the fault.
		//
		// So when this event carries a PCI address it is NOT a duplicate, it is a
		// promotion, and it must be delivered. The controller matches it to the
		// open incident on that same address and promotes the incident onto this
		// UUID, which collapses the two observations into one incident just as this
		// window used to — only without throwing the device identity away. The
		// extra traffic is exactly one event per device per fault per window: the
		// attributed observation's own precise key is remembered on delivery, so a
		// repeat of it is still suppressed above.
		if ev.PCIAddr != "" {
			return false
		}
		// No bus address on this event, so nothing downstream can tie it to the
		// earlier observation and no promotion is possible — the choice here is
		// only between one incident and two. The coarse node+XID anchor cannot
		// tell two GPUs apart: on a multi-GPU node GPU1's unattributed XID 79
		// would suppress GPU0's later ATTRIBUTED XID 79 and lose GPU0's fault
		// entirely. So it is restricted to a single-GPU node, where node+XID is
		// unambiguous. On a multi-GPU node a duplicate incident (safe) is
		// preferred over a lost fault.
		//
		// KNOWN RESIDUAL COST: on a single-GPU node this still trades the UUID for
		// a single incident, so an attributed observation that arrives without a
		// bus address cannot promote. Closing it needs the device address on the
		// attributed side too (the vendor inventory knows it), which is a change
		// to the driver inventory contract rather than to this window.
		if singleGPU && a.seenWithinLocked(nodeFaultKey(ev), now) {
			return true
		}
	}
	return false
}

// nodeIsSingleGPU reports whether the node has exactly one GPU. It fails closed:
// if the inventory cannot be read, it returns false so the coarse node+XID
// collapse is NOT applied and a genuine per-GPU fault is never suppressed.
func (a *Agent) nodeIsSingleGPU(ctx context.Context) bool {
	gpus, err := a.driver.ListGPUs(ctx)
	if err != nil || len(gpus) == 0 {
		return false
	}
	return len(gpus) == 1
}

func (a *Agent) rememberDetection(ev types.AgentEvent, now time.Time) {
	a.detectionMu.Lock()
	defer a.detectionMu.Unlock()
	a.expireDetectionsLocked(now)
	// Store the event's own precise key: an attributed event under its per-GPU
	// key, an unattributed one under its fallback key (node+PCI+native when the
	// PCI address is known, else node+native).
	a.detectionSeen[detectionKey(ev)] = now
	if isAttributed(ev) {
		// Record this GPU's class anchor under this event's OWN representation, so
		// the other representation of the same condition (an XID vs the neutral
		// fault) dedups against it in duplicateDetection. Two events of the same
		// representation never probe their own tag, so distinct XIDs sharing a
		// class are not collapsed here.
		if class, ok := detect.FaultClass(ev); ok {
			a.detectionSeen[classAnchorKey(ev, representationTag(ev), class)] = now
		}
		return
	}
	// An unattributed event that carries a PCI address is remembered under the
	// coarse node+native key as well, so a LATER attributed observation of the
	// same node fault — which may not carry a PCI address (the DCGM poll resolves
	// an index/UUID but not the bus address) — still collapses via the cross-source
	// probe. Distinct unattributed GPUs stay separate because their own lookup
	// uses the precise per-PCI key, never this coarse anchor.
	if ev.PCIAddr != "" {
		a.detectionSeen[nodeFaultKey(ev)] = now
	}
}

// isAttributed reports whether an event carries a trustworthy per-GPU identity.
// An unresolved kmsg event (device gone) uses index -1 and an empty UUID.
func isAttributed(ev types.AgentEvent) bool {
	return ev.GPUIndex >= 0 && ev.GPUUUID != ""
}

// detectionKey is the PRECISE dedup identity for an event: the per-GPU key when
// attributed, else the unattributed fallback. The fallback folds in the PCI
// address when the event carries one, so two distinct GPUs that fall off the bus
// with the same fault on one node (both unattributed: index -1, empty UUID) do
// not collapse into a single detection and lose one GPU's fault. It uses the
// source-native identity (raw XID / vendor+code), NOT the ProblemClass, so two
// distinct XIDs that share a class are never over-collapsed by same-source dedup.
func detectionKey(ev types.AgentEvent) string {
	if !isAttributed(ev) {
		if ev.PCIAddr != "" {
			return pciFaultKey(ev)
		}
		return nodeFaultKey(ev)
	}
	return fmt.Sprintf("%d|%s|%s", ev.GPUIndex, ev.GPUUUID, nativeToken(ev))
}

// pciFaultKey is the per-device fallback identity for an event carrying a PCI
// address but no resolved UUID: node+PCI+native. Because the PCI address names
// one physical device, an attributed observation that carries a PCI address can
// safely collapse against a prior unattributed one under this key without any
// risk of suppressing a different GPU's fault — unlike the coarse node+XID key.
// The address is normalized through the one shared rule rather than compared
// raw: kmsg prints "0000:c3:00.0" and a vendor poll may report "00000000:C3:00.0"
// for the same slot, and two spellings of one device would key two detections,
// so the fault would be posted twice and the recurrence guard would never fire.
func pciFaultKey(ev types.AgentEvent) string {
	return fmt.Sprintf("node|%s|%s|%s", ev.Node, types.NormalizePCIAddress(ev.PCIAddr), nativeToken(ev))
}

// nodeFaultKey is the coarse node+fault fallback identity, used both when a PCI
// address is truly absent and as the cross-source anchor that lets a later
// attributed observation (which may not carry a PCI address) collapse against a
// prior unattributed one of the same node fault — the XID-79 fell-off-the-bus
// case, where both observations carry the SAME native XID. It uses the native
// token so an unattributed XID 13 and an attributed XID 31 (distinct XIDs) are
// not collapsed by a shared class.
func nodeFaultKey(ev types.AgentEvent) string {
	return fmt.Sprintf("node|%s|%s", ev.Node, nativeToken(ev))
}

// nativeToken is the source-native fault identity: the vendor+code for a neutral
// fault, else the raw XID. It is the PRECISE per-GPU dedup identity, so two
// distinct XIDs that merely share a ProblemClass (13/31/43/46 -> ClassXIDApp,
// 48/95 -> ClassECCDBE, 119/120 -> ClassGSPError) keep distinct keys and are
// never collapsed into one detection. The class is used only for the separate
// cross-source anchors below.
func nativeToken(ev types.AgentEvent) string {
	if ev.Fault != nil && ev.Fault.Source == detect.NeuronSysfsSource {
		// Scoped to the node, so the device and component tell two faults
		// of one code apart.
		return "fault|" + ev.Fault.Vendor + "|" + ev.Fault.Code + "|" + ev.Fault.Attributes["device"] + "|" + ev.Fault.Attributes["component"]
	}
	if ev.Fault != nil {
		return "fault|" + ev.Fault.Vendor + "|" + ev.Fault.Code
	}
	return "xid|" + strconv.Itoa(ev.XID)
}

// representationTag distinguishes the two encodings one condition can arrive in:
// a genuine XID (kmsg NRVM line, DCGM last-XID) versus a vendor-neutral fault
// (the nvidia-smi ECC/remap fallback). The cross-source class anchor is keyed by
// this tag so an XID and a neutral fault of the SAME class bridge to one another,
// while two XIDs (same tag) never do.
func representationTag(ev types.AgentEvent) string {
	if ev.Fault != nil {
		return "fault"
	}
	return "xid"
}

func otherRepresentationTag(ev types.AgentEvent) string {
	if ev.Fault != nil {
		return "xid"
	}
	return "fault"
}

// classAnchorKey is the GPU-scoped, class-based, representation-tagged
// cross-source anchor. An attributed event stores it under its OWN representation
// and probes it under the OTHER, so a kmsg XID 48 and an nvidia-smi neutral
// "ecc-dbe" on one GPU (the same condition, two encodings) dedup to one incident,
// while a kmsg XID 13 and a kmsg XID 31 on one GPU (same class, same encoding)
// stay two distinct detections.
func classAnchorKey(ev types.AgentEvent, tag string, class types.ProblemClass) string {
	return fmt.Sprintf("classanchor|%s|%d|%s|%s", tag, ev.GPUIndex, ev.GPUUUID, class)
}

// expireDetectionsLocked drops dedup entries older than the window. Called with
// detectionMu held.
func (a *Agent) expireDetectionsLocked(now time.Time) {
	if a.detectionSeen == nil {
		a.detectionSeen = make(map[string]time.Time)
		return
	}
	for k, seenAt := range a.detectionSeen {
		if now.Sub(seenAt) > detectionDedupWindow {
			delete(a.detectionSeen, k)
		}
	}
}

// seenWithinLocked reports whether key was recorded inside the dedup window.
// Called with detectionMu held.
func (a *Agent) seenWithinLocked(key string, now time.Time) bool {
	last, ok := a.detectionSeen[key]
	return ok && now.Sub(last) < detectionDedupWindow
}

// resolveGPUByIndex maps a DCGM GPU index to inventory so the second source can
// attribute a UUID. A failed or missing lookup returns ok=false and the caller
// keeps the trustworthy index alone.
func (a *Agent) resolveGPUByIndex(ctx context.Context, index int) (types.GPUInfo, bool) {
	gpus, err := a.driver.ListGPUs(ctx)
	if err != nil {
		return types.GPUInfo{}, false
	}
	for _, gpu := range gpus {
		if gpu.Index == index {
			return gpu, true
		}
	}
	return types.GPUInfo{}, false
}

// flushSpool drains the spool in batches until it is empty, a send fails, or
// the per-tick time budget runs out — so an outage backlog clears in minutes
// while the registration heartbeat is never starved.
func (a *Agent) flushSpool(ctx context.Context) {
	flushCtx, cancel := context.WithTimeout(ctx, spoolFlushBudget)
	defer cancel()
	for {
		rejected := 0
		sent, err := a.spool.ReplayBatch(flushCtx, spoolReplayBatchSize, func(ctx context.Context, event types.AgentEvent) error {
			err := a.post(ctx, "/api/v1/events", event)
			if errors.Is(err, errEventRejected) {
				// Replay is strictly head-of-line: one permanently rejected
				// event would block every detection behind it forever. Drop it
				// loudly and keep draining. Counted below, only once the batch's
				// removal from the spool commits — a failed rewrite leaves these
				// events in place to be re-rejected, and counting here would
				// tally them twice.
				rejected++
				a.log.Error("spooled event permanently rejected by the controller; dropping it",
					"event_id", event.EventID, "xid", event.XID, "err", err)
				return nil
			}
			return err
		})
		// A batch stopped by a failed send, the budget or cancellation has
		// still removed the events before the stop, so they count. A failed
		// removal leaves them on disk to be sent again; they count then. A
		// removal whose directory sync failed (ErrNotDurable) has taken effect,
		// so its events count too; only a crash before the directory reaches
		// disk sends them again, and the controller drops them by event ID.
		if sent > 0 && !errors.Is(err, spool.ErrReplayNotCommitted) {
			metrics.AgentEventsPosted.Add(float64(sent - rejected))
			metrics.AgentEventsRejected.Add(float64(rejected))
		}
		metrics.AgentSpoolDepth.Set(float64(a.spool.Len()))
		if err != nil {
			if errors.Is(err, spool.ErrNotDurable) ||
				(ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded)) {
				a.log.Warn("spool replay stopped", "err", err, "remaining", a.spool.Len())
			}
			return
		}
		if sent < spoolReplayBatchSize {
			return // drained
		}
	}
}

// currentBootID reads the node boot identity once; empty when unavailable
// (non-Linux dev hosts). The server treats an empty boot ID as "no guard".
func (a *Agent) currentBootID() string {
	a.bootIDOnce.Do(func() {
		data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return
		}
		a.bootID = strings.TrimSpace(string(data))
	})
	return a.bootID
}

// kernelEventID is the event identity of a kernel log record: the same each
// time an agent of node reads the record in a boot, so the controller drops
// an event read again after a restart as a replay. It is a MAC under the
// boot's key, which only the agents of the node know, so no other node can
// send an event under the ID of one of this node's records. The node is
// part of it as well. It is as long as newEventID's; empty, so that the event
// gets a random one, without a key, a node or a named record.
func kernelEventID(key []byte, node, record string) string {
	if len(key) == 0 || record == "" || node == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("kubeneuron kernel log record\x00" + node + "\x00" + record))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// newEventID returns a random capture-time event identity; the controller
// deduplicates at-least-once replays on it.
func newEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to a time-based ID; uniqueness is per node and per capture.
		return fmt.Sprintf("t-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// actionLoop polls the controller's work queue and executes actions
// sequentially. Sequential execution is deliberate: node-level remediation
// steps must never race each other on one node.
func (a *Agent) actionLoop(ctx context.Context) {
	// Recover a durable outcome before the first poll and on subsequent retries.
	timer := time.NewTimer(0)
	defer timer.Stop()
	delay := actionPollInterval
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.recoverQueuedActions(ctx)
			for ctx.Err() == nil && a.runQueuedAction(ctx) {
				delay = actionPollInterval
			}
			wait := jitteredDelay(delay, delay/5, 3*actionPollInterval, scheduleRand.Float64())
			delay = min(delay+actionPollInterval, 3*actionPollInterval)
			// Retry a pending lease/result at the original cadence.
			if len(a.journal.ListRecoverable()) > 0 {
				wait = min(wait, actionPollInterval)
				delay = actionPollInterval
			}
			timer.Reset(wait)
		}
	}
}

func jitteredDelay(base, spread, ceiling time.Duration, draw float64) time.Duration {
	low, high := base-spread, min(base+spread, ceiling)
	return low + time.Duration(float64(high-low)*draw)
}

// runQueuedAction fetches and processes at most one controller action. The
// local journal is the source of truth for execution: intent and the exact
// controller lease are fsynced before the running marker, and a durable result
// is always retried before the executor is allowed to see that action ID again.
// It reports whether an action was processed.
func (a *Agent) runQueuedAction(ctx context.Context) bool {
	claimed, ok := a.fetchAction(ctx)
	if !ok {
		return false
	}
	action := claimed.action
	if _, err := a.journal.RecordReceived(action); err != nil {
		// In particular, do not let an action-ID conflict evade the durable
		// intent record. The controller will retry the lease and the operator
		// can investigate the conflicting request without a second side effect.
		a.log.Error("cannot record queued action intent", "action", action.ID, "type", action.Type, "err", err)
		return false
	}
	entry, err := a.journal.SetClaim(action.ID, claimed.leaseToken, claimed.leaseExpiresAt)
	if err != nil {
		a.log.Error("cannot record queued action lease", "action", action.ID, "type", action.Type, "err", err)
		return false
	}
	return a.processJournaledAction(ctx, entry)
}

// recoverQueuedActions resumes locally durable actions before normal polling.
// Only the exact persisted lease can authorize recovery. An expired or absent
// claim is deliberately left untouched until the controller reclaims it and
// sends a new lease through fetchAction.
func (a *Agent) recoverQueuedActions(ctx context.Context) {
	for _, entry := range a.journal.ListRecoverable() {
		if !claimStillValid(entry, time.Now()) {
			a.log.Debug("journaled action waits for controller lease reclaim", "action", entry.Action.ID, "state", entry.State)
			continue
		}
		if !a.processJournaledAction(ctx, entry) {
			// Retrying this persisted lease on the next tick is safer than
			// processing a later entry after its predecessor could not report.
			return
		}
	}
}

// processJournaledAction resumes an action only while its persisted lease is
// valid. StateRunning is never executed: it is converted to an explicit
// unknown outcome before reporting.
func (a *Agent) processJournaledAction(ctx context.Context, entry actionjournal.Entry) bool {
	if !claimStillValid(entry, time.Now()) {
		return false
	}
	claimed := claimedAction{
		action:         entry.Action,
		leaseToken:     entry.LeaseToken,
		leaseExpiresAt: entry.LeaseExpiresAt,
	}
	switch entry.State {
	case actionjournal.StateReceived:
		return a.executeQueuedAction(ctx, claimed)
	case actionjournal.StateOutcomeKnown:
		if entry.Result == nil {
			a.log.Error("action journal has known outcome without result", "action", entry.Action.ID)
			return false
		}
		return a.reportJournaledAction(ctx, claimed, entry, *entry.Result)
	case actionjournal.StateOutcomeUnknown:
		return a.reportJournaledAction(ctx, claimed, entry, unknownActionResult(entry))
	case actionjournal.StateRunning:
		// A running marker means an earlier process may have crossed the side
		// effect boundary. It normally becomes outcome-unknown when the journal
		// opens after a restart; make the same conservative conversion if the
		// marker is encountered while this process is alive.
		unknownEntry, err := a.journal.MarkOutcomeUnknown(entry.Action.ID)
		if err != nil {
			a.log.Error("cannot mark interrupted action outcome unknown", "action", entry.Action.ID, "err", err)
			return false
		}
		return a.reportJournaledAction(ctx, claimed, unknownEntry, unknownActionResult(unknownEntry))
	case actionjournal.StateReported:
		return true
	default:
		a.log.Error("action journal returned unsupported state", "action", entry.Action.ID, "state", entry.State)
		return false
	}
}

// executeQueuedAction performs an action only after both its intent and the
// running marker have been fsynced. A missing executor result is deliberately
// treated as unknown: even if the context was canceled, the executor might
// have reached a device or host side effect before returning.
func (a *Agent) executeQueuedAction(ctx context.Context, claimed claimedAction) bool {
	action := claimed.action
	// The lease is what authorizes this execution, and it is not renewed:
	// once it expires the controller may lease the action again, here or
	// after a restart. So the work must end before the lease does, leaving
	// AgentResultGrace to report the result while the lease still accepts it.
	deadline := executionDeadline(claimed.leaseExpiresAt)
	reason := refuseShortLease(action, time.Until(deadline))
	if !a.cfg.NodeLevelActions {
		reason = "node-level recovery is disabled"
	}
	if reason != "" {
		a.log.Warn("not starting queued action", "action", action.ID, "type", action.Type, "reason", reason)
		now := time.Now().UTC()
		result := types.ActionResult{
			ActionID: action.ID, OK: false, StartedAt: now, FinishedAt: now,
			Error: "not executed: " + reason, Refusal: types.RefusalNotStarted,
		}
		entry, err := a.journal.RecordOutcome(action.ID, result)
		if err != nil {
			a.log.Error("cannot record refused action outcome", "action", action.ID, "err", err)
			return false
		}
		return a.reportJournaledAction(ctx, claimed, entry, result)
	}
	if _, err := a.journal.MarkRunning(action.ID); err != nil {
		a.log.Error("cannot record queued action as running", "action", action.ID, "type", action.Type, "err", err)
		return false
	}

	a.log.Info("executing queued action", "action", action.ID, "type", action.Type, "deadline", deadline)
	execCtx, cancel := context.WithDeadline(ctx, deadline)
	result, err := a.executor.Execute(execCtx, action)
	cancel()
	if err != nil {
		a.log.Warn("queued action failed", "action", action.ID, "type", action.Type, "err", err)
	}
	if result == nil {
		entry, markErr := a.journal.MarkOutcomeUnknown(action.ID)
		if markErr != nil {
			a.log.Error("cannot record queued action outcome as unknown", "action", action.ID, "err", markErr)
			return false
		}
		return a.reportJournaledAction(ctx, claimed, entry, unknownActionResult(entry))
	}

	entry, err := a.journal.RecordOutcome(action.ID, *result)
	if err != nil {
		// The action ran, but without a durable outcome it cannot safely be
		// retried. Persist an explicit unknown marker before reporting that
		// ambiguity to the controller.
		a.log.Error("cannot record queued action outcome", "action", action.ID, "err", err)
		unknown, unknownErr := a.journal.MarkOutcomeUnknown(action.ID)
		if unknownErr != nil {
			a.log.Error("cannot record queued action outcome as unknown", "action", action.ID, "err", unknownErr)
			return false
		}
		return a.reportJournaledAction(ctx, claimed, unknown, unknownActionResult(unknown))
	}
	return a.reportJournaledAction(ctx, claimed, entry, *result)
}

// reportJournaledAction posts an outcome that was recorded before the network
// request. On a failed POST a restart can replay it with this exact persisted
// lease; after expiry, the agent waits for a normal controller re-claim before
// it attempts another POST.
func (a *Agent) reportJournaledAction(ctx context.Context, claimed claimedAction, entry actionjournal.Entry, result types.ActionResult) bool {
	if entry.LeaseToken != claimed.leaseToken || !entry.LeaseExpiresAt.Equal(claimed.leaseExpiresAt) {
		a.log.Error("journaled action lease changed before result post", "action", entry.Action.ID)
		return false
	}
	// The route takes the action ID as one path segment. Controllers of
	// earlier versions queue a health check's diagnostic as
	// "healthcheck/<run ID>": unescaped, its slash makes two segments and the
	// controller answers 404 to every retry.
	resultPath := fmt.Sprintf("%s/%s/result", types.AgentActionLeasePath, url.PathEscape(entry.Action.ID))
	if err := a.postActionResult(ctx, resultPath, entry.LeaseToken, &result); err != nil {
		a.log.Warn("posting action result failed, will retry", "action", entry.Action.ID, "state", entry.State, "err", err)
		return false
	}
	if _, err := a.journal.MarkReported(entry.Action.ID); err != nil {
		// The controller acknowledged the result, but we need the journal to
		// remember that acknowledgement before considering this action settled.
		a.log.Error("cannot record action result acknowledgement", "action", entry.Action.ID, "err", err)
		return false
	}
	return true
}

// minExecutionWindow is the least time an action may start with. Below it
// there is no room for even a probe to finish inside the lease.
const minExecutionWindow = 10 * time.Second

// leaseSlack absorbs the delay between the controller granting a lease and the
// agent starting the action, so a freshly leased action still gets its full
// timeout.
const leaseSlack = 10 * time.Second

// executionDeadline is the moment the work must stop: the lease expiry minus
// the grace the controller allows for reporting the result.
func executionDeadline(leaseExpiresAt time.Time) time.Time {
	return leaseExpiresAt.Add(-types.AgentResultGrace)
}

// refuseShortLease returns why an action must not start with remaining time
// left before its execution deadline, or "" when it may. Every action needs
// minExecutionWindow; a destructive one also needs its whole timeout, because
// cutting a reset or a reboot short leaves the device in an unknown state.
// A fresh lease always covers the timeout; what this refuses is an action
// recovered after a restart, or claimed late, with most of its lease gone.
func refuseShortLease(a types.Action, remaining time.Duration) string {
	if remaining < minExecutionWindow {
		return fmt.Sprintf("lease leaves %s, less than the %s minimum", remaining.Truncate(time.Millisecond), minExecutionWindow)
	}
	if executor.IsDestructive(a.Type) && a.Timeout > 0 && remaining+leaseSlack < a.Timeout {
		return fmt.Sprintf("lease leaves %s, less than the %s timeout of a destructive action", remaining.Truncate(time.Millisecond), a.Timeout)
	}
	return ""
}

func claimStillValid(entry actionjournal.Entry, now time.Time) bool {
	return entry.LeaseToken != "" && !entry.LeaseExpiresAt.IsZero() && entry.LeaseExpiresAt.After(now)
}

func unknownActionResult(entry actionjournal.Entry) types.ActionResult {
	timestamp := entry.UpdatedAt
	if timestamp.IsZero() {
		timestamp = time.Now().UTC()
	}
	return types.ActionResult{
		ActionID:   entry.Action.ID,
		OK:         false,
		Error:      "action outcome is unknown after an interrupted agent; automatic retry refused",
		StartedAt:  timestamp,
		FinishedAt: timestamp,
	}
}

// fetchAction asks the controller for the oldest queued action.
type claimedAction struct {
	action         types.Action
	leaseToken     string
	leaseExpiresAt time.Time
}

func (a *Agent) fetchAction(ctx context.Context) (claimedAction, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ControllerURL+types.AgentActionLeasePath, nil)
	if err != nil {
		return claimedAction{}, false
	}
	if bootID := a.currentBootID(); bootID != "" {
		req.Header.Set(types.AgentBootIDHeader, bootID)
	}
	if err := a.authorize(req); err != nil {
		a.log.Debug("action poll not authorized", "err", err)
		return claimedAction{}, false
	}
	resp, err := a.client.Do(req)
	if err != nil {
		a.log.Debug("action poll failed", "err", err)
		return claimedAction{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return claimedAction{}, false
	}
	if resp.StatusCode != http.StatusOK {
		a.log.Debug("action poll failed", "status", resp.Status)
		return claimedAction{}, false
	}
	leaseToken := resp.Header.Get(types.AgentActionLeaseHeader)
	if leaseToken == "" {
		a.log.Warn("action poll returned no lease token")
		return claimedAction{}, false
	}
	leaseExpiresAt, err := time.Parse(time.RFC3339Nano, resp.Header.Get(types.AgentActionLeaseExpiresHeader))
	if err != nil || !leaseExpiresAt.After(time.Now()) {
		a.log.Warn("action poll returned invalid or expired lease", "err", err)
		return claimedAction{}, false
	}
	var action types.Action
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxActionBytes))
	if err := dec.Decode(&action); err != nil || action.ID == "" {
		a.log.Warn("action poll returned undecodable action", "err", err)
		return claimedAction{}, false
	}
	return claimedAction{action: action, leaseToken: leaseToken, leaseExpiresAt: leaseExpiresAt}, true
}

// registerAtStart registers the agent when it starts. A new agent asks within
// moments of starting, and the kubelet reports its Pod running a little later:
// while the controller refuses the agent because it does not see the Pod
// running yet, the agent registers again every startRetry, at most
// startRegistrationRetries times, and leaves later tries to the registration
// interval.
func (a *Agent) registerAtStart(ctx context.Context) error {
	err := a.register(ctx)
	for retry := 0; retry < startRegistrationRetries && errors.Is(err, errPodPending); retry++ {
		timer := time.NewTimer(a.startRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		err = a.register(ctx)
	}
	return err
}

// register reports identity, GPU inventory, and boot ID to the controller.
func (a *Agent) register(ctx context.Context) error {
	// Prefer the v2 protocol (arming always declared); fall back to v1
	// against an older controller, OMITTING the arming field entirely — the
	// v1 handler strict-decodes and must keep rejecting extended payloads.
	// The probe runs every registration tick, so a controller upgrade is
	// picked up within one tick with no capability caching.
	path := types.AgentRegistrationPath
	var armed *bool
	v2 := false
	if err := a.requireCapability(ctx, types.AgentRegistrationV2Path, types.AgentRegistrationV2Protocol); err == nil {
		path = types.AgentRegistrationV2Path
		v2 = true
		// Report the CURRENT effective state — what this process would do if
		// handed a destructive action right now — not the boot flag. The
		// controller's admission gate reasons about this declaration.
		effective := a.armed.Load()
		armed = &effective
	} else if errors.Is(err, errPodPending) || noAnswer(err) {
		// The v1 route would refuse the agent the same way, and a controller
		// that did not answer the v2 probe would not answer the v1 one either.
		a.recordRegistrationFailure(err)
		return err
	} else if err := a.requireCapability(ctx, types.AgentRegistrationPath, types.AgentRegistrationProtocol); err != nil {
		a.recordRegistrationFailure(err)
		return err
	}
	gpus, err := a.driver.ListGPUs(ctx)
	if err != nil {
		a.recordRegistrationFailure(err)
		return err
	}
	bootID, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	registration := types.AgentRegistration{
		Name:             a.cfg.NodeName,
		GPUs:             gpus,
		BootID:           string(bytes.TrimSpace(bootID)),
		DestructiveArmed: armed,
	}
	served, err := a.postExpectStatusHeader(ctx, path, registration, http.StatusNoContent, types.AgentArmingHeader)
	if err != nil {
		a.recordRegistrationFailure(err)
		return err
	}
	// Adopt the controller-served arming answer, unless the flag pinned this
	// process armed. An absent header (an older controller, or the v1 route)
	// keeps the current state — which defaults to unarmed at boot.
	if v2 && !a.cfg.EnableDestructiveActions {
		switch types.AgentArming(served) {
		case types.AgentArmingArmed:
			if _, noGPU := a.driver.(nvml.NoGPU); noGPU {
				// A node without an NVIDIA GPU has nothing to arm, and a
				// selector that takes it in is no fault: said once, not at
				// every registration. hack/kind-agent-without-gpu.sh looks
				// for this text.
				if a.servedArmedWithoutGPU.CompareAndSwap(false, true) {
					a.log.Info("this node is selected for destructive actions (spec.safety.destructiveExecution.nodeSelector), but the agent found no NVIDIA GPU on it, so it stays unarmed. If the node should have an NVIDIA GPU, check that its PCI bus lists it.")
				}
				break
			}
			if _, realSMI := a.driver.(*nvml.SMI); !realSMI {
				// The same defense-in-depth as the static flag's constructor
				// guard: nothing may arm destructive actions against a driver
				// that fakes success. With node-level actions off that is the
				// normal state, so it is said once, not at every registration.
				if a.servedArmedNotReal.CompareAndSwap(false, true) {
					a.log.Info("controller served an armed answer but this agent runs a non-real GPU driver; staying unarmed")
				}
				break
			}
			if a.armed.CompareAndSwap(false, true) {
				a.log.Warn("controller armed this node's destructive executor",
					"reason", "node matches spec.safety.destructiveExecution.nodeSelector")
			}
		case types.AgentArmingUnarmed:
			a.servedArmedWithoutGPU.Store(false)
			a.servedArmedNotReal.Store(false)
			if a.armed.CompareAndSwap(true, false) {
				a.log.Warn("controller DISARMED this node's destructive executor",
					"reason", "node no longer matches spec.safety.destructiveExecution.nodeSelector")
			}
		}
	}
	a.recordRegistrationAcknowledgment()
	return nil
}

// reportSignalSources sends a full snapshot independently of the registration ack.
func (a *Agent) reportSignalSources(ctx context.Context) {
	rows := metrics.AgentSignalSources(a.cfg.NodeName)
	// DCGM is a source only where a client polls an endpoint. Without one the
	// marked-unavailable XID field would blame a field nothing reads.
	if strings.TrimSpace(a.cfg.NVIDIAObservation.DCGMEndpoint) == "" || a.health == nil || a.health.DCGMPath == "" {
		rows = slices.DeleteFunc(rows, func(r types.AgentSignalSource) bool { return r.Source == "nvidia-dcgm" })
	}
	if len(rows) == 0 {
		return
	}
	if err := a.postExpectStatus(ctx, types.AgentSignalSourcesPath, rows, http.StatusNoContent); err != nil {
		a.log.Debug("signal source report failed; will retry at next heartbeat", "err", err)
	}
}

// reportNVIDIA publishes the current NVIDIA preflight snapshot when, and only
// when, the agent was explicitly configured with a real nvidia-smi runtime.
// It is deliberately independent of registration acknowledgments: a failed
// report must not affect /readyz, action polling, or any remediation path.
// The next registration tick reconstructs a fresh report and retries it.
func (a *Agent) reportNVIDIA(ctx context.Context) {
	if a.nvidia == nil {
		return
	}
	profile := types.AgentAcceleratorObservationProfile{
		Vendor:        types.AcceleratorVendorNVIDIA,
		ProfileDigest: a.nvidia.profileDigest,
	}
	if a.nvidia.useControllerProfile {
		selected, found, err := a.fetchAcceleratorObservationProfile(ctx, types.AcceleratorVendorNVIDIA)
		if err != nil {
			a.log.Warn("NVIDIA controller profile lookup failed; will retry", "err", err)
			return
		}
		if !found {
			a.log.Debug("NVIDIA observation held: no controller runtime profile selects this node")
			return
		}
		profile = selected
	}
	report, err := a.nvidiaAcceleratorReportWithProfile(ctx, profile)
	if err != nil {
		a.log.Warn("NVIDIA accelerator preflight report failed; will retry", "err", err)
		return
	}
	report.BootID = a.currentBootID()
	if err := a.postExpectStatus(ctx, types.AgentAcceleratorReportPath, report, http.StatusNoContent); err != nil {
		a.log.Warn("NVIDIA accelerator report post failed; will retry", "err", err)
	}
}

// nvidiaAcceleratorReport translates the NVIDIA adapter's internal snapshot
// into the versioned, vendor-neutral wire report. The conversion is explicit
// so a future adapter addition cannot silently become an executable claim.
// It does not call the executor and it validates the completed wire value
// before the caller can post it.
func (a *Agent) nvidiaAcceleratorReport(ctx context.Context) (types.AgentAcceleratorReport, error) {
	if a.nvidia == nil {
		return types.AgentAcceleratorReport{}, fmt.Errorf("NVIDIA observation is not configured")
	}
	return a.nvidiaAcceleratorReportWithProfile(ctx, types.AgentAcceleratorObservationProfile{
		Vendor:         types.AcceleratorVendorNVIDIA,
		ProfileDigest:  a.nvidia.profileDigest,
		RuntimeVersion: a.nvidia.runtimeVersion,
	})
}

// nvidiaAcceleratorReportWithProfile builds a report with the profile binding
// chosen for this single publication. Controller-profile mode deliberately
// passes the freshly authenticated response as a local value instead of
// mutating shared agent configuration between heartbeat ticks.
func (a *Agent) nvidiaAcceleratorReportWithProfile(ctx context.Context, profile types.AgentAcceleratorObservationProfile) (types.AgentAcceleratorReport, error) {
	if a.nvidia == nil || a.nvidia.preflight == nil {
		return types.AgentAcceleratorReport{}, fmt.Errorf("NVIDIA observation is not configured")
	}
	if err := ctx.Err(); err != nil {
		return types.AgentAcceleratorReport{}, err
	}
	preflightCtx, cancel := context.WithTimeout(ctx, nvidiaReportTimeout)
	defer cancel()
	snapshot := a.nvidia.preflight.Preflight(preflightCtx)
	// The report names a probe that failed; its error, which can quote
	// nvidia-smi's output, stays in this log.
	for _, failure := range snapshot.ProbeFailures {
		a.log.Warn("NVIDIA preflight probe failed", "probe", failure.Probe, "err", failure.Err)
	}

	observedAt := snapshot.Inventory.ObservedAt
	if observedAt.IsZero() {
		// A failed inventory probe is still a timestamped observation. Keep the
		// current attempt visible rather than fabricating a successful inventory.
		observedAt = a.now().UTC()
	}
	if observedAt.IsZero() {
		return types.AgentAcceleratorReport{}, fmt.Errorf("NVIDIA observation clock returned zero time")
	}

	topology, err := reportTopology(snapshot.Topology)
	if err != nil {
		return types.AgentAcceleratorReport{}, err
	}
	devices, err := reportDevices(snapshot.Inventory.Devices)
	if err != nil {
		return types.AgentAcceleratorReport{}, err
	}
	capabilities, err := reportCapabilities(snapshot.Capabilities)
	if err != nil {
		return types.AgentAcceleratorReport{}, err
	}

	driverVersion := firstNonBlank(snapshot.Inventory.DriverVersion, a.nvidia.driverVersion)
	if a.nvidia.useObservedDriverVersion {
		driverVersion = snapshot.Inventory.DriverVersion
	}
	runtimeVersion := a.nvidia.runtimeVersion
	runtimeAttested := false
	cleanPreflight := snapshot.Readiness == nvidia.PreflightEligible && len(snapshot.Reasons) == 0
	// With no prober configured, even a configured runtime version supplies
	// no DCGM attestation. A real driver probe can still establish liveness.
	dcgmUnavailable := a.nvidia.runtimeProber == nil
	// The persistence mode is reported only as DCGM read it, and only from
	// an engine whose GPUs are the inventory's.
	var persistenceModes map[string]bool
	if a.nvidia.runtimeProber != nil {
		version, probeErr := a.nvidia.runtimeProber.Version(preflightCtx)
		if probeErr != nil {
			dcgmUnavailable = true
			reason := types.ReasonDCGMVersionProbeFailed
			switch {
			case dcgmClientStartFailed(probeErr):
				reason = types.ReasonDCGMVersionClientNotStarted
			case errors.Is(probeErr, fs.ErrNotExist) || errors.Is(probeErr, exec.ErrNotFound):
				// No dcgmi in the agent's container says nothing of DCGM
				// elsewhere on the node.
				reason = types.ReasonDCGMNotAvailable
			}
			if reason != types.ReasonDCGMNotAvailable {
				a.log.Warn("DCGM runtime version probe failed", "err", probeErr)
			}
			snapshot.Reasons = append(snapshot.Reasons, reason)
		} else {
			gpuCount, gpuUUIDs, discoveryErr := a.dcgmDiscovery(preflightCtx)
			if discoveryErr != nil {
				dcgmUnavailable = true
				a.log.Warn("DCGM discovery probe failed", "err", discoveryErr)
				reason := types.ReasonDCGMDiscoveryProbeFailed
				if dcgmClientStartFailed(discoveryErr) {
					reason = types.ReasonDCGMDiscoveryClientNotStarted
				}
				snapshot.Reasons = append(snapshot.Reasons, reason)
			} else if gpuCount != len(snapshot.Inventory.Devices) {
				snapshot.Reasons = append(snapshot.Reasons,
					fmt.Sprintf("DCGM discovery found %d GPUs, nvidia-smi inventory found %d", gpuCount, len(snapshot.Inventory.Devices)))
			} else {
				runtimeVersion = version
				runtimeAttested = true
				persistenceModes = a.dcgmPersistenceModes(preflightCtx, gpuUUIDs)
			}
		}
	}
	a.dcgmAttested.Store(runtimeAttested)
	if !runtimeAttested {
		// The next attested report reads the mode afresh.
		a.nvidia.persistenceReadAt = time.Time{}
	}
	stampPersistenceModes(devices, persistenceModes)
	report := types.AgentAcceleratorReport{
		Node:              a.cfg.NodeName,
		Vendor:            types.AcceleratorVendorNVIDIA,
		ObservedAt:        observedAt,
		Devices:           devices,
		DeviceHolders:     a.deviceHolders(),
		DriverVersion:     driverVersion,
		RuntimeVersion:    runtimeVersion,
		TopologySafety:    topology,
		Capabilities:      capabilities,
		ReadinessReasons:  append([]string(nil), snapshot.Reasons...),
		ProfileDigest:     profile.ProfileDigest,
		ProfileUID:        profile.ProfileUID,
		ProfileGeneration: profile.ProfileGeneration,
	}

	switch snapshot.Readiness {
	case nvidia.PreflightEligible:
		// The wire protocol makes versions a prerequisite for ready. Do not
		// turn a successful health probe into an unverifiable runtime profile.
		if cleanPreflight && dcgmUnavailable && strings.TrimSpace(report.DriverVersion) != "" && strings.TrimSpace(profile.RuntimeVersion) != "" {
			report.Readiness = types.AcceleratorReadinessDegraded
			report.ReadinessReasons = append(report.ReadinessReasons, types.ReasonRuntimeNotAttested, types.ReasonDCGMAttestationUnavailable)
			a.stampDriverHealth(devices, snapshot)
		} else if strings.TrimSpace(report.DriverVersion) == "" || strings.TrimSpace(report.RuntimeVersion) == "" || strings.TrimSpace(profile.RuntimeVersion) == "" {
			report.Readiness = types.AcceleratorReadinessDegraded
			report.ReadinessReasons = append(report.ReadinessReasons,
				"NVIDIA runtime profile is missing driver_version or runtime_version")
		} else if !runtimeAttested {
			report.Readiness = types.AcceleratorReadinessDegraded
			report.ReadinessReasons = append(report.ReadinessReasons,
				types.ReasonRuntimeNotAttested)
		} else if !config.RuntimeVersionSatisfies(report.RuntimeVersion, profile.RuntimeVersion) {
			report.Readiness = types.AcceleratorReadinessDegraded
			// Name the binary that produced the version. When a node carries
			// its own dcgmi, the mismatch is usually "which client answered",
			// not "which engine runs" — and that is invisible otherwise.
			report.ReadinessReasons = append(report.ReadinessReasons, fmt.Sprintf(
				"locally attested NVIDIA runtime version %q from %s does not match the controller profile %q",
				report.RuntimeVersion, a.nvidia.dcgmClientPath(), profile.RuntimeVersion))
		} else if len(report.ReadinessReasons) != 0 {
			return types.AgentAcceleratorReport{}, fmt.Errorf("NVIDIA eligible preflight included readiness reasons")
		} else {
			report.Readiness = types.AcceleratorReadinessReady
		}
	case nvidia.PreflightObservedOnly:
		report.Readiness = types.AcceleratorReadinessDegraded
		// Observed-only withholds the reset, not the driver: inventory and
		// the node health probe both passed to get here.
		a.stampDriverHealth(devices, snapshot)
		if a.nvidia.runtimeProber == nil {
			// A report that names only the withheld reset lets a diagnostic
			// run, so it must not leave out that nothing asked DCGM.
			report.ReadinessReasons = append(report.ReadinessReasons, types.ReasonDCGMAttestationUnavailable)
		}
	case nvidia.PreflightBlocked:
		report.Readiness = types.AcceleratorReadinessNotReady
	default:
		report.Readiness = types.AcceleratorReadinessNotReady
		report.ReadinessReasons = append(report.ReadinessReasons,
			fmt.Sprintf("unrecognized NVIDIA preflight readiness %q", snapshot.Readiness))
	}
	if report.Readiness != types.AcceleratorReadinessReady && len(report.ReadinessReasons) == 0 {
		report.ReadinessReasons = []string{"NVIDIA preflight did not establish a ready runtime"}
	}
	if err := report.Validate(); err != nil {
		return types.AgentAcceleratorReport{}, fmt.Errorf("invalid NVIDIA accelerator report: %w", err)
	}
	return report, nil
}

// dcgmClientStartFailed distinguishes exec and loader failures from a
// failed request. Never parse the client's output to make this decision.
func dcgmClientStartFailed(err error) bool {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode() == 126 || exit.ExitCode() == 127
	}
	var path *fs.PathError
	if errors.As(err, &path) {
		if !errors.Is(path, fs.ErrNotExist) {
			return true
		}
		// A missing interpreter also makes exec return ENOENT.
		_, statErr := os.Stat(path.Path)
		return statErr == nil
	}
	var lookup *exec.Error
	return errors.As(err, &lookup) && !errors.Is(err, exec.ErrNotFound)
}

// dcgmDiscovery runs DCGM's discovery once: through the persistence mode
// reader where the prober is one, so that its GPU IDs are reused.
func (a *Agent) dcgmDiscovery(ctx context.Context) (int, map[int]string, error) {
	if reader, ok := a.nvidia.runtimeProber.(persistenceModeReader); ok {
		return reader.DiscoverGPUs(ctx)
	}
	count, err := a.nvidia.runtimeProber.GPUCount(ctx)
	return count, nil, err
}

// dcgmPersistenceModes reads the persistence modes from the runtime prober
// where it can, for the GPU IDs discovery mapped. A reading is reused for
// persistenceModeReadEvery while discovery maps the same IDs. A failed read
// reports no mode; its error text is not logged again here, beside the
// discovery and version probes that already log DCGM's errors.
func (a *Agent) dcgmPersistenceModes(ctx context.Context, gpuUUIDs map[int]string) map[string]bool {
	reader, ok := a.nvidia.runtimeProber.(persistenceModeReader)
	if !ok {
		return nil
	}
	now := a.now()
	n := a.nvidia
	if !n.persistenceReadAt.IsZero() && !now.Before(n.persistenceReadAt) &&
		now.Sub(n.persistenceReadAt) < persistenceModeReadEvery && maps.Equal(n.persistenceGPUIDs, gpuUUIDs) {
		return n.persistenceModes
	}
	modes, err := reader.PersistenceModes(ctx, gpuUUIDs)
	if err != nil {
		a.log.Warn("DCGM persistence mode probe failed; no persistence mode is reported")
		modes = nil
	}
	n.persistenceModes, n.persistenceGPUIDs, n.persistenceReadAt = modes, gpuUUIDs, now
	return modes
}

// quiesceDCGMReadTimeout bounds the DCGM read of dcgmPersistenceModeNow, so
// that it can neither hang nor fail a quiesce.
const quiesceDCGMReadTimeout = 15 * time.Second

// dcgmPersistenceModeNow reads one GPU's persistence mode from DCGM for
// quiesce: a new discovery and sample, not the report's reading, and only
// while the last report found DCGM attested. A failed or late read, or no
// value for the GPU, is no reading.
func (a *Agent) dcgmPersistenceModeNow(ctx context.Context, gpuUUID string) (enabled, read bool) {
	if a == nil || a.nvidia == nil || !a.dcgmAttested.Load() {
		return false, false
	}
	reader, ok := a.nvidia.runtimeProber.(persistenceModeReader)
	if !ok {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, quiesceDCGMReadTimeout)
	defer cancel()
	_, gpuUUIDs, err := reader.DiscoverGPUs(ctx)
	if err != nil {
		return false, false
	}
	modes, err := reader.PersistenceModes(ctx, gpuUUIDs)
	if err != nil {
		return false, false
	}
	enabled, read = modes[gpuUUID]
	return enabled, read
}

// stampPersistenceModes sets each device's persistence mode attribute from
// modes, by UUID, and removes it where modes has none. nvidia-smi in the
// agent's container is not asked: where nvidia-persistenced keeps the mode
// on, it can say off.
func stampPersistenceModes(devices []types.AgentAcceleratorDevice, modes map[string]bool) {
	for i := range devices {
		enabled, read := modes[devices[i].ID]
		if !read {
			delete(devices[i].Attributes, types.DeviceAttributeNVIDIAPersistenceMode)
			continue
		}
		if devices[i].Attributes == nil {
			devices[i].Attributes = map[string]string{}
		}
		devices[i].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] = types.PersistenceModeDisabled
		if enabled {
			devices[i].Attributes[types.DeviceAttributeNVIDIAPersistenceMode] = types.PersistenceModeEnabled
		}
	}
}

func reportTopology(topology nvidia.PartitionTopology) (types.AcceleratorTopologySafety, error) {
	switch topology {
	case nvidia.PartitionTopologyUnknown:
		return types.AcceleratorTopologyUnknown, nil
	case nvidia.PartitionTopologyNone:
		return types.AcceleratorTopologyVerifiedUnpartitioned, nil
	case nvidia.PartitionTopologyMIG:
		return types.AcceleratorTopologyPartitioned, nil
	case nvidia.PartitionTopologyOther:
		return types.AcceleratorTopologyUnsafe, nil
	default:
		return "", fmt.Errorf("unsupported NVIDIA partition topology %q", topology)
	}
}

func reportDevices(devices []accelerator.Device) ([]types.AgentAcceleratorDevice, error) {
	reportDevices := make([]types.AgentAcceleratorDevice, 0, len(devices))
	for _, device := range devices {
		kind, err := reportDeviceKind(device.Kind)
		if err != nil {
			return nil, err
		}
		family, err := reportDeviceFamily(device.Family)
		if err != nil {
			return nil, err
		}
		reportDevices = append(reportDevices, types.AgentAcceleratorDevice{
			ID:               device.ID,
			Kind:             kind,
			Family:           family,
			Model:            device.Model,
			ParentID:         device.ParentID,
			PartitionProfile: device.PartitionProfile,
			Attributes:       cloneStringMap(device.Attributes),
		})
	}
	return reportDevices, nil
}

func reportDeviceKind(kind accelerator.DeviceKind) (types.AcceleratorDeviceKind, error) {
	switch kind {
	case accelerator.DevicePhysical:
		return types.AcceleratorDevicePhysical, nil
	case accelerator.DevicePartition:
		return types.AcceleratorDevicePartition, nil
	default:
		return "", fmt.Errorf("unsupported accelerator device kind %q", kind)
	}
}

func reportDeviceFamily(family accelerator.Family) (types.AcceleratorDeviceFamily, error) {
	switch family {
	case accelerator.FamilyGPU:
		return types.AcceleratorFamilyGPU, nil
	case accelerator.FamilyTPU:
		return types.AcceleratorFamilyTPU, nil
	default:
		return "", fmt.Errorf("unsupported accelerator device family %q", family)
	}
}

func reportCapabilities(capabilities accelerator.CapabilitySet) ([]types.AgentAcceleratorCapability, error) {
	reportCapabilities := make([]types.AgentAcceleratorCapability, 0, len(capabilities))
	for _, capability := range capabilities {
		action, err := reportAction(capability.Action)
		if err != nil {
			return nil, err
		}
		scopes := make([]types.AcceleratorTargetScope, 0, len(capability.Scopes))
		for _, scope := range capability.Scopes {
			mappedScope, err := reportScope(scope)
			if err != nil {
				return nil, err
			}
			scopes = append(scopes, mappedScope)
		}
		reportCapabilities = append(reportCapabilities, types.AgentAcceleratorCapability{
			Action: action,
			Scopes: scopes,
		})
	}
	return reportCapabilities, nil
}

func reportAction(action accelerator.Action) (types.AcceleratorAction, error) {
	switch action {
	case accelerator.ActionEvacuateWorkloads:
		return types.AcceleratorActionEvacuateWorkloads, nil
	case accelerator.ActionQuarantineNode:
		return types.AcceleratorActionQuarantineNode, nil
	case accelerator.ActionResetDevice:
		return types.AcceleratorActionResetDevice, nil
	case accelerator.ActionRestartRuntime:
		return types.AcceleratorActionRestartRuntime, nil
	case accelerator.ActionRebootNode:
		return types.AcceleratorActionRebootNode, nil
	case accelerator.ActionCollectDiagnostics:
		return types.AcceleratorActionCollectDiagnostics, nil
	case accelerator.ActionVerifyHealth:
		return types.AcceleratorActionVerifyHealth, nil
	case accelerator.ActionReplaceNode:
		return types.AcceleratorActionReplaceNode, nil
	default:
		return "", fmt.Errorf("unsupported accelerator action %q", action)
	}
}

func reportScope(scope accelerator.TargetScope) (types.AcceleratorTargetScope, error) {
	switch scope {
	case accelerator.ScopeNode:
		return types.AcceleratorScopeNode, nil
	case accelerator.ScopePhysicalDevice:
		return types.AcceleratorScopePhysicalDevice, nil
	case accelerator.ScopePartition:
		return types.AcceleratorScopePartition, nil
	default:
		return "", fmt.Errorf("unsupported accelerator target scope %q", scope)
	}
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	clone := make(map[string]string, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// fetchAcceleratorObservationProfile obtains the controller-selected immutable
// profile digest for this authenticated node. A 204 response means no profile
// selects the node and is intentionally not converted into a report with a
// fallback local digest. That keeps an operator-managed DaemonSet default-deny
// during rollout, selector changes, and configuration outages.
func (a *Agent) fetchAcceleratorObservationProfile(ctx context.Context, vendor types.AcceleratorVendor) (types.AgentAcceleratorObservationProfile, bool, error) {
	if !vendor.Valid() {
		return types.AgentAcceleratorObservationProfile{}, false, fmt.Errorf("unsupported accelerator profile vendor %q", vendor)
	}
	path := types.AgentAcceleratorProfilePath + "?vendor=" + url.QueryEscape(string(vendor))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ControllerURL+path, nil)
	if err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, err
	}
	if err := a.authorize(req); err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return types.AgentAcceleratorObservationProfile{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return types.AgentAcceleratorObservationProfile{}, false, fmt.Errorf("GET %s: expected %d or %d, got %s", types.AgentAcceleratorProfilePath, http.StatusOK, http.StatusNoContent, resp.Status)
	}
	var profile types.AgentAcceleratorObservationProfile
	dec := json.NewDecoder(io.LimitReader(resp.Body, acceleratorProfileResponseLimit+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&profile); err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, fmt.Errorf("decode accelerator observation profile: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, fmt.Errorf("decode accelerator observation profile: %w", err)
	}
	if profile.Vendor != vendor {
		return types.AgentAcceleratorObservationProfile{}, false, fmt.Errorf("accelerator observation profile returned vendor %q, want %q", profile.Vendor, vendor)
	}
	if err := profile.Validate(); err != nil {
		return types.AgentAcceleratorObservationProfile{}, false, err
	}
	return profile, true, nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected second JSON value")
		}
		return err
	}
	return nil
}

// requireCapability verifies the exact protocol token served on a versioned
// registration path before the agent posts to it. The versioned POST path
// itself keeps a legacy handler from decoding the payload, even when requests
// in a rolling update reach different controller Pods; the exact-match token
// is the mixed-version corruption guard for the GET half.
func (a *Agent) requireCapability(ctx context.Context, path, protocol string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ControllerURL+path, nil)
	if err != nil {
		return err
	}
	if err := a.authorize(req); err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := podPending(http.MethodGet, path, resp); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return newStatusError(http.MethodGet, path, http.StatusOK, resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, registrationCapabilityLimit+1))
	if err != nil {
		return fmt.Errorf("read registration capability: %w", err)
	}
	want := protocol + "\n"
	if string(body) != want {
		return fmt.Errorf("GET %s: incompatible registration protocol capability %q", path, body)
	}
	return nil
}

func (a *Agent) post(ctx context.Context, path string, v any) error {
	return a.postExpectStatus(ctx, path, v, 0)
}

// errEventRejected wraps a controller response that permanently rejects THIS
// payload: no retry can ever succeed, so the sender must drop the event
// (loudly) instead of replaying it forever. Only a response carrying the
// explicit AgentEventRejectedHeader marker qualifies — the controller sets it
// exclusively on semantic verdicts about the payload (e.g. the XID+Fault
// double-identity rejection). A bare 400 is NOT poison: during a rolling
// upgrade an older controller 400s an event with a field it does not know
// (strict JSON decoding), and a middlebox can 400/413 an event the controller
// would accept; those must keep spooling and drain once the skew clears. Auth
// statuses (401/403) likewise stay retryable.
var errEventRejected = errors.New("the controller permanently rejected this event")

// statusError is an answer of the controller with another status than the
// agent expected.
type statusError struct {
	method, path   string
	expected, code int
	status         string
	// retryAfter reports whether the answer asks the agent to wait with a
	// Retry-After header.
	retryAfter bool
}

// newStatusError is resp, which answered method on path with another status
// than expected, as a statusError.
func newStatusError(method, path string, expected int, resp *http.Response) *statusError {
	return &statusError{
		method:     method,
		path:       path,
		expected:   expected,
		code:       resp.StatusCode,
		status:     resp.Status,
		retryAfter: resp.Header.Get("Retry-After") != "",
	}
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s %s: expected %d, got %s", e.method, e.path, e.expected, e.status)
}

// errPodPending wraps the controller's refusal of the agent while the
// controller does not see the agent's Pod running yet, which the response
// marks with types.AgentPodPendingHeader.
var errPodPending = errors.New("the controller does not see this agent's Pod running yet")

// podPending returns errPodPending, wrapped, when resp is the controller's
// refusal of the agent while it does not see the agent's Pod running yet, and
// nil otherwise.
func podPending(method, path string, resp *http.Response) error {
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(types.AgentPodPendingHeader) == "" {
		return nil
	}
	return fmt.Errorf("%s %s: %s: %w", method, path, resp.Status, errPodPending)
}

func (a *Agent) postExpectStatus(ctx context.Context, path string, v any, expectedStatus int) error {
	_, err := a.postExpectStatusHeader(ctx, path, v, expectedStatus, "")
	return err
}

// postExpectStatusHeader is postExpectStatus that additionally returns the
// named response header's value on success ("" when absent or unnamed).
func (a *Agent) postExpectStatusHeader(ctx context.Context, path string, v any, expectedStatus int, header string) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ControllerURL+path, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := a.authorize(req); err != nil {
		return "", err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := podPending(http.MethodPost, path, resp); err != nil {
		return "", err
	}
	if expectedStatus != 0 && resp.StatusCode != expectedStatus {
		return "", newStatusError(http.MethodPost, path, expectedStatus, resp)
	}
	if expectedStatus == 0 && resp.StatusCode >= 300 {
		if resp.StatusCode >= 400 && resp.Header.Get(types.AgentEventRejectedHeader) != "" {
			return "", fmt.Errorf("POST %s: %s (%s): %w", path, resp.Status,
				resp.Header.Get(types.AgentEventRejectedHeader), errEventRejected)
		}
		return "", fmt.Errorf("POST %s: %s", path, resp.Status)
	}
	if header == "" {
		return "", nil
	}
	return resp.Header.Get(header), nil
}

// postActionResult submits a result for one explicitly leased action. The
// token is kept out of the result payload so it cannot be mistaken for an
// auditable action parameter or accidentally persisted in the action output.
func (a *Agent) postActionResult(ctx context.Context, path, leaseToken string, result *types.ActionResult) error {
	if leaseToken == "" {
		return fmt.Errorf("action result has no lease token")
	}
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ControllerURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(types.AgentActionLeaseHeader, leaseToken)
	if bootID := a.currentBootID(); bootID != "" {
		req.Header.Set(types.AgentBootIDHeader, bootID)
	}
	if result.Refusal != "" {
		req.Header.Set(types.AgentActionRefusalHeader, result.Refusal)
	}
	if result.Diag != "" {
		req.Header.Set(types.AgentDiagResultHeader, result.Diag)
	}
	if err := a.authorize(req); err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("POST %s: expected %d, got %s", path, http.StatusNoContent, resp.Status)
	}
	return nil
}

func (a *Agent) authorize(req *http.Request) error {
	token := a.cfg.Token
	if a.cfg.TokenFile != "" {
		file, err := os.Open(a.cfg.TokenFile)
		if err != nil {
			return fmt.Errorf("open controller token file: %w", err)
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxTokenFileBytes+1))
		closeErr := file.Close()
		if readErr != nil {
			return fmt.Errorf("read controller token file: %w", readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close controller token file: %w", closeErr)
		}
		if len(data) > maxTokenFileBytes {
			return fmt.Errorf("controller token file exceeds %d bytes", maxTokenFileBytes)
		}
		token = string(data)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		if a.cfg.AllowInsecureHTTP {
			return nil
		}
		return fmt.Errorf("controller bearer token is empty")
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return fmt.Errorf("controller bearer token contains whitespace")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func (a *Agent) startHealthServer() (*http.Server, <-chan error, error) {
	listener, err := a.listen("tcp", a.cfg.HealthListenAddress)
	if err != nil {
		return nil, nil, fmt.Errorf("listen for health probes on %s: %w", a.cfg.HealthListenAddress, err)
	}
	server := &http.Server{
		ErrorLog:          serverlog.New(a.log),
		Handler:           a.healthHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()
	return server, serveErr, nil
}

func (a *Agent) shutdownHealthServer(server *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), healthShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		a.log.Warn("health server shutdown failed", "err", err)
	}
}

func (a *Agent) healthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "live\n")
	})
	mux.Handle("GET /metrics", metrics.Handler())
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		lastAck, ackSequence, current := a.registrationAcknowledgmentSnapshot()
		if !current {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "no recent durable controller registration acknowledgment\n")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "controller registration acknowledged\n")
		_, _ = fmt.Fprintf(w, "last_ack_unix_nano=%d\n", lastAck.UnixNano())
		_, _ = fmt.Fprintf(w, "ack_sequence=%d\n", ackSequence)
	})
	return mux
}

func (a *Agent) registrationAcknowledgmentSnapshot() (time.Time, uint64, bool) {
	a.registrationMu.Lock()
	defer a.registrationMu.Unlock()
	lastAck := a.lastRegistrationAck
	if lastAck.IsZero() || lastAck.UnixNano() <= 0 || a.registrationAckSeq == 0 {
		return time.Time{}, 0, false
	}
	return lastAck, a.registrationAckSeq, a.now().Sub(lastAck) < a.cfg.RegistrationStaleAfter
}

func (a *Agent) recordRegistrationAcknowledgment() {
	metrics.AgentRegistrationAcks.Inc()
	now := a.now()
	a.registrationMu.Lock()
	initial := a.lastRegistrationAck.IsZero()
	failedSince := a.registrationFailedSince
	a.lastRegistrationAck = now
	if a.registrationAckSeq != ^uint64(0) {
		a.registrationAckSeq++
	}
	a.registrationLost = false
	a.registrationFailedSince = time.Time{}
	a.registrationMu.Unlock()

	switch {
	case initial:
		a.log.Info("controller registration acknowledged")
	case !failedSince.IsZero():
		a.log.Info("controller registration acknowledgment recovered", "failed_since", failedSince)
	}
}

func (a *Agent) recordRegistrationFailure(registrationErr error) {
	now := a.now()
	a.registrationMu.Lock()
	lastAck := a.lastRegistrationAck
	if lastAck.IsZero() {
		// Never acknowledged: an agent that boots into a persistent failure
		// (a rejected client certificate, a wrong controller URL) must not
		// stay silent at the default log level forever — the boot-time
		// "initial registration failed" line may have caught a transient
		// error, not the persistent one. Measure staleness from the first
		// failed attempt and report ONCE, with the current error.
		if a.firstRegistrationTry.IsZero() {
			a.firstRegistrationTry = now
		}
		if a.registrationLost || now.Sub(a.firstRegistrationTry) < a.cfg.RegistrationStaleAfter {
			a.registrationMu.Unlock()
			return
		}
		a.registrationLost = true
		a.registrationMu.Unlock()

		a.log.Warn(
			"controller registration never acknowledged",
			"since", a.firstRegistrationTry,
			"stale_after", a.cfg.RegistrationStaleAfter,
			"reason", registrationFailureReason(registrationErr),
		)
		return
	}
	// The first failure after an acknowledged registration is logged once, for
	// all the failures until the next acknowledged one, which logs that the
	// agent recovered.
	first := a.registrationFailedSince.IsZero()
	if first {
		a.registrationFailedSince = now
	}
	lost := !a.registrationLost && now.Sub(lastAck) >= a.cfg.RegistrationStaleAfter
	if lost {
		a.registrationLost = true
	}
	a.registrationMu.Unlock()

	if first {
		a.log.Info("controller registration failed, will retry", "reason", registrationFailureReason(registrationErr))
	}
	if !lost {
		return
	}
	a.log.Warn(
		"controller registration acknowledgment lost",
		"last_ack", lastAck,
		"stale_after", a.cfg.RegistrationStaleAfter,
		"reason", registrationFailureReason(registrationErr),
	)
}

// dcgmClientPath names the DCGM client that answered the attestation probe.
// The agent image carries none: an operator points the agent at the one
// installed on the node, and which one answered is exactly what an unexpected
// version mismatch needs to disclose.
func (o nvidiaObservation) dcgmClientPath() string {
	if path := strings.TrimSpace(o.dcgmPath); path != "" {
		return path
	}
	return "dcgmi from PATH"
}

// deviceHolders reports the processes holding a GPU device node right now.
//
// This rides the ordinary accelerator report rather than waiting for a reset,
// so the controller can refuse a doomed reset playbook before it cordons and
// drains anything. A driver that cannot answer, or a process table that cannot
// be read, reports nil rather than an empty list: "we did not look" and
// "nothing holds the device" must never be indistinguishable to a gate.
func (a *Agent) deviceHolders() []types.AgentDeviceHolder {
	lister, ok := a.driver.(interface {
		DeviceHolders(index int) ([]nvml.DeviceHolder, error)
	})
	if !ok {
		return nil
	}
	holders, err := lister.DeviceHolders(-1)
	if err != nil {
		return nil
	}
	out := make([]types.AgentDeviceHolder, 0, len(holders))
	for _, h := range holders {
		out = append(out, types.AgentDeviceHolder{PID: h.PID, Command: h.Command, Device: h.Device})
	}
	return out
}
