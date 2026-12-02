// SPDX-License-Identifier: Apache-2.0

package gpuhealth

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

// addFixtures seeds f with the made-up tool output in testdata, each followed
// by args.
func addFixtures(f *testing.F, names []string, args ...any) {
	f.Helper()
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(append([]any{string(data)}, args...)...)
	}
}

// dcgmi dmon prints rows of "GPU <index> <last XID>". What the parser takes
// from them is, per row whose XID is a positive number, one level series of
// that GPU with the XID as its value. Every line other than a comment or a
// blank one counts at most once, as a row or as unreadable.
func FuzzParseDCGMXID(f *testing.F) {
	addFixtures(f, []string{"dcgmi-dmon-xid.txt"})
	f.Add("# Entity  XID\nDEV 0    N/A\nDEV 1    79\n")
	f.Add("GPU 0 N/A\nGPU 1 ERR!\n")
	f.Fuzz(func(t *testing.T, out string) {
		candidates, unreadable, rows, err := parseDCGMXID(out)
		if err != nil {
			t.Fatalf("parseDCGMXID(%q): %v", out, err)
		}
		lines := 0
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				lines++
			}
		}
		if unreadable < 0 || rows < 0 || unreadable+rows > lines || len(candidates) > rows {
			t.Fatalf("%d candidates, %d rows and %d unreadable lines from %d lines", len(candidates), rows, unreadable, lines)
		}
		for _, c := range candidates {
			if c.index < 0 || c.xid <= 0 || c.fault != nil || !c.level || c.value != uint64(c.xid) ||
				c.key != "dcgm-xid-"+strconv.Itoa(c.index) || c.uuid != "" {
				t.Fatalf("candidate %+v from %q", c, out)
			}
		}
	})
}

// nvidia-smi -q prints a block per GPU. What the parser takes from a block is
// at most an ECC series and a row-remap series of that GPU, and its UUID where
// the block names one: a GPU-… or MIG-… identity, as the inventory takes, that
// the JSON wire carries unchanged. The ECC series is the sum of the block's
// volatile uncorrectable counts, and there is none where the sum is past what
// a uint64 holds; a block with two such counts, a and b, is added last.
func FuzzParseSMIHealth(f *testing.F) {
	addFixtures(f, []string{"nvidia-smi-q-faults.txt", "nvidia-smi-q-healthy.txt"}, uint64(0), uint64(0))
	f.Add("", uint64(1)<<63, uint64(1)<<63)
	f.Add("", uint64(math.MaxUint64), uint64(0))
	f.Fuzz(func(t *testing.T, out string, a, b uint64) {
		out += "\nGPU 00000000:3B:00.0\n    ECC Errors\n        Volatile\n" +
			"            SRAM Uncorrectable            : " + strconv.FormatUint(a, 10) + "\n" +
			"            DRAM Uncorrectable            : " + strconv.FormatUint(b, 10) + "\n"
		blocks := 0
		for _, line := range strings.Split(out, "\n") {
			if smiGPUHeaderRe.MatchString(strings.TrimRight(line, " \t\r")) {
				blocks++
			}
		}
		candidates := parseSMIHealth(out)
		if len(candidates) > 2*blocks {
			t.Fatalf("%d candidates from %d GPU blocks", len(candidates), blocks)
		}
		for _, c := range candidates {
			if c.index < 0 || c.index >= blocks || c.xid != 0 || c.fault == nil || c.level ||
				c.fault.Vendor != faultVendorNVIDIA || c.fault.Source != faultSourceSMI {
				t.Fatalf("candidate %+v from %q", c, out)
			}
			switch c.fault.Code {
			case codeECCDBE:
				if c.key != "smi-ecc-"+strconv.Itoa(c.index) || c.fault.Attributes["volatile_uncorrectable_ecc"] != strconv.FormatUint(c.value, 10) {
					t.Fatalf("ECC candidate %+v from %q", c, out)
				}
			case codeRowRemapFailure:
				if c.key != "smi-remap-"+strconv.Itoa(c.index) || c.value > 1 {
					t.Fatalf("row-remap candidate %+v from %q", c, out)
				}
			default:
				t.Fatalf("candidate code %q from %q", c.fault.Code, out)
			}
			if c.uuid != "" && !strings.HasPrefix(c.uuid, "GPU-") && !strings.HasPrefix(c.uuid, "MIG-") {
				t.Fatalf("GPU UUID %q from %q", c.uuid, out)
			}
			data, err := json.Marshal(types.AgentEvent{GPUIndex: c.index, GPUUUID: c.uuid})
			if err != nil {
				t.Fatal(err)
			}
			var wire types.AgentEvent
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.GPUUUID != c.uuid {
				t.Fatalf("the JSON wire carries GPU UUID %q as %q", c.uuid, wire.GPUUUID)
			}
		}
		var ecc []candidate
		for _, c := range candidates {
			if c.index == blocks-1 && c.fault.Code == codeECCDBE {
				ecc = append(ecc, c)
			}
		}
		switch {
		case a > math.MaxUint64-b:
			if len(ecc) != 0 {
				t.Fatalf("ECC candidates %+v from counts %d and %d, whose sum is past a uint64", ecc, a, b)
			}
		case len(ecc) != 1 || ecc[0].value != a+b:
			t.Fatalf("ECC candidates %+v from counts %d and %d", ecc, a, b)
		}
	})
}
