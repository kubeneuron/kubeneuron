// SPDX-License-Identifier: Apache-2.0

// Command kubeneuron-agent runs on every GPU node: it watches the kernel log
// and NVML for XID errors, pushes events to the controller, and executes
// controller-requested local actions (GPU reset, diagnostics, reboot).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kubeneuron/kubeneuron/internal/accelerator/nvidia"
	"github.com/kubeneuron/kubeneuron/internal/agent"
	"github.com/kubeneuron/kubeneuron/internal/agent/dcgm"
	"github.com/kubeneuron/kubeneuron/internal/agent/nvml"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/journal"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
	"github.com/kubeneuron/kubeneuron/pkg/accelerator"
)

var version = "dev"

// sysfsRoot is the sysfs the agent reads the node's PCI bus from, "" for
// /sys. Only tests set it.
var sysfsRoot string

func main() {
	var (
		cleanAgentData    = flag.Bool("clean-agent-data", false, "empty the agent data volume mounted for uninstall and exit")
		controllerURL     = flag.String("controller", "https://localhost:8443", "controller agent-API base URL")
		nodeName          = flag.String("node", "", "node name (default: hostname)")
		token             = flag.String("token", "", "static bearer token for controller auth (development only)")
		tokenFile         = flag.String("token-file", "", "projected Pod-bound bearer token file")
		tlsCAFile         = flag.String("tls-ca", "", "CA bundle used to verify the controller")
		tlsCertFile       = flag.String("tls-cert", "", "agent fleet client certificate")
		tlsKeyFile        = flag.String("tls-key", "", "agent fleet client private key")
		allowInsecureHTTP = flag.Bool("allow-insecure-http", false, "allow plaintext controller HTTP for local development only")
		spoolPath         = flag.String("spool", "/var/lib/kube-neuron/spool.jsonl", "event spool file")
		journalDir        = flag.String("journal-dir", "", "read-only mount of the node's systemd journal directory; kernel entries only")
		scriptsDir        = flag.String("scripts-dir", "/etc/kube-neuron/scripts", "directory of operator-provisioned remediation scripts")
		rebootCommand     = flag.String(
			"reboot-command",
			"",
			"space-separated command that reboots the host; empty uses the default, which enters PID 1's namespaces and asks systemd. Never taken from a playbook.",
		)
		healthListen         = flag.String("health-listen", ":9402", "health probe listen address")
		registrationInterval = flag.Duration(
			"registration-interval",
			30*time.Second,
			"durable controller registration interval",
		)
		registrationStaleAfter = flag.Duration(
			"registration-stale-after",
			90*time.Second,
			"time without a durable controller registration acknowledgment before readiness fails",
		)
		fakeGPU           = flag.Bool("fake-gpu", false, "use the fake GPU driver (dev/simulator)")
		requireRealDriver = flag.Bool("require-real-driver", false, "refuse to start when nvidia-smi is unavailable instead of falling back to the fake driver; set on every managed GPU node")
		runtimeDevices    = flag.Bool("nvidia-runtime-devices", false, "take nvidia-smi and the GPUs from the NVIDIA container runtime; without them, run with no GPUs instead of the fake driver or a restart")
		nvidiaSMIPath     = flag.String("nvidia-smi", "", "nvidia-smi binary path (default: nvidia-smi from PATH)")
		nodeLevelActions  = flag.Bool("enable-node-level-actions", false, "allow agent recovery actions subject to existing safety checks. Alpha, not validated on real hardware.")
		enableDestructive = flag.Bool("enable-destructive-actions", false, "permit reset/reboot/driver/script actions on this node; requires a real driver and remains subject to every controller gate")
		nvidiaObservation = flag.Bool(
			"nvidia-observation",
			false,
			"emit observation-only NVIDIA accelerator reports when a real nvidia-smi runtime is present; never enables remediation",
		)
		nvidiaDriverVersion = flag.String(
			"nvidia-driver-version",
			"",
			"deprecated NVIDIA driver profile metadata; a real nvidia-smi preflight attests the driver version instead",
		)
		nvidiaRuntimeVersion = flag.String(
			"nvidia-runtime-version",
			"",
			"expected DCGM runtime version in dcgm-X.Y form for static profiles; cannot make a report ready without a matching local probe",
		)
		nvidiaDCGMPath = flag.String(
			"nvidia-dcgmi",
			dcgm.DefaultClientPath,
			"dcgmi binary used for bounded local DCGM runtime attestation and by run_diag. The client is not bundled: the default, /usr/bin/dcgmi, is not in the agent image. The supplied client version is what the runtime profile pins.",
		)
		nvidiaDCGMEndpoint = flag.String(
			"nvidia-dcgm-endpoint",
			"",
			"DCGM host engine address for runtime attestation, e.g. 10.0.1.7:5555; empty uses dcgmi's local default. It must be this node's own engine.",
		)
		nvidiaPartitionTopology = flag.String(
			"nvidia-partition-topology",
			"unknown",
			"fallback NVIDIA partition topology for drivers without a current probe: unknown, none, mig, or other; real nvidia-smi MIG mode overrides it",
		)
		nvidiaProfileDigest = flag.String(
			"nvidia-profile-digest",
			"",
			"optional immutable digest of the NVIDIA runtime profile that supplied the observation metadata",
		)
		nvidiaControllerProfile = flag.Bool(
			"nvidia-controller-profile",
			false,
			"obtain the NVIDIA observation profile digest from the authenticated controller; mutually exclusive with --nvidia-profile-digest",
		)
		amdDetection = flag.Bool(
			"amd-detection",
			false,
			"poll amd-smi/rocm-smi as an observation-only AMD detection source; it stays disabled unless one of those binaries is actually present, and it never enables remediation",
		)
		amdSMIPath  = flag.String("amd-smi", "amd-smi", "amd-smi binary used by the AMD detection source (preferred over rocm-smi) (used only with --amd-detection)")
		rocmSMIPath = flag.String(
			"rocm-smi",
			"rocm-smi",
			"rocm-smi binary used when amd-smi is absent or fails; it reports retired pages and temperature only",
		)
		amdThermalCriticalC = flag.Float64(
			"amd-thermal-critical-c",
			0,
			"hotspot temperature at which an AMD reading becomes a thermal fault; 0 (default) observes temperatures without ever promoting one, because the critical value is SKU-specific",
		)
		amdCorrectableRateMinDelta = flag.Uint64(
			"amd-correctable-ecc-min-delta",
			0,
			"how many new corrected AMD ECC errors must accumulate before the rate fault reports again; 0 uses the built-in conservative default",
		)
		amdXGMILinkMinDelta = flag.Uint64(
			"amd-xgmi-link-min-delta",
			0,
			"kept for configuration compatibility; has no effect in this release, because XGMI link errors are not read from amd-smi",
		)
		amdBadPageThreshold = flag.Uint64(
			"amd-bad-page-threshold",
			0,
			"retired-page count at or above which an AMD GPU is reported as OUT OF SPARE MEMORY (a replace-the-device condition) rather than as having retired a page successfully; 0 (default) never makes that claim, because the bad-page budget is SKU-specific. Has no effect with amd-smi in this release: retired pages are read only from the rocm-smi fallback",
		)
		showVersion = flag.Bool("version", false, "print version and exit")
		adapters    = adapterFlags{}
	)
	flag.Func("adapter",
		"enable the registered accelerator adapter for this vendor (repeatable, e.g. -adapter=amd); NVIDIA is also enabled by -nvidia-observation",
		adapters.enable)
	flag.Func("adapter-option",
		"pass an option to an accelerator adapter as vendor.key=value (repeatable, e.g. -adapter-option=amd.tool=amd-smi)",
		adapters.option)
	flag.Parse()
	if *cleanAgentData {
		if err := emptyAgentData("/cleanup-agent-data"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *showVersion {
		fmt.Println("kubeneuron-agent", version)
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	driver, exit := selectDriver(log, driverFlags{
		fake:           *fakeGPU,
		runtimeDevices: *runtimeDevices,
		requireReal:    *requireRealDriver,
		smiPath:        *nvidiaSMIPath,
		nodeActions:    *nodeLevelActions,
	}, sysfsRoot)
	switch exit {
	case 0:
	case inventory.ExitSMIMissing:
		refuseToStart(exit)
	default:
		os.Exit(exit)
	}
	if *nodeLevelActions {
		log.Warn("Node-level recovery enabled. Alpha, not validated on real hardware.")
	}
	if *enableDestructive {
		if _, realSMI := driver.(*nvml.SMI); !realSMI {
			// Destructive actions against the fake driver would report
			// success without touching hardware — worse than failing.
			log.Error("-enable-destructive-actions requires the real nvidia-smi driver")
			os.Exit(1)
		}
		log.Warn("DESTRUCTIVE ACTIONS ENABLED on this node: reset/reboot/driver/script actions will execute when every controller gate admits them")
	}
	if *nvidiaObservation {
		if _, realSMI := driver.(*nvml.SMI); !realSMI {
			log.Warn("NVIDIA observation requested but disabled: no real nvidia-smi runtime evidence")
		} else {
			log.Info("NVIDIA observation reporting enabled", "partition_topology", *nvidiaPartitionTopology)
		}
	}

	a, err := agent.New(agent.Config{
		NodeName:                 *nodeName,
		ControllerURL:            *controllerURL,
		Token:                    *token,
		TokenFile:                *tokenFile,
		TLSCAFile:                *tlsCAFile,
		TLSCertFile:              *tlsCertFile,
		TLSKeyFile:               *tlsKeyFile,
		AllowInsecureHTTP:        *allowInsecureHTTP,
		SpoolPath:                *spoolPath,
		JournalDir:               *journalDir,
		JournalOpen:              journal.Open,
		ScriptsDir:               *scriptsDir,
		RebootCommand:            strings.Fields(*rebootCommand),
		EnableDestructiveActions: *enableDestructive,
		NodeLevelActions:         *nodeLevelActions,
		HealthListenAddress:      *healthListen,
		RegistrationInterval:     *registrationInterval,
		RegistrationStaleAfter:   *registrationStaleAfter,
		NVIDIAObservation: agent.NVIDIAObservationConfig{
			Enabled:              *nvidiaObservation,
			DriverVersion:        *nvidiaDriverVersion,
			RuntimeVersion:       *nvidiaRuntimeVersion,
			DCGMPath:             *nvidiaDCGMPath,
			DCGMEndpoint:         *nvidiaDCGMEndpoint,
			PartitionTopology:    nvidiaPartitionTopologyValue(*nvidiaPartitionTopology),
			ProfileDigest:        *nvidiaProfileDigest,
			UseControllerProfile: *nvidiaControllerProfile,
		},
		Adapters: adapters.config,
		AMDDetection: agent.AMDDetectionConfig{
			Enabled:                 *amdDetection,
			AMDSMIPath:              *amdSMIPath,
			ROCmSMIPath:             *rocmSMIPath,
			ThermalCriticalC:        *amdThermalCriticalC,
			CorrectableRateMinDelta: *amdCorrectableRateMinDelta,
			XGMILinkMinDelta:        *amdXGMILinkMinDelta,
			BadPageThreshold:        *amdBadPageThreshold,
		},
	}, driver, log)
	if err != nil {
		log.Error("fatal", "err", err)
		if *requireRealDriver && errors.Is(err, agent.ErrDriverInitialization) {
			refuseToStart(inventory.ExitDriverUnavailable)
		}
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info("kubeneuron-agent starting", "version", version, "controller", *controllerURL)
	stopTelemetry := telemetry.Start(ctx, telemetry.Options{
		ServiceName: "kubeneuron-agent",
		Version:     version,
		Gatherer:    prometheus.DefaultGatherer,
		Registerer:  prometheus.DefaultRegisterer,
		Log:         log,
	})
	err = a.Run(ctx)
	_ = stopTelemetry(context.Background())
	if err != nil {
		log.Error("fatal", "err", err)
		if *requireRealDriver && errors.Is(err, agent.ErrDriverInitialization) {
			refuseToStart(inventory.ExitDriverUnavailable)
		}
		os.Exit(1)
	}
}

// terminationLog is where the kubelet reads why a container ended, for
// kubectl describe pod to show.
var terminationLog = "/dev/termination-log"

// startRefusals say why the agent does not start, by its exit code, as its
// termination message: one line of fixed text, with no path, device address
// or nvidia-smi output, which stay in the log.
var startRefusals = map[int]string{
	inventory.ExitSMIMissing: "SMIMissing: the agent does not start: it could not find nvidia-smi, " +
		"and the node's PCI bus shows an NVIDIA GPU or cannot be read",
	inventory.ExitDriverUnavailable: "DriverUnavailable: the agent does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it",
}

// refuseToStart writes why the agent does not start where the kubelet reads
// it, and exits with code.
func refuseToStart(code int) {
	recordTermination(terminationLog, startRefusals[code])
	os.Exit(code)
}

// recordTermination writes why the agent ends where the kubelet reads it.
// Outside a Pod the file does not exist and nothing is written.
func recordTermination(path, why string) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.WriteString(why)
}

// driverWithoutSMI is the GPU driver of an agent that requires the real
// driver and finds no nvidia-smi at smiPath ("" for nvidia-smi on PATH), and
// false where the agent must not start. A node whose PCI bus, read from the
// sysfs at sysfsRoot, has no NVIDIA GPU needs no NVIDIA tooling: its agent
// runs with nvml.NoGPU, which lists no GPU and acts on none. A node whose bus
// has one, or whose bus cannot be read, is taken for a GPU node that is
// missing its tooling. The bus is read once, when the agent starts.
func driverWithoutSMI(log *slog.Logger, smiPath, sysfsRoot string) (nvml.GPUDriver, bool) {
	where := "at " + smiPath
	if smiPath == "" {
		where = "on PATH " + os.Getenv("PATH")
	}
	gpu, err := nvml.NVIDIAGPUOnPCI(sysfsRoot)
	switch {
	case err != nil:
		log.Error("no nvidia-smi "+where+", and the PCI bus cannot be read, so the node may have an NVIDIA GPU; refusing to start with the fake driver", "err", err)
		return nil, false
	case gpu != "":
		log.Error("NVIDIA GPU " + gpu + " on the PCI bus, but no nvidia-smi " + where + "; refusing to start with the fake driver")
		return nil, false
	}
	log.Info("no nvidia-smi " + where + "; no NVIDIA GPU on the PCI bus. The agent runs without GPUs, and GPU and destructive actions do not run on this node. If the node should have an NVIDIA GPU, check that its PCI bus lists it.")
	return nvml.NoGPU{}, true
}

// driverFlags are the agent flags that choose its GPU driver.
type driverFlags struct {
	fake, runtimeDevices, requireReal bool
	smiPath                           string
	// nodeActions is --enable-node-level-actions. Without a driver flag it
	// means that spec.agent.hostTooling is not set.
	nodeActions bool
}

// selectDriver is the GPU driver the agent runs with, or the code it exits
// with instead when that is not 0. The fake driver is taken only for
// -fake-gpu.
func selectDriver(log *slog.Logger, f driverFlags, sysfsRoot string) (nvml.GPUDriver, int) {
	switch {
	case f.fake:
		if f.requireReal {
			log.Error("-fake-gpu and -require-real-driver are mutually exclusive")
			return nil, 1
		}
		return &nvml.Fake{}, 0
	case f.runtimeDevices && !f.requireReal:
		driver, err := nvml.RuntimeInjected(f.smiPath, sysfsRoot)
		if err != nil {
			log.Error("no NVIDIA GPUs visible to the agent; the kernel log is still watched", "err", err)
		} else {
			log.Info("using nvidia-smi GPU driver from the container runtime")
		}
		return driver, 0
	case nvml.DetectSMI(f.smiPath):
		log.Info("using nvidia-smi GPU driver")
		return nvml.NewSMI(f.smiPath), 0
	case f.requireReal:
		// A managed GPU node must never run on the fake driver: it reports
		// success for ResetGPU and would turn missing tooling into a silent
		// lie. Crash-looping here is the honest failure mode. A node without
		// an NVIDIA GPU is not such a node (see driverWithoutSMI).
		driver, ok := driverWithoutSMI(log, f.smiPath, sysfsRoot)
		if !ok {
			return nil, inventory.ExitSMIMissing
		}
		return driver, 0
	default:
		// Only -fake-gpu takes the fake driver: it passes every idle check
		// and reset, which an agent without tooling must not do.
		return driverWithoutTooling(log, f.smiPath, sysfsRoot, f.nodeActions), 0
	}
}

// driverWithoutTooling is the driver of an agent with no nvidia-smi at
// smiPath that need not refuse to start. A node whose PCI bus, read from the
// sysfs at sysfsRoot, has no NVIDIA GPU gets nvml.NoGPU. A node whose bus has
// one, or whose bus cannot be read, gets nvml.NoDriver, which lists no GPU and
// refuses every operation on a device, saying that nvidia-smi is missing. An
// agent with node-level actions and no driver flag runs without
// spec.agent.hostTooling (see driverFlags), so with hostTooling its refusals
// also say to set it.
func driverWithoutTooling(log *slog.Logger, smiPath, sysfsRoot string, hostTooling bool) nvml.GPUDriver {
	where := "at " + smiPath
	if smiPath == "" {
		where = "on PATH " + os.Getenv("PATH")
	}
	gpu, err := nvml.NVIDIAGPUOnPCI(sysfsRoot)
	switch {
	case err != nil:
		log.Warn("no nvidia-smi "+where+", and the PCI bus cannot be read; the agent runs without GPUs and refuses GPU steps", "err", err)
	case gpu != "":
		log.Warn("NVIDIA GPU " + gpu + " on the PCI bus, but no nvidia-smi " + where + "; the agent runs without GPUs and refuses GPU steps")
	default:
		log.Info("no nvidia-smi " + where + "; no NVIDIA GPU on the PCI bus. The agent runs without GPUs, and GPU and destructive actions do not run on this node.")
		return nvml.NoGPU{}
	}
	reason := "no nvidia-smi " + where
	if hostTooling {
		reason += ": set spec.agent.hostTooling"
	}
	return nvml.NoDriver{Reason: reason}
}

// adapterFlags collects -adapter and -adapter-option into the agent's
// per-vendor adapter configuration.
type adapterFlags struct {
	config map[accelerator.Vendor]agent.AdapterConfig
}

func (f *adapterFlags) entry(vendor accelerator.Vendor) agent.AdapterConfig {
	if f.config == nil {
		f.config = map[accelerator.Vendor]agent.AdapterConfig{}
	}
	return f.config[vendor]
}

func (f *adapterFlags) enable(value string) error {
	vendor := accelerator.Vendor(strings.TrimSpace(value))
	if !vendor.Valid() {
		return fmt.Errorf("adapter vendor %q is not a valid vendor id (lowercase letters, digits, and hyphens, at most %d characters)", value, accelerator.MaxVendorLength)
	}
	entry := f.entry(vendor)
	entry.Enabled = true
	f.config[vendor] = entry
	return nil
}

func (f *adapterFlags) option(value string) error {
	qualified, optionValue, ok := strings.Cut(value, "=")
	vendorName, key, dotted := strings.Cut(qualified, ".")
	vendor := accelerator.Vendor(strings.TrimSpace(vendorName))
	key = strings.TrimSpace(key)
	if !ok || !dotted || !vendor.Valid() || key == "" {
		return fmt.Errorf("adapter option %q must be vendor.key=value", value)
	}
	entry := f.entry(vendor)
	if entry.Options == nil {
		entry.Options = map[string]string{}
	}
	entry.Options[key] = optionValue
	f.config[vendor] = entry
	return nil
}

func nvidiaPartitionTopologyValue(value string) nvidia.PartitionTopology {
	return nvidia.PartitionTopology(value)
}

func emptyAgentData(mount string) (err error) {
	root, err := os.OpenRoot(mount)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	return nil
}
