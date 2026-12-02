// SPDX-License-Identifier: Apache-2.0

package amdhealth

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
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

// checkRefusals fails t unless samples hold every GPU index the tool gave once,
// and an index it gave more than once as a refused sample with no reading and
// no identity.
func checkRefusals(t *testing.T, samples []sample, given map[int]int) {
	t.Helper()
	sampled := map[int]bool{}
	for _, s := range samples {
		if sampled[s.index] {
			t.Fatalf("GPU %d sampled twice", s.index)
		}
		sampled[s.index] = true
		if s.refused != (given[s.index] > 1) {
			t.Fatalf("GPU %d given %d times, refused %v", s.index, given[s.index], s.refused)
		}
		if s.refused && s != (sample{index: s.index, refused: true}) {
			t.Fatalf("refused GPU %d carries %+v", s.index, s)
		}
	}
	for index := range given {
		if !sampled[index] {
			t.Fatalf("GPU %d given but not sampled", index)
		}
	}
}

// amd-smi metric and list, and rocm-smi, print JSON whose shape varies by
// release. What the parsers take from it is checked by checkSamples and
// checkRefusals; rocm-smi gives no UUID, and a GPU that the list names twice
// takes neither address.
func FuzzAMDToolOutput(f *testing.F) {
	rocm := fuzzFixture(f, "synthetic-rocm-smi-retiredpages-temp.json")
	list := fuzzFixture(f, "synthetic-amd-smi-list.json")
	for _, files := range [][2]string{
		{"synthetic-amd-smi-metric-faults.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-healthy.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-unreadable.json", "synthetic-amd-smi-list.json"},
		{"synthetic-amd-smi-metric-faults-gpu-data.json", "synthetic-amd-smi-list-gpu-data.json"},
	} {
		f.Add(fuzzFixture(f, files[0]), fuzzFixture(f, files[1]), rocm)
	}
	f.Add([]byte(`[{"gpu":0,"ecc":{"total_uncorrectable_count":0}},{"gpu":0,"ecc":{"total_uncorrectable_count":3}},{"gpu":1}]`), list,
		[]byte(`{"card0":{"PCI Bus":"0000:C3:00.0"},"card00":{"PCI Bus":"0000:C6:00.0"},"card1":{"PCI Bus":"0000:C9:00.0"}}`))
	f.Add([]byte(`[{"gpu":0},{"gpu":1}]`), []byte(`[{"gpu":0,"bdf":"0000:C3:00.0"},{"gpu":0,"bdf":"0000:C6:00.0"},{"gpu":1}]`), rocm)
	f.Fuzz(func(t *testing.T, metric, list, rocm []byte) {
		w := &Watcher{}
		if samples, err := w.parseAMDSMI(metric); err == nil {
			w.joinAMDSMIList(samples, list, nil)
			checkSamples(t, samples)
			records, _ := amdSMIRecords[amdSMIDevice](metric)
			given := map[int]int{}
			for _, d := range records {
				if d.GPU != nil && *d.GPU >= 0 {
					given[*d.GPU]++
				}
			}
			checkRefusals(t, samples, given)
			if entries, err := amdSMIRecords[amdSMIListEntry](list); err == nil {
				listed := map[int]int{}
				for _, e := range entries {
					if e.GPU != nil {
						listed[*e.GPU]++
					}
				}
				for _, s := range samples {
					if listed[s.index] > 1 && (s.uuid != "" || s.bdf != "") {
						t.Fatalf("GPU %d took %q at %q from a list that names it %d times", s.index, s.uuid, s.bdf, listed[s.index])
					}
				}
			}
		}
		if samples, err := w.parseROCmSMI(rocm); err == nil {
			checkSamples(t, samples)
			for _, s := range samples {
				if s.uuid != "" {
					t.Fatalf("UUID %q from rocm-smi", s.uuid)
				}
			}
			var cards map[string]map[string]json.RawMessage
			if err := json.Unmarshal(rocm, &cards); err != nil {
				t.Fatal(err)
			}
			given := map[int]int{}
			for card := range cards {
				if m := rocmCardRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(card))); m != nil {
					if index, err := strconv.Atoi(m[1]); err == nil {
						given[index]++
					}
				}
			}
			checkRefusals(t, samples, given)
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
