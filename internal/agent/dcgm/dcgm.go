// SPDX-License-Identifier: Apache-2.0

// Package dcgm provides a deliberately narrow, bounded local DCGM version
// probe. It does not run diagnostics or modify the host; it only supplies
// attested runtime identity for the accelerator readiness contract.
package dcgm

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const probeTimeout = 5 * time.Second

// DefaultClientPath is the DCGM client the agent runs, in its own container,
// when no other is named. The agent image has no client there: KubeNeuron does
// not ship or install one, so until an operator names the node's client
// (hostTooling.dcgmiPath), nothing answers at this path, attestation stays
// degraded and run_diag refuses before it starts.
//
// It is an absolute path on purpose. The agent's PATH begins with the host
// tooling directory (nvidia-smi must come from the host, to match the host
// driver), so a bare "dcgmi" lookup would silently prefer whatever client
// happens to be installed on the node. That makes the attested runtime version
// a property of how each node was provisioned: one fleet, one profile, and
// nodes quietly attesting different versions. Attestation gates destructive
// actions, so it resolves to one known binary unless an operator names another.
const DefaultClientPath = "/usr/bin/dcgmi"

var versionPattern = regexp.MustCompile(`(?i)\b(?:dcgmi|dcgm)\b[^0-9\r\n]*\b(v?[0-9]+(?:\.[0-9]+){1,3}(?:[-+][0-9a-z.-]+)?)\b`)
var discoveryCountPattern = regexp.MustCompile(`(?im)\b([0-9]+)\s+GPUs?\s+found\b`)

// discoveryIDPattern and discoveryUUIDPattern read the GPU table of `dcgmi
// discovery -l`: a row "| <GPU ID> | Name: ..." and, below it in the same
// entry, "|        | Device UUID: GPU-...".
var discoveryIDPattern = regexp.MustCompile(`^\|\s*([0-9]+)\s*\|`)
var discoveryUUIDPattern = regexp.MustCompile(`\bDevice UUID:\s*(GPU-[0-9A-Za-z-]+)`)

// dmonRowPattern matches a `dcgmi dmon` data row: "GPU <GPU ID> <value>".
var dmonRowPattern = regexp.MustCompile(`^GPU\s+([0-9]+)\s+(\S+)\s*$`)

// persistenceModeFieldID is DCGM_FI_DEV_GPU_PERSISTENCE_MODE (formerly
// DCGM_FI_DEV_PERSISTENCE_MODE): 1 where the GPU's persistence mode is on, 0
// where it is off.
const persistenceModeFieldID = "66"

// persistenceModeSamples is how many samples PersistenceModes takes. The
// engines sampled so far read the mode in the first; the later two cover an
// engine whose first sample of the field is N/A.
const persistenceModeSamples = "3"

type runner func(context.Context, string, ...string) ([]byte, error)

// Prober runs the DCGM CLI mounted into the agent's reviewed runtime image.
// Path defaults to dcgmi from PATH.
type Prober struct {
	Path string
	// Endpoint is the DCGM host engine address, e.g. "10.0.1.7:5555".
	// Empty uses dcgmi's own default (the local engine). The caller is
	// responsible for it naming this node: an endpoint pointing elsewhere
	// would attest the wrong hardware.
	Endpoint string
	run      runner
}

// New returns a bounded DCGM version prober.
// NewWithEndpoint builds a prober that talks to a specific host engine.
func NewWithEndpoint(path, endpoint string) *Prober {
	p := New(path)
	p.Endpoint = strings.TrimSpace(endpoint)
	return p
}

func New(path string) *Prober {
	if path == "" {
		path = "dcgmi"
	}
	return &Prober{Path: path, run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}}
}

// EngineArgs points a dcgmi subcommand at a host engine; an empty endpoint
// leaves dcgmi's own default. The flag must follow the subcommand: dcgmi
// parses "dcgmi discovery --host X -l" but answers "dcgmi --host X discovery
// -l" with its usage text, which a caller reading only the exit status would
// mistake for a working command.
func EngineArgs(endpoint string) []string {
	if endpoint = strings.TrimSpace(endpoint); endpoint == "" {
		return nil
	}
	return []string{"--host", endpoint}
}

// hostArgs points dcgmi at the configured host engine. Only queries that
// need the engine carry it; --version answers from the client binary alone.
func (p *Prober) hostArgs() []string {
	if p == nil {
		return nil
	}
	return EngineArgs(p.Endpoint)
}

// Version returns a normalized exact DCGM version, prefixed with dcgm-. It
// rejects arbitrary command text rather than accepting a configured/image tag
// as runtime evidence.
//
// This is the version of the DCGM *client*, not of the host engine it talks
// to: `dcgmi --version` answers from the local binary and never contacts the
// engine, and dcgmi exposes no command that reports the engine's build. With
// the GPU Operator the two differ in practice — a 4.6.1 client happily serves a
// 4.5.2 engine — so an AcceleratorRuntimeProfile's runtimeVersion pins the
// client the agent carries, and the engine is attested separately by GPUCount:
// a live connection whose device count must match the independent nvidia-smi
// inventory. Both must hold before a report can be ready.
func (p *Prober) Version(ctx context.Context) (string, error) {
	if p == nil || strings.TrimSpace(p.Path) == "" {
		return "", fmt.Errorf("DCGM version probe is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := p.run(ctx, p.Path, "--version")
	if err != nil {
		return "", fmt.Errorf("dcgmi --version: %w (output: %s)", err, firstLine(out))
	}
	version, err := parseVersion(string(out))
	if err != nil {
		return "", fmt.Errorf("%w (output: %s)", err, firstLine(out))
	}
	// The pattern ignores case, so the version may start with "v" or "V".
	return "dcgm-" + strings.TrimLeft(version, "vV"), nil
}

// GPUCount verifies the DCGM host-engine connection without changing health
// watches or starting a diagnostic. NVIDIA documents `dcgmi discovery -l` as
// the installation verification command; its count is later compared with the
// independent nvidia-smi inventory before an agent can claim a ready runtime.
func (p *Prober) GPUCount(ctx context.Context) (int, error) {
	count, _, err := p.DiscoverGPUs(ctx)
	return count, err
}

// DiscoverGPUs is GPUCount that also returns, from the same
// `dcgmi discovery -l`, the UUID of every DCGM GPU ID (see
// parseDiscoveryUUIDs), so that PersistenceModes needs no second discovery.
func (p *Prober) DiscoverGPUs(ctx context.Context) (int, map[int]string, error) {
	if p == nil || strings.TrimSpace(p.Path) == "" {
		return 0, nil, fmt.Errorf("DCGM discovery probe is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := append([]string{"discovery"}, p.hostArgs()...)
	out, err := p.run(ctx, p.Path, append(args, "-l")...)
	if err != nil {
		return 0, nil, fmt.Errorf("dcgmi discovery -l: %w (output: %s)", err, firstLine(out))
	}
	match := discoveryCountPattern.FindStringSubmatch(string(out))
	if len(match) != 2 {
		return 0, nil, fmt.Errorf("dcgmi discovery -l returned no GPU count (output: %s)", firstLine(out))
	}
	count, err := strconv.Atoi(match[1])
	if err != nil || count <= 0 {
		return 0, nil, fmt.Errorf("dcgmi discovery -l returned invalid GPU count %q", match[1])
	}
	return count, parseDiscoveryUUIDs(string(out)), nil
}

// PersistenceModes returns the persistence mode of every GPU by its UUID, as
// the host engine sees it: true where it is on, false where it is off. uuids
// maps DCGM's GPU IDs to UUIDs, as DiscoverGPUs returned them.
//
// It asks DCGM, not nvidia-smi in the agent's container. Where
// nvidia-persistenced keeps the mode on, nvidia-smi learns that from the
// daemon on the host, and from a container that cannot reach the daemon it
// says the mode is off. DCGM's engine runs where the daemon is.
//
// The engine's rows name GPUs by DCGM's own ID, so they are matched to UUIDs
// by that ID, never by position. dmon takes persistenceModeSamples samples,
// one second apart, and a GPU's mode is its last sample that reads 1 or 0:
// the first sample of a field the engine did not watch before can be N/A. A
// GPU is left out when its ID has no single UUID or when no sample reads 1
// or 0 (N/A, a blank field, a layout this build cannot read): a mode is
// reported only where it was read.
func (p *Prober) PersistenceModes(ctx context.Context, uuids map[int]string) (map[string]bool, error) {
	if p == nil || strings.TrimSpace(p.Path) == "" {
		return nil, fmt.Errorf("DCGM persistence mode probe is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := append([]string{"dmon"}, p.hostArgs()...)
	out, err := p.run(ctx, p.Path, append(args, "-e", persistenceModeFieldID, "-c", persistenceModeSamples)...)
	if err != nil {
		return nil, fmt.Errorf("dcgmi dmon -e %s: %w (output: %s)", persistenceModeFieldID, err, firstLine(out))
	}
	modes := map[string]bool{}
	for id, value := range parseDmonValues(string(out)) {
		if uuid, known := uuids[id]; known {
			modes[uuid] = value == "1"
		}
	}
	return modes, nil
}

// parseDiscoveryUUIDs maps DCGM GPU IDs to UUIDs from the GPU table of
// `dcgmi discovery -l`. The table ends at the next "... found" line, where
// the tables of other entities (switches, CPUs) begin. An ID with no UUID or
// more than one, and a UUID under two IDs, are left out.
func parseDiscoveryUUIDs(out string) map[int]string {
	found := map[int][]string{}
	owners := map[string]int{}
	inGPUs, id := false, -1
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if discoveryCountPattern.MatchString(line) {
			inGPUs, id = true, -1
			continue
		}
		if strings.HasSuffix(strings.TrimRight(line, "."), "found") || strings.Contains(line, " found ") {
			inGPUs = false
			continue
		}
		if !inGPUs {
			continue
		}
		if m := discoveryIDPattern.FindStringSubmatch(line); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				id = -1
				continue
			}
			id = n
		}
		m := discoveryUUIDPattern.FindStringSubmatch(line)
		if m == nil || id < 0 {
			continue
		}
		found[id] = append(found[id], m[1])
		owners[m[1]]++
	}
	uuids := map[int]string{}
	for id, list := range found {
		if len(list) == 1 && owners[list[0]] == 1 {
			uuids[id] = list[0]
		}
	}
	return uuids
}

// parseDmonValues reads the GPU rows of `dcgmi dmon` for one field: for
// each GPU ID, the last of its values that is 1 or 0. Any other value, such
// as N/A, is not a reading.
func parseDmonValues(out string) map[int]string {
	values := map[int]string{}
	for _, line := range strings.Split(out, "\n") {
		m := dmonRowPattern.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || m[2] != "1" && m[2] != "0" {
			continue
		}
		id, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		values[id] = m[2]
	}
	return values
}

// firstLine is what an error keeps of a probe's output: the line that says
// why it failed, such as the loader's missing library, goes to the agent
// log with the error, never into the report.
func firstLine(out []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return line
}

func parseVersion(output string) (string, error) {
	match := versionPattern.FindStringSubmatch(output)
	if len(match) != 2 {
		return "", fmt.Errorf("dcgmi --version returned no recognizable DCGM version")
	}
	return match[1], nil
}
