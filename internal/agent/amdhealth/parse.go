// SPDX-License-Identifier: Apache-2.0

package amdhealth

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// sample is one GPU's health reading, normalized away from whichever tool
// produced it. Every metric is a POINTER because "absent" and "zero" must stay
// distinguishable: a field the tool did not report yields no fault series at
// all, while a reported zero is genuine evidence of health that anchors the
// counter baseline. Collapsing the two would let an unrecognized tool version
// look like a healthy GPU forever.
type sample struct {
	index int
	uuid  string
	bdf   string
	// refused is a GPU index that two records or names gave in one poll. It
	// carries no reading: the GPU is present, but which reading is its own
	// cannot be told.
	refused bool

	eccUncorrectable *uint64
	eccCorrectable   *uint64
	retiredPages     *uint64
	hotspotC         *float64
}

// amdSMIDevice is the subset of one `amd-smi metric --json` device record this
// parser reads: the GPU index, the ECC totals and the hotspot temperature.
// The field names follow the amd-smi CLI source (ROCm 6.2 to 7.2); they have
// not been checked against a capture from AMD hardware.
//
// The record carries no PCI address and no UUID: amd-smi prints those in
// `list`, which pollAMDSMI joins by GPU index. XGMI errors, retired pages and
// thermal throttling are not read from amd-smi in this release. In `metric`
// the XGMI field is a status, not a counter, retired pages come from other
// commands, and the throttle status covers every cause, not only heat.
type amdSMIDevice struct {
	GPU *int `json:"gpu"`
	ECC *struct {
		TotalCorrectableCount   amdNumber `json:"total_correctable_count"`
		TotalUncorrectableCount amdNumber `json:"total_uncorrectable_count"`
	} `json:"ecc"`
	Temperature *struct {
		Hotspot amdNumber `json:"hotspot"`
	} `json:"temperature"`
}

// amdSMIListEntry is one device of `amd-smi list --json`: the index that joins
// it to `metric`, and the device's identity.
type amdSMIListEntry struct {
	GPU  *int   `json:"gpu"`
	BDF  string `json:"bdf"`
	UUID string `json:"uuid"`
}

// amdNumber reads the several shapes a numeric metric arrives in: a bare
// number, a quoted number, or the {"value": N, "unit": "C"} envelope amd-smi
// uses for physical quantities. "N/A", null, and anything unparseable are
// recorded as ABSENT rather than zero — an unreadable counter must not become a
// zero that the next poll reads as a large increase.
type amdNumber struct {
	set bool
	val float64
}

func (n *amdNumber) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed[0] == '{' {
		var envelope struct {
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil || len(envelope.Value) == 0 {
			return nil
		}
		return n.UnmarshalJSON(envelope.Value)
	}
	var quoted string
	if trimmed[0] == '"' {
		if err := json.Unmarshal(data, &quoted); err != nil {
			return nil
		}
	} else {
		quoted = trimmed
	}
	quoted = strings.TrimSpace(strings.TrimSuffix(quoted, "%"))
	f, err := strconv.ParseFloat(quoted, 64)
	if err != nil {
		return nil
	}
	n.set, n.val = true, f
	return nil
}

// count returns the value as a non-negative counter, or nil when it is absent
// or not a sane counter. A negative or non-finite reading is a parse the tool
// and this code disagree about, so it is discarded rather than coerced. So is
// one beyond what a uint64 holds: converted, it would become whatever number
// the platform's float conversion makes of it.
func (n amdNumber) count() *uint64 {
	if !n.set || n.val < 0 || math.IsNaN(n.val) || math.IsInf(n.val, 0) || n.val >= 1<<64 {
		return nil
	}
	v := uint64(n.val)
	return &v
}

func (n amdNumber) temperature() *float64 {
	if !n.set || math.IsNaN(n.val) || math.IsInf(n.val, 0) {
		return nil
	}
	v := n.val
	return &v
}

func (w *Watcher) pollAMDSMI(ctx context.Context) ([]sample, error) {
	// --json is requested explicitly: the human-readable table is formatted for
	// eyes and reflows between releases, while a schema drift in the JSON shows
	// up as a missing field, which this parser turns into silence rather than a
	// misread number.
	out, err := w.runAMDSMI(ctx, "metric", "--json")
	if err != nil {
		return nil, err
	}
	samples, err := w.parseAMDSMI(out)
	if err != nil {
		return nil, err
	}
	list, listErr := w.runAMDSMI(ctx, "list", "--json")
	w.joinAMDSMIList(samples, list, listErr)
	return samples, nil
}

func (w *Watcher) runAMDSMI(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := w.run(ctx, w.AMDSMIPath, args...)
	if err != nil {
		return nil, fmt.Errorf("amd-smi %s: %w (output: %s)", strings.Join(args, " "), err, firstLine(out))
	}
	return out, nil
}

// joinAMDSMIList fills in each sample's PCI address and UUID from
// `amd-smi list --json`, matched by GPU index. A failed or unreadable list, or
// a GPU the list does not name, keeps the readings: an event without an address
// is more use than no event, and the event says the address was not read.
func (w *Watcher) joinAMDSMIList(samples []sample, out []byte, err error) {
	var entries []amdSMIListEntry
	if err == nil {
		entries, err = amdSMIRecords[amdSMIListEntry](out)
	}
	if err != nil {
		w.logOnce("amd-smi-list-failed", slog.LevelWarn,
			"amd-smi list failed; amd-smi events carry no PCI address or UUID and say that the address was not read",
			"err", err)
		return
	}
	byIndex := make(map[int]amdSMIListEntry, len(entries))
	shared := map[int]bool{}
	for _, e := range entries {
		if e.GPU != nil {
			if _, ok := byIndex[*e.GPU]; ok {
				shared[*e.GPU] = true
			}
			byIndex[*e.GPU] = e
		}
	}
	for i := range samples {
		if samples[i].refused {
			continue
		}
		// A list that names one index twice gives two addresses for the
		// GPU and no way to tell which is its own; taking either would be
		// a guess about which device the events are about.
		if shared[samples[i].index] {
			w.logOnce("amd-smi-list-shared-index", slog.LevelWarn,
				"amd-smi list names more than one device for one GPU index; its events say that the address was not read",
				"gpu", samples[i].index)
			continue
		}
		e, ok := byIndex[samples[i].index]
		if !ok {
			w.logOnce("amd-smi-list-missing", slog.LevelWarn,
				"amd-smi list does not name a GPU that amd-smi metric reports; its events say that the address was not read",
				"gpu", samples[i].index)
			continue
		}
		samples[i].bdf = normalizeBDF(e.BDF)
		samples[i].uuid = strings.TrimSpace(e.UUID)
	}
}

// parseAMDSMI converts `amd-smi metric --json` into samples. A device record
// without a GPU index is dropped with a log line: every downstream identity
// (the dedup key, the incident target) is per device, so an unindexed record
// could only be attributed by guessing.
func (w *Watcher) parseAMDSMI(out []byte) ([]sample, error) {
	devices, err := amdSMIRecords[amdSMIDevice](out)
	if err != nil {
		return nil, err
	}
	w.logOnce("amd-smi-not-read", slog.LevelInfo,
		"section not available: XGMI link errors, retired pages and thermal throttling are not read from amd-smi in this release",
		"sections", "xgmi, retired-pages, thermal-throttle")
	var samples []sample
	for _, d := range devices {
		// A negative index is no index either: -1 is how an event says that
		// it names no GPU.
		if d.GPU == nil || *d.GPU < 0 {
			w.logOnce("amd-smi-unindexed", slog.LevelWarn,
				"amd-smi reported a device record without a gpu index; refusing to attribute its metrics")
			continue
		}
		s := sample{index: *d.GPU}
		if d.ECC != nil {
			s.eccUncorrectable = d.ECC.TotalUncorrectableCount.count()
			s.eccCorrectable = d.ECC.TotalCorrectableCount.count()
			// A section that exists but whose counters cannot be read is the
			// most dangerous state this source can be in: it looks like a
			// healthy GPU forever. Name it, once, so the blindness is
			// discoverable without a hardware autopsy.
			w.warnUnreadableSection("ecc", s.index, s.eccUncorrectable == nil && s.eccCorrectable == nil)
		}
		if d.Temperature != nil {
			s.hotspotC = d.Temperature.Hotspot.temperature()
			w.warnUnreadableSection("temperature", s.index, s.hotspotC == nil)
		}
		if s.isEmpty() {
			w.logOnce("amd-smi-no-fields", slog.LevelWarn,
				"amd-smi output carried no field this parser recognizes; observing only (the fixtures are synthetic and may not match this amd-smi version)",
				"gpu", s.index)
		}
		samples = append(samples, s)
	}
	samples = w.refuseSharedIndexes(samples, "amd-smi")
	if len(samples) == 0 && len(devices) > 0 {
		return nil, fmt.Errorf("amd-smi reported %d devices, none of them attributable", len(devices))
	}
	return samples, nil
}

// amdSMIRecords returns the device records of amd-smi JSON output in either of
// the two shapes amd-smi prints. Up to ROCm 6.4 the output is a bare array of
// device records. From ROCm 7.0 the CLI groups records by kind into one object,
// the GPUs under "gpu_data" next to keys such as "cpu_data" on hosts with AMD
// CPUs. Any other shape is an error, never an empty list: an empty list means
// "no devices", which the watcher handles as a statement about the tool, while
// an unreadable shape must say that it was unreadable.
func amdSMIRecords[T any](out []byte) ([]T, error) {
	var top any
	if err := json.Unmarshal(out, &top); err != nil {
		return nil, fmt.Errorf("decode amd-smi JSON: %w", err)
	}
	var records []T
	switch v := top.(type) {
	case []any:
		if err := json.Unmarshal(out, &records); err != nil {
			return nil, fmt.Errorf("decode amd-smi JSON device array: %w", err)
		}
	case map[string]any:
		var grouped struct {
			GPUData *[]T `json:"gpu_data"`
		}
		if err := json.Unmarshal(out, &grouped); err != nil {
			return nil, fmt.Errorf("decode amd-smi JSON gpu_data: %w", err)
		}
		if grouped.GPUData == nil {
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			return nil, fmt.Errorf("unrecognized amd-smi JSON: an object without a gpu_data array (keys: %s)", strings.Join(keys, ", "))
		}
		records = *grouped.GPUData
	default:
		return nil, fmt.Errorf("unrecognized amd-smi JSON: top level is %s, not a device array or an object with gpu_data", jsonKind(top))
	}
	return records, nil
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case float64:
		return "a number"
	case bool:
		return "a boolean"
	}
	return fmt.Sprintf("%T", v)
}

// warnUnreadableSection reports, once per section, that the tool printed a
// health section this parser could not read a value out of. It is the
// difference between "this GPU is fine" and "this source is blind to that
// GPU", which no metric downstream can distinguish on its own.
func (w *Watcher) warnUnreadableSection(section string, index int, unreadable bool) {
	if !unreadable {
		return
	}
	w.logOnce("unreadable-"+section, slog.LevelWarn,
		"AMD tool reported a health section whose values this parser could not read; that series is NOT monitored",
		"section", section, "gpu", index)
}

// isEmpty reports whether a sample carries no health field at all — a device
// this source can see but says nothing about.
func (s sample) isEmpty() bool {
	return s.eccUncorrectable == nil && s.eccCorrectable == nil && s.retiredPages == nil && s.hotspotC == nil
}

func (w *Watcher) pollROCmSMI(ctx context.Context) ([]sample, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := w.run(ctx, w.ROCmSMIPath, "--showretiredpages", "--showtemp", "--json")
	if err != nil {
		return nil, fmt.Errorf("rocm-smi --showretiredpages --showtemp --json: %w (output: %s)", err, firstLine(out))
	}
	return w.parseROCmSMI(out)
}

var rocmCardRe = regexp.MustCompile(`^card(\d+)$`)

// parseROCmSMI reads the deliberately narrow rocm-smi fallback: retired pages
// and temperature only, matching the flags the poll passes. rocm-smi's JSON keys
// are long human-readable labels that vary by ROCm release, so keys are matched
// by substring rather than exact spelling, and a key that matches nothing is
// ignored.
//
// It deliberately does NOT set a UUID. rocm-smi's "Unique ID" is a different
// identifier from the UUID amd-smi reports, and letting one GPU carry two
// identities depending on which tool answered would fragment incident identity
// across a fallback. The event stays unattributed-but-addressed: index and PCI
// address are still carried, which is what the agent's dedup uses.
func (w *Watcher) parseROCmSMI(out []byte) ([]sample, error) {
	var cards map[string]map[string]json.RawMessage
	if err := json.Unmarshal(out, &cards); err != nil {
		return nil, fmt.Errorf("decode rocm-smi JSON: %w", err)
	}
	var samples []sample
	for card, fields := range cards {
		m := rocmCardRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(card)))
		if m == nil {
			// "system" and other non-card sections appear in the same object.
			continue
		}
		index, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		s := sample{index: index}
		for key, raw := range fields {
			label := strings.ToLower(key)
			value := rocmScalar(raw)
			switch {
			case strings.Contains(label, "pci bus"):
				s.bdf = normalizeBDF(value)
			case strings.Contains(label, "retired page"):
				n, ok := parseCount(value)
				if ok {
					s.retiredPages = &n
				}
				w.warnUnreadableSection("rocm-retired-pages", index, !ok)
			case strings.Contains(label, "temperature") &&
				(strings.Contains(label, "junction") || strings.Contains(label, "hotspot")):
				// ParseFloat also reads "inf" and "nan", which are no
				// temperature; an amd-smi reading is refused the same way.
				if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					s.hotspotC = &f
				}
			}
		}
		if s.isEmpty() {
			w.logOnce("rocm-smi-no-fields", slog.LevelWarn,
				"rocm-smi output carried no field this parser recognizes; observing only (the fixtures are synthetic and may not match this rocm-smi version)",
				"card", card)
		}
		samples = append(samples, s)
	}
	return w.refuseSharedIndexes(samples, "rocm-smi"), nil
}

// refuseSharedIndexes keeps one sample per GPU index. Where two records or
// names give one index, as amd-smi records that share a gpu or rocm-smi's card0
// and card00 would, which of them is the GPU cannot be told. Reading both
// would compare one record's counters with the other's as if they were one
// GPU's over time, so a single poll could read an increase between them and
// raise a fault. The index keeps one refused sample instead: the GPU is
// neither read nor taken for lost while the tool reports it twice.
func (w *Watcher) refuseSharedIndexes(samples []sample, tool string) []sample {
	count := make(map[int]int, len(samples))
	for _, s := range samples {
		count[s.index]++
	}
	out := make([]sample, 0, len(samples))
	for _, s := range samples {
		switch count[s.index] {
		case 0:
			// Its refused sample is already in out.
		case 1:
			out = append(out, s)
		default:
			w.logOnce(tool+"-shared-index", slog.LevelWarn,
				tool+" reported more than one device for one GPU index; that GPU is not read while it does",
				"gpu", s.index)
			out = append(out, sample{index: s.index, refused: true})
			count[s.index] = 0
		}
	}
	return out
}

// rocmScalar renders a rocm-smi field value as text. rocm-smi quotes almost
// everything, but a release that emits a bare number must not be lost.
func rocmScalar(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return strings.TrimSpace(s)
	}
	return trimmed
}

// parseCount reads a counter field, tolerating "N/A" and thousands separators.
// ok is false for unparseable values so they are ignored rather than counted as
// zero, which a later poll would misread as a fresh increase.
func parseCount(value string) (uint64, bool) {
	v := strings.TrimSpace(value)
	if v == "" || strings.EqualFold(v, "N/A") {
		return 0, false
	}
	v = strings.ReplaceAll(v, ",", "")
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// normalizeBDF lowercases a PCI address so the same device compares equal
// whichever tool printed it; AMD tools disagree on case. The value is otherwise
// left exactly as reported: rewriting an address the agent cannot verify would
// invent device identity.
func normalizeBDF(bdf string) string {
	return strings.ToLower(strings.TrimSpace(bdf))
}
