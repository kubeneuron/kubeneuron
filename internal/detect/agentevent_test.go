// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// eventAttributes returns n attributes with names of keyLen bytes and values
// of valueLen bytes.
func eventAttributes(n, keyLen, valueLen int) map[string]string {
	attrs := make(map[string]string, n)
	for i := range n {
		attrs[fmt.Sprintf("%0*d", keyLen, i)] = strings.Repeat("v", valueLen)
	}
	return attrs
}

func TestBoundAgentEventKeepsAnEventWithinItsBounds(t *testing.T) {
	at := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for name, ev := range map[string]types.AgentEvent{
		"every field at its bound": {
			EventID: strings.Repeat("e", maxEventID), Node: "node-a", GPUIndex: 2,
			GPUUUID: strings.Repeat("u", maxEventDevice), PCIAddr: strings.Repeat("p", maxEventDevice),
			Raw: strings.Repeat("r", maxEventRaw),
			Fault: &types.FaultSignal{
				Vendor: "amd", Source: strings.Repeat("s", maxEventToken), Code: strings.Repeat("c", maxEventToken),
				Attributes: eventAttributes(maxEventAttributes, maxEventAttributeKey, maxEventAttribute),
			},
			Timestamp: at,
		},
		"an XID event": {
			EventID: "0123456789abcdef0123456789abcdef", Node: "node-a", GPUUUID: "GPU-1", PCIAddr: "0000:3b:00.0", XID: 79,
			Raw: "NVRM: Xid (PCI:0000:3b:00): 79, pid=1, GPU has fallen off the bus.", Timestamp: at,
		},
		"a fault without attributes": {
			Node: "node-a", GPUIndex: -1, Fault: &types.FaultSignal{Vendor: "aws", Source: "neuron-sysfs", Code: "hbm-ecc-uncorrectable"}, Timestamp: at,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := BoundAgentEvent(ev); !reflect.DeepEqual(got, ev) {
				t.Fatalf("BoundAgentEvent changed an event within its bounds:\n got %+v\nwant %+v", got, ev)
			}
		})
	}
}

func TestBoundAgentEventCutsWhatIsOverItsBound(t *testing.T) {
	attrs := eventAttributes(maxEventAttributes+8, 3, maxEventAttribute+1)
	attrs[strings.Repeat("z", maxEventAttributeKey+1)] = "long name"
	longID := strings.Repeat("e", maxEventID+1)
	ev := types.AgentEvent{
		EventID: longID, Node: "node-a", GPUIndex: 3, GPUUUID: "GPU-1", PCIAddr: "0000:3b:00.0",
		// A two-byte rune lies across the bound, so the cut moves back to
		// the rune's start.
		Raw:       "x" + strings.Repeat("é", maxEventRaw),
		Fault:     &types.FaultSignal{Vendor: "amd", Source: strings.Repeat("s", maxEventToken+1), Code: strings.Repeat("c", maxEventToken+1), Attributes: attrs},
		Timestamp: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC),
	}
	got := BoundAgentEvent(ev)

	sum := sha256.Sum256([]byte(longID))
	if want := "sha256:" + hex.EncodeToString(sum[:]); got.EventID != want {
		t.Errorf("EventID = %q, want %q", got.EventID, want)
	}
	if other := BoundAgentEvent(types.AgentEvent{EventID: longID + "2"}); other.EventID == got.EventID {
		t.Errorf("two long event IDs got one digest %q", got.EventID)
	}
	for field, pair := range map[string][2]string{
		"Raw":    {got.Raw, "x" + strings.Repeat("é", (maxEventRaw-2)/2) + "…"},
		"Source": {got.Fault.Source, strings.Repeat("s", maxEventToken) + "…"},
		"Code":   {got.Fault.Code, strings.Repeat("c", maxEventToken) + "…"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q (%d bytes), want %q (%d bytes)", field, pair[0], len(pair[0]), pair[1], len(pair[1]))
		}
	}
	if !utf8.ValidString(got.Raw) {
		t.Errorf("Raw is not valid UTF-8 after the cut: %q", got.Raw)
	}
	if got.Node != ev.Node || got.GPUIndex != ev.GPUIndex || got.GPUUUID != ev.GPUUUID || got.PCIAddr != ev.PCIAddr ||
		got.XID != ev.XID || !got.Timestamp.Equal(ev.Timestamp) || got.Fault.Vendor != ev.Fault.Vendor {
		t.Errorf("BoundAgentEvent changed a field within its bound or without one: %+v", got)
	}

	// The first maxEventAttributes names in order are kept; the other eight
	// and the long name are counted.
	want := map[string]string{AttributesDropped: "9"}
	for i := range maxEventAttributes {
		want[fmt.Sprintf("%03d", i)] = strings.Repeat("v", maxEventAttribute) + "…"
	}
	if !reflect.DeepEqual(got.Fault.Attributes, want) {
		t.Errorf("attributes = %v\nwant %v", got.Fault.Attributes, want)
	}
	if len(ev.Fault.Attributes) != maxEventAttributes+9 || ev.Fault.Source != strings.Repeat("s", maxEventToken+1) {
		t.Errorf("BoundAgentEvent changed the event it was given: %+v", ev.Fault)
	}
}

func TestBoundAgentEventLeavesOutADeviceIdentifierOverItsBound(t *testing.T) {
	long := strings.Repeat("u", maxEventDevice+1)
	for name, tc := range map[string]struct {
		ev        types.AgentEvent
		uuid, pci string
		attrs     map[string]string
	}{
		"the GPU UUID of a fault event": {
			ev:    types.AgentEvent{GPUIndex: 1, GPUUUID: long, PCIAddr: "0000:3b:00.0", Fault: &types.FaultSignal{Vendor: "amd", Code: "ras-umc", Attributes: map[string]string{"ras_block": "umc"}}},
			pci:   "0000:3b:00.0",
			attrs: map[string]string{"ras_block": "umc", IdentifiersDropped: "gpu_uuid"},
		},
		"both identifiers of a fault event without attributes": {
			ev:    types.AgentEvent{GPUIndex: 1, GPUUUID: long, PCIAddr: long, Fault: &types.FaultSignal{Vendor: "amd", Code: "ras-umc"}},
			attrs: map[string]string{IdentifiersDropped: "gpu_uuid,pci_addr"},
		},
		// An XID event has no attributes to mark it in, and does not become
		// a fault event to get them.
		"the bus address of an XID event": {
			ev:   types.AgentEvent{GPUIndex: 1, GPUUUID: "GPU-1", PCIAddr: long, XID: 79},
			uuid: "GPU-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := BoundAgentEvent(tc.ev)
			if got.GPUUUID != tc.uuid || got.PCIAddr != tc.pci || got.GPUIndex != tc.ev.GPUIndex {
				t.Fatalf("identifiers = %q, %q, index %d; want %q, %q, index %d", got.GPUUUID, got.PCIAddr, got.GPUIndex, tc.uuid, tc.pci, tc.ev.GPUIndex)
			}
			if (got.Fault == nil) != (tc.ev.Fault == nil) {
				t.Fatalf("fault = %+v, sent %+v", got.Fault, tc.ev.Fault)
			}
			var attrs map[string]string
			if got.Fault != nil {
				attrs = got.Fault.Attributes
			}
			if !reflect.DeepEqual(attrs, tc.attrs) {
				t.Fatalf("attributes = %v, want %v", attrs, tc.attrs)
			}
		})
	}
}

func TestBoundAgentEventLeavesOutTheAttributesNamedLikeItsMarks(t *testing.T) {
	// The agent's attributes of these names are left out and counted even
	// when nothing else is, so a mark in the audit trail is the controller's.
	got := BoundAgentEvent(types.AgentEvent{GPUUUID: "GPU-1", Fault: &types.FaultSignal{Vendor: "amd", Code: "ras-umc", Attributes: map[string]string{
		AttributesDropped: "3", IdentifiersDropped: "gpu_uuid", "ras_block": "umc",
	}}})
	if want := map[string]string{"ras_block": "umc", AttributesDropped: "2"}; got.GPUUUID != "GPU-1" || !reflect.DeepEqual(got.Fault.Attributes, want) {
		t.Fatalf("GPU UUID %q, attributes = %v, want GPU-1 and %v", got.GPUUUID, got.Fault.Attributes, want)
	}

	// Nor do they take the place of an attribute that is kept.
	attrs := eventAttributes(maxEventAttributes, 3, 1)
	attrs[AttributesDropped] = "sent by the agent"
	got = BoundAgentEvent(types.AgentEvent{Fault: &types.FaultSignal{Attributes: attrs}})
	if len(got.Fault.Attributes) != maxEventAttributes+1 || got.Fault.Attributes[AttributesDropped] != "1" || got.Fault.Attributes["031"] != "v" {
		t.Fatalf("attributes = %v", got.Fault.Attributes)
	}
}

// FuzzBoundAgentEvent checks the bounds for any text: a field within its
// bound is kept, a longer one is cut to a prefix of at most the bound on a
// rune boundary and marked, or for a device identifier left out and named,
// and the attributes kept and counted add up to the attributes sent.
func FuzzBoundAgentEvent(f *testing.F) {
	f.Add("ev-1", "GPU-1", "NVRM: Xid 79", "volatile_dbe", "1", uint8(1))
	f.Add(strings.Repeat("e", maxEventID+1), strings.Repeat("é", maxEventToken), strings.Repeat("ü", maxEventRaw), strings.Repeat("k", maxEventAttributeKey+1), strings.Repeat("✓", maxEventAttribute), uint8(maxEventAttributes+2))
	f.Add("ev-2", "GPU-1", "", AttributesDropped, "1", uint8(0))
	f.Add("ev-3", strings.Repeat("u", maxEventDevice+1), "", IdentifiersDropped, "pci_addr", uint8(0))
	f.Fuzz(func(t *testing.T, id, token, raw, key, value string, n uint8) {
		attrs := map[string]string{key: value}
		for i := range int(n) {
			attrs[key+strconv.Itoa(i)] = value
		}
		ev := types.AgentEvent{
			EventID: id, Node: "node-a", GPUUUID: token, PCIAddr: token, Raw: raw,
			Fault: &types.FaultSignal{Vendor: "amd", Source: token, Code: token, Attributes: attrs},
		}
		got := BoundAgentEvent(ev)

		if len(id) <= maxEventID && got.EventID != id ||
			len(id) > maxEventID && (len(got.EventID) != len("sha256:")+2*sha256.Size || !strings.HasPrefix(got.EventID, "sha256:")) {
			t.Fatalf("EventID %q (%d bytes) became %q", id, len(id), got.EventID)
		}
		requireBounded(t, "Raw", raw, got.Raw, maxEventRaw)
		requireBounded(t, "Source", token, got.Fault.Source, maxEventToken)
		requireBounded(t, "Code", token, got.Fault.Code, maxEventToken)
		named, marked := got.Fault.Attributes[IdentifiersDropped]
		if len(token) <= maxEventDevice && (got.GPUUUID != token || got.PCIAddr != token || marked) ||
			len(token) > maxEventDevice && (got.GPUUUID != "" || got.PCIAddr != "" || named != "gpu_uuid,pci_addr") {
			t.Fatalf("identifiers of %d bytes became %q and %q, %s = %q", len(token), got.GPUUUID, got.PCIAddr, IdentifiersDropped, named)
		}

		// Every attribute with a name within its bound that is not a mark's
		// is kept, up to maxEventAttributes of them; the others are counted.
		eligible := 0
		for k := range attrs {
			if len(k) <= maxEventAttributeKey && k != IdentifiersDropped && k != AttributesDropped {
				eligible++
			}
		}
		kept := 0
		for k, v := range got.Fault.Attributes {
			if k == IdentifiersDropped || k == AttributesDropped {
				continue
			}
			sent, ok := attrs[k]
			if !ok || len(k) > maxEventAttributeKey {
				t.Fatalf("attribute %q kept, sent %v", k, ok)
			}
			requireBounded(t, "attribute "+k, sent, v, maxEventAttribute)
			kept++
		}
		count, counted := got.Fault.Attributes[AttributesDropped]
		if kept != min(eligible, maxEventAttributes) || counted != (kept < len(attrs)) || counted && count != strconv.Itoa(len(attrs)-kept) {
			t.Fatalf("%d attributes sent, %d of them eligible, %d kept, %s = %q", len(attrs), eligible, kept, AttributesDropped, count)
		}
	})
}

// requireBounded checks that got is sent when sent is within limit, and
// otherwise a prefix of sent that ends on a rune boundary, marked with "…".
// For UTF-8 text, which is all that JSON decodes to, the prefix is also
// valid and less than a rune short of limit.
func requireBounded(t *testing.T, field, sent, got string, limit int) {
	t.Helper()
	if len(sent) <= limit {
		if got != sent {
			t.Fatalf("%s within its bound changed: %q became %q", field, sent, got)
		}
		return
	}
	cut, marked := strings.CutSuffix(got, "…")
	if !marked || len(cut) > limit || !strings.HasPrefix(sent, cut) || !utf8.RuneStart(sent[len(cut)]) ||
		utf8.ValidString(sent) && (len(cut) <= limit-utf8.UTFMax || !utf8.ValidString(got)) {
		t.Fatalf("%s of %d bytes cut to %q (%d bytes), bound %d", field, len(sent), got, len(got), limit)
	}
}
