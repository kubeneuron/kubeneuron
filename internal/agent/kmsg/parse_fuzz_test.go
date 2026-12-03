// SPDX-License-Identifier: Apache-2.0

package kmsg

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// amdgpuAddress is the PCI address an amdgpu line names its device by.
var amdgpuAddress = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-9a-f]$`)

// A kernel log line is any text a driver prints. What the parser takes from
// it is one fault with exactly one identity, an XID or an amdgpu fault
// envelope, the address the line names and the message as evidence; a line
// it refuses yields nothing. The record prefix gives the sequence number and
// the timestamp that it states.
func FuzzParseKernelLine(f *testing.F) {
	for _, line := range []string{
		"6,1000,100;NVRM: Xid (PCI:0000:3b:00): 79, pid=1234, GPU has fallen off the bus.\n",
		"6,1002,102;NVRM: Xid (0000:af:00): 48, pid='<unknown>', name=<unknown>, Ch 00000008\n",
		"6,1000,100;NVRM: Xid (PCI:0000:3b:00): 7",
		`3,2201,4053054882,-;amdgpu 0000:c3:00.0: amdgpu: ring gfx_0.0.0 timeout, signaled seq=1148, emitted seq=1150`,
		`amdgpu 0000:c6:00.0: amdgpu: ring comp_1.0.1 timeout, but soft recovered`,
		`3,2212,4053155111,-;amdgpu 0000:c3:00.0: amdgpu: no uncorrectable hardware errors detected in umc block`,
		`3,2210,4053154882,-;amdgpu 0000:c3:00.0: amdgpu: 2 uncorrectable hardware errors detected in umc block`,
		`amdgpu 0000:c3:00.0: amdgpu: RAS event (block: gfx): uncorrectable error detected`,
		`amdgpu 0000:c3:00.0: amdgpu: bad page 0x00012340 reserved successfully`,
		`amdgpu 0000:c3:00.0: amdgpu: failed to reserve bad page 0x00012340`,
		`2,2299,4055554882,-;amdgpu 0000:c3:00.0: amdgpu: PCI error: detected callback, state(1)!!`,
		`amdgpu: ring gfx_0.0.0 timeout, signaled seq=1148, emitted seq=1150`,
		`6,1200,4050000000,-;amdgpu 0000:c3:00.0: amdgpu: Fetched VBIOS from VFCT`,
	} {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line string) {
		msg := line
		if i := strings.IndexByte(line, ';'); i >= 0 {
			msg = line[i+1:]
		}
		ev, ok, refusal := parseLine(line)
		if !ok {
			if ev.XID != 0 || ev.Fault != nil || ev.PCIAddr != "" || ev.Raw != "" {
				t.Fatalf("no fault from %q, but an event %+v", line, ev)
			}
		} else {
			switch {
			case refusal != "":
				t.Fatalf("a fault and the refusal %q from %q", refusal, line)
			case (ev.XID != 0) == (ev.Fault != nil):
				t.Fatalf("XID %d and fault %+v from %q: a fault has exactly one identity", ev.XID, ev.Fault, line)
			case ev.XID < 0:
				t.Fatalf("XID %d from %q", ev.XID, line)
			case ev.PCIAddr == "" || !strings.Contains(strings.ToLower(msg), ev.PCIAddr):
				t.Fatalf("address %q from %q", ev.PCIAddr, line)
			case ev.Raw != strings.TrimSpace(msg):
				t.Fatalf("evidence %q from %q", ev.Raw, line)
			}
			if ev.Fault != nil {
				switch ev.Fault.Code {
				case codeAMDRingTimeout, codeAMDECCUncorr, codeAMDPageRetire, codeAMDPCIeError:
				default:
					t.Fatalf("fault code %q from %q", ev.Fault.Code, line)
				}
				if ev.Fault.Vendor != faultVendorAMD || ev.Fault.Source != faultSourceKmsg || !amdgpuAddress.MatchString(ev.PCIAddr) {
					t.Fatalf("fault %+v at %q from %q", ev.Fault, ev.PCIAddr, line)
				}
			}
			data, err := json.Marshal(types.AgentEvent{PCIAddr: ev.PCIAddr, XID: ev.XID, Fault: ev.Fault, Raw: ev.Raw})
			if err != nil {
				t.Fatal(err)
			}
			var wire types.AgentEvent
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.PCIAddr != ev.PCIAddr || wire.XID != ev.XID || (wire.Fault == nil) != (ev.Fault == nil) ||
				ev.Fault != nil && (wire.Fault.Code != ev.Fault.Code || wire.Fault.Vendor != ev.Fault.Vendor) {
				t.Fatalf("the JSON wire carries %+v as %+v", ev, wire)
			}
		}

		prefix, _, hasPrefix := strings.Cut(line, ";")
		fields := strings.Split(prefix, ",")
		if seq, ok := parseSeq(line); ok {
			if want, err := strconv.ParseUint(strings.TrimSpace(fields[1]), 10, 64); !hasPrefix || err != nil || seq != want {
				t.Fatalf("sequence %d from %q", seq, line)
			}
		}
		if at, ok := parseTimestamp(line); ok {
			usec, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 64)
			if !hasPrefix || err != nil || at < 0 || at%time.Microsecond != 0 || uint64(at/time.Microsecond) != usec {
				t.Fatalf("timestamp %v from %q", at, line)
			}
		}
	})
}

// /proc/uptime starts with the seconds since boot. What the parser takes from
// it is that time, not negative; a value it cannot hold as a duration is no
// uptime.
func FuzzParseUptime(f *testing.F) {
	f.Add("12345.67 23456.78\n")
	f.Add("0.00 0.00\n")
	f.Add("")
	f.Fuzz(func(t *testing.T, s string) {
		up, ok := parseUptime(s)
		if !ok {
			if up != 0 {
				t.Fatalf("no uptime from %q, but %v", s, up)
			}
			return
		}
		secs, err := strconv.ParseFloat(strings.Fields(s)[0], 64)
		if err != nil || up < 0 || math.IsNaN(secs) || secs > float64(math.MaxInt64)/float64(time.Second) ||
			math.Abs(up.Seconds()-secs) > 1e-6*math.Max(1, secs) {
			t.Fatalf("uptime %v from %q", up, s)
		}
	})
}
