// SPDX-License-Identifier: Apache-2.0

package diagredact

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Made-up serial numbers and UUIDs, never a real device's.
const (
	serialA = "GPU-SERIAL-KNTEST-0001"
	serialB = "1650000000042"
	uuid    = "GPU-00000000-1111-2222-3333-444444444444"
)

// dcgm4 is the layout of `dcgmi diag -j` from DCGM 4.5, with our own text.
const dcgm4 = `{"DCGM Diagnostic":{"test_categories":[{"category":"Example","tests":[{"name":"software","results":[{"entity_group":"GPU","entity_group_id":1,"entity_id":0,"status":"Fail","warnings":[{"error_id":29,"warning":"an example warning for ` + serialA + `"}]}],"test_summary":{"status":"Fail"}}]}]},` +
	`"entity_groups":[{"entity_group":"GPU","entity_group_id":1,"entities":[{"entity_id":0,"serial_num":"` + serialA + `","device_id":"` + uuid + `"},{"entity_id":1,"serial_num":` + serialB + `}]}],"metadata":{"version":"4.5.2"}}`

// dcgm3 puts the serials in an object keyed by GPU index.
const dcgm3 = "{\n  \"DCGM GPU Diagnostic\": {\"test_categories\": []},\n  \"GPU Device Serials\": {\n    \"0\": \"" + serialA + "\",\n    \"1\": \"" + serialB + "\"\n  }\n}\n"

func mustNotHold(t *testing.T, got string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(got, v) {
			t.Fatalf("output still holds %q:\n%s", v, got)
		}
	}
}

func TestBytesRemovesSerialsFromDCGM4JSON(t *testing.T) {
	got := String("Warning: an example line on standard error\n" + dcgm4 + "\n")
	mustNotHold(t, got, serialA, serialB)
	if !strings.Contains(got, uuid) {
		t.Fatalf("the UUID is not a serial and stays:\n%s", got)
	}
	if !strings.HasPrefix(got, "Warning: an example line on standard error\n") {
		t.Fatalf("the text before the JSON changed:\n%s", got)
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(got[jsonStart([]byte(got)):]), &root); err != nil {
		t.Fatalf("the redacted JSON does not parse: %v\n%s", err, got)
	}
	if want := `"serial_num":"` + Removed + `"`; strings.Count(got, want) != 2 {
		t.Fatalf("want two %s:\n%s", want, got)
	}
	// Everything else is byte for byte the same.
	if want := strings.ReplaceAll(strings.ReplaceAll(dcgm4, `"`+serialA+`"`, `"`+Removed+`"`), serialA, Removed); !strings.Contains(got, strings.Replace(want, serialB, `"`+Removed+`"`, 1)) {
		t.Fatalf("more than the serials changed:\n%s", got)
	}
}

func TestBytesRemovesSerialsFromDCGM3JSON(t *testing.T) {
	got := String(dcgm3)
	mustNotHold(t, got, serialA, serialB)
	var root map[string]map[string]any
	if err := json.Unmarshal([]byte(got), &root); err != nil {
		t.Fatalf("the redacted JSON does not parse: %v\n%s", err, got)
	}
	if root["GPU Device Serials"]["0"] != Removed || root["GPU Device Serials"]["1"] != Removed {
		t.Fatalf("serials = %v", root["GPU Device Serials"])
	}
}

func TestBytesFallbackForJSONThatDoesNotParse(t *testing.T) {
	for name, out := range map[string]string{
		"cut short":  dcgm4[:len(dcgm4)-40],
		"dcgm3 cut":  dcgm3[:len(dcgm3)-6],
		"not at bol": "prefix " + dcgm4,
		"too large":  dcgm4 + strings.Repeat(" ", MaxJSONBytes),
	} {
		t.Run(name, func(t *testing.T) {
			mustNotHold(t, String(out), serialA, serialB)
		})
	}
}

func TestBytesTextRules(t *testing.T) {
	for name, out := range map[string]string{
		"colon":       "GPU 0 Serial Number : " + serialA + "\n",
		"equals":      "serial=" + serialA,
		"table":       "| GPU Device Serials        | " + serialA + " , " + serialB + " |\n",
		"table cells": "| Serial | " + serialA + " | " + serialB + " |",
		"swept":       "serial: " + serialA + "\nthe test on " + serialA + " failed\n",
	} {
		t.Run(name, func(t *testing.T) {
			got := String(out)
			mustNotHold(t, got, serialA, serialB)
			if !strings.Contains(got, Removed) {
				t.Fatalf("nothing marked removed: %q", got)
			}
		})
	}
}

// A short value is removed where it stands but not swept through the rest of
// the output.
func TestBytesShortValueIsNotSwept(t *testing.T) {
	out := `{"DCGM Diagnostic":{"test_categories":[]},"entity_groups":[{"entities":[{"entity_id":0,"serial_num":"0"},{"entity_id":1,"serial_num":"N/A"}]}],"metadata":{"version":"4.5.2"}}`
	got := String(out)
	if strings.Count(got, `"serial_num":"`+Removed+`"`) != 2 {
		t.Fatalf("serials not removed:\n%s", got)
	}
	for _, kept := range []string{`"entity_id":0`, `"entity_id":1`, `"version":"4.5.2"`} {
		if !strings.Contains(got, kept) {
			t.Fatalf("%s was cut by a short value:\n%s", kept, got)
		}
	}
}

func TestBytesLeavesOutputWithoutSerialsAlone(t *testing.T) {
	for _, out := range []string{"", "exit status 1", `{"DCGM Diagnostic":{"test_categories":[]}}`, "{not json\nserial-free text\n"} {
		if got := String(out); got != out {
			t.Fatalf("String(%q) = %q", out, got)
		}
	}
}

// The agent removes the serials and the controller does it again; the second
// pass changes nothing.
func TestBytesTwiceIsOnce(t *testing.T) {
	for _, out := range []string{dcgm4, dcgm3, dcgm4[:len(dcgm4)-40], "serial: " + serialA + "\nthe test on " + serialA + " failed\n", "| Serial | " + serialA + " |"} {
		once := String(out)
		if twice := String(once); twice != once {
			t.Fatalf("second pass changed\n%s\nto\n%s", once, twice)
		}
	}
}

func FuzzBytes(f *testing.F) {
	f.Add(dcgm4)
	f.Add(dcgm3)
	f.Add("| Serial | " + serialA + " |")
	f.Fuzz(func(t *testing.T, out string) {
		got := String(out)
		if got == Withheld || !strings.HasPrefix(out, "{") || !json.Valid([]byte(out)) {
			return
		}
		// JSON that parses stays JSON, and a serial in it is gone.
		if !json.Valid([]byte(got)) {
			t.Fatalf("String(%q) = %q, not JSON", out, got)
		}
		// The controller's second pass over the agent's output changes
		// nothing.
		if again := String(got); again != got {
			t.Fatalf("String(%q) = %q, and again %q", out, got, again)
		}
		if strings.Contains(out, `"serial_num":"`+serialA+`"`) {
			mustNotHold(t, got, serialA)
		}
	})
}

// KeyedOnly removes the value on a line that names a serial and nothing
// else; Sweep also removes that value where it appears bare.
func TestKeyedOnlyDoesNotSweep(t *testing.T) {
	in := "Serial console: enabled\nPersistence mode: enabled\nSerial Number : KNTEST-SERIAL-0099\nboard KNTEST-SERIAL-0099 checked\n"
	want := "Serial console: " + Removed + "\nPersistence mode: enabled\nSerial Number : " + Removed + "\nboard KNTEST-SERIAL-0099 checked\n"
	if got := KeyedOnly.String(in); got != want {
		t.Fatalf("KeyedOnly.String = %q, want %q", got, want)
	}
	if got := Sweep.String(in); strings.Contains(got, "enabled") || strings.Contains(got, "KNTEST") {
		t.Fatalf("Sweep.String = %q", got)
	}
	if got := String(in); got != Sweep.String(in) {
		t.Fatalf("String differs from Sweep.String: %q", got)
	}
}

// The operator's own scripts are KeyedOnly; every other action is swept.
func TestModeFor(t *testing.T) {
	keyed := map[types.ActionType]bool{types.ActionRunScript: true, types.ActionDriverReload: true, types.ActionDriverReinstall: true}
	all := []types.ActionType{
		types.ActionGPUReset, types.ActionIdleCheck, types.ActionWaitIdle, types.ActionRunDiag,
		types.ActionCollectBundle, types.ActionReboot, types.ActionDriverReload, types.ActionDriverReinstall,
		types.ActionRunScript, types.ActionQuiesceAcceleratorHost, types.ActionRestoreAcceleratorHost, types.ActionPowerCycle,
	}
	for _, a := range all {
		if want := map[bool]Mode{true: KeyedOnly, false: Sweep}[keyed[a]]; ModeFor(a) != want {
			t.Fatalf("ModeFor(%s) = %v, want %v", a, ModeFor(a), want)
		}
	}
}
