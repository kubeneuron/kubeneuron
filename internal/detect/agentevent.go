// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The text of an agent event is kept in the event archive and copied into the
// incident it opens: the raw line, fault source, code and attributes become
// the evidence in the incident's audit trail, and the device UUID and bus
// address the incident's target, which notifications carry. The body limit of
// the event route alone lets one event carry a megabyte of it, so the
// controller bounds every text field when it takes the event, as it bounds an
// alert's annotations. A field over its bound is cut or left out, never
// refused, so the agents of every release keep reporting.
const (
	// maxEventRaw bounds the raw line. It is the size of one kernel log
	// record, so every line the shipped sources read is kept whole.
	maxEventRaw = 1024
	// maxEventToken bounds the fault source and code: short names in every
	// shipped source.
	maxEventToken = 128
	// maxEventDevice bounds the device UUID and the bus address. A longer
	// one is left out rather than cut, since a cut one could name another
	// device; the event is then taken as one that did not carry it.
	maxEventDevice = 128
	// maxEventAttribute bounds one attribute value, as maxAlertEvidence
	// bounds one annotation of an alert.
	maxEventAttribute = 512
	// maxEventAttributeKey bounds an attribute name. A longer name is left
	// out rather than cut, so two names are never cut into one.
	maxEventAttributeKey = 64
	// maxEventAttributes bounds the number of attributes of one event.
	maxEventAttributes = 32
	// maxEventID bounds the event ID. A longer ID is replaced by its digest
	// rather than cut, so a resent event is still taken for a duplicate and
	// two events are never taken for one.
	maxEventID = 128
)

// The attributes in which BoundAgentEvent marks what it left out of a fault
// event: IdentifiersDropped names the device identifiers, as their wire names
// separated by commas, and AttributesDropped counts the attributes. Both
// names are the controller's: an attribute of either name that the agent
// sent is left out and counted.
const (
	IdentifiersDropped = "identifiers_dropped"
	AttributesDropped  = "attributes_dropped"
)

// BoundAgentEvent returns ev with every text field within its bound. A field
// within its bound is kept as sent; a longer one is cut on a rune boundary
// and ends with "…", except a device identifier, which is left out.
// Attributes are kept in name order up to maxEventAttributes; those left out,
// and those with a name over its bound, are counted. An XID event has no
// attributes, so what is left out of it is not marked.
func BoundAgentEvent(ev types.AgentEvent) types.AgentEvent {
	if len(ev.EventID) > maxEventID {
		sum := sha256.Sum256([]byte(ev.EventID))
		ev.EventID = "sha256:" + hex.EncodeToString(sum[:])
	}
	var identifiers []string
	if len(ev.GPUUUID) > maxEventDevice {
		ev.GPUUUID = ""
		identifiers = append(identifiers, "gpu_uuid")
	}
	if len(ev.PCIAddr) > maxEventDevice {
		ev.PCIAddr = ""
		identifiers = append(identifiers, "pci_addr")
	}
	ev.Raw = clip(ev.Raw, maxEventRaw)
	if ev.Fault != nil {
		fault := *ev.Fault
		fault.Source = clip(fault.Source, maxEventToken)
		fault.Code = clip(fault.Code, maxEventToken)
		fault.Attributes = boundAttributes(fault.Attributes, identifiers)
		ev.Fault = &fault
	}
	return ev
}

func boundAttributes(attrs map[string]string, identifiers []string) map[string]string {
	if attrs == nil && identifiers == nil {
		return nil
	}
	out := make(map[string]string, min(len(attrs), maxEventAttributes)+2)
	dropped := 0
	for _, k := range slices.Sorted(maps.Keys(attrs)) {
		if len(k) > maxEventAttributeKey || k == IdentifiersDropped || k == AttributesDropped || len(out) == maxEventAttributes {
			dropped++
			continue
		}
		out[k] = clip(attrs[k], maxEventAttribute)
	}
	if identifiers != nil {
		out[IdentifiersDropped] = strings.Join(identifiers, ",")
	}
	if dropped > 0 {
		out[AttributesDropped] = strconv.Itoa(dropped)
	}
	return out
}
