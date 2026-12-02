// SPDX-License-Identifier: Apache-2.0

package amdhealth

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// fuzzFixture is a made-up tool output in testdata.
func fuzzFixture(f *testing.F, name string) []byte {
	f.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		f.Fatal(err)
	}
	return data
}

// checkSamples fails t for a sample outside what the parsers document: a
// GPU index that is not negative, finite temperatures, a PCI address in lower
// case without surrounding white space, and an identity that the JSON wire
// carries unchanged.
func checkSamples(t *testing.T, samples []sample) {
	t.Helper()
	for _, s := range samples {
		if s.index < 0 {
			t.Fatalf("GPU index %d", s.index)
		}
		if s.hotspotC != nil && (math.IsNaN(*s.hotspotC) || math.IsInf(*s.hotspotC, 0)) {
			t.Fatalf("GPU %d temperature %v", s.index, *s.hotspotC)
		}
		if s.bdf != strings.ToLower(strings.TrimSpace(s.bdf)) {
			t.Fatalf("GPU %d PCI address %q", s.index, s.bdf)
		}
		data, err := json.Marshal(types.AgentEvent{GPUIndex: s.index, GPUUUID: s.uuid, PCIAddr: s.bdf})
		if err != nil {
			t.Fatal(err)
		}
		var wire types.AgentEvent
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.GPUIndex != s.index || wire.GPUUUID != s.uuid || wire.PCIAddr != s.bdf {
			t.Fatalf("the JSON wire carries GPU %d %q at %q as %d %q at %q", s.index, s.uuid, s.bdf, wire.GPUIndex, wire.GPUUUID, wire.PCIAddr)
		}
	}
}

// amd-smi metric and list, and rocm-smi, print JSON whose shape varies by
// release. What the parsers take from it is checked by checkSamples; rocm-smi
// gives no UUID.
func FuzzAMDToolOutput(f *testing.F) {
	rocm := fuzzFixture(f, "synthetic-rocm-smi-retiredpages-temp.json")
	for _, files := range [][2]string{
		{"synthetic-amd-smi-metric-faults.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-healthy.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-unreadable.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-faults-gpu-data.json", "synthetic-amd-smi-list-gpu-data.json"},
	} {
		f.Add(fuzzFixture(f, files[0]), fuzzFixture(f, files[1]), rocm)
	}
	f.Fuzz(func(t *testing.T, metric, list, rocm []byte) {
		w := &Watcher{}
		if samples, err := w.parseAMDSMI(metric); err == nil {
			w.joinAMDSMIList(samples, list, nil)
			checkSamples(t, samples)
		}
		if samples, err := w.parseROCmSMI(rocm); err == nil {
			checkSamples(t, samples)
			for _, s := range samples {
				if s.uuid != "" {
					t.Fatalf("UUID %q from rocm-smi", s.uuid)
				}
			}
		}
	})
}

// An amd-smi number arrives bare, quoted or in a {"value": …} envelope. A
// counter read from it is the whole number it states, and a temperature a
// finite one; anything else is absent.
func FuzzAMDNumber(f *testing.F) {
	for _, value := range []string{`9`, `"2"`, `{"value": 109, "unit": "C"}`, `{"value": "N/A", "unit": "C"}`, `"N/A"`, `null`} {
		f.Add([]byte(value))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var n amdNumber
		if err := n.UnmarshalJSON(data); err != nil {
			t.Fatalf("UnmarshalJSON(%q): %v", data, err)
		}
		if c := n.count(); c != nil && (n.val < 0 || math.Abs(float64(*c)-n.val) >= 1) {
			t.Fatalf("counter %d from %v (%q)", *c, n.val, data)
		}
		if c := n.temperature(); c != nil && (math.IsNaN(*c) || math.IsInf(*c, 0)) {
			t.Fatalf("temperature %v from %q", *c, data)
		}
	})
}
