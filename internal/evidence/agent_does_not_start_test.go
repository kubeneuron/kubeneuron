// SPDX-License-Identifier: Apache-2.0

package evidence

import (
	"reflect"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The fault location of an agent-down incident whose agent does not start
// says why, and stays unknown: neither refusal places a fault on the device,
// so an automatic policy still replaces no node for it.
func TestAgentDoesNotStartSaysWhyAndLocatesNothing(t *testing.T) {
	alone := Locate("a1", types.ClassAgentDown, "n1", t0, nil, types.SoftwareEvidence{})
	for refusal, rule := range map[string]string{
		"SMIMissing":        "the agent does not start: it could not find nvidia-smi in the host tooling set in spec.agent.hostTooling; that says nothing about the device",
		"DriverUnavailable": "the agent does not start: it found nvidia-smi but could not read the NVIDIA GPUs with it; that does not tell a driver fault from a device fault",
	} {
		want := types.LocationEvidence{Location: types.LocationUnknown, Rule: rule}
		if got := AgentDoesNotStart(alone, types.ClassAgentDown, refusal); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", refusal, got, want)
		}
	}

	// Any other value, class or location keeps what was located: a group
	// keeps the rule all its members share.
	shared := Locate("a1", types.ClassAgentDown, "n1", t0, []Peer{{ID: "a2", Node: "n2", Class: types.ClassAgentDown, OpenedAt: t0}}, types.SoftwareEvidence{})
	if shared.Location != types.LocationShared {
		t.Fatalf("shared: %+v", shared)
	}
	unread := types.LocationEvidence{Location: types.LocationUnknown, Rule: "the other open incidents could not be read"}
	exporter := Locate("e1", types.ClassExporterDown, "n1", t0, nil, types.SoftwareEvidence{})
	for _, tc := range []struct {
		name    string
		loc     types.LocationEvidence
		class   types.ProblemClass
		refusal string
	}{
		{"no refusal", alone, types.ClassAgentDown, ""},
		{"unknown refusal", alone, types.ClassAgentDown, "Unknown"},
		{"shared", shared, types.ClassAgentDown, "SMIMissing"},
		{"other incidents unread", unread, types.ClassAgentDown, "DriverUnavailable"},
		{"exporter-down", exporter, types.ClassExporterDown, "SMIMissing"},
	} {
		if got := AgentDoesNotStart(tc.loc, tc.class, tc.refusal); !reflect.DeepEqual(got, tc.loc) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.loc)
		}
	}
}
