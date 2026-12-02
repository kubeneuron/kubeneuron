// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"os"
	"reflect"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"
)

// fuzzInputLimit bounds a fuzzed document: a configuration is a few
// kilobytes, and the YAML decoder's own limits are not what these targets
// check.
const fuzzInputLimit = 64 << 10

// assertPrintable fails when an error text carries a character that a
// terminal or a log reader acts on. A line break is allowed: the YAML
// decoder lists its errors one per line.
func assertPrintable(t *testing.T, err error) {
	t.Helper()
	for _, r := range err.Error() {
		if r == unicode.ReplacementChar || !unicode.IsPrint(r) && r != ' ' && r != '\n' {
			t.Fatalf("error text carries %U: %q", r, err.Error())
		}
	}
}

// loadConfigBytes is Load without the file.
func loadConfigBytes(data []byte) (*Config, error, bool) {
	c := Config{Safety: Safety{DryRun: true}}
	if err := decodeStrict(data, &c); err != nil {
		return nil, err, false
	}
	if err := c.Validate(); err != nil {
		return nil, err, true
	}
	return &c, nil, true
}

// FuzzConfigYAML: a controller configuration either fails to load, with a
// printable error where the validation refuses it, or loads into one with no
// negative duration and a confined blast radius when it is live; written out
// and read back it is the same configuration.
func FuzzConfigYAML(f *testing.F) {
	if data, err := os.ReadFile("../../configs/policies.yaml"); err == nil {
		f.Add(data)
	} else {
		f.Fatal(err)
	}
	for _, s := range []string{
		"",
		minimalPolicy,
		"safety: {dry_run: false}\n" + minimalPolicy,
		"safety: {dry_run: false, destructive_execution_node_selector: {}}\n" + minimalPolicy,
		"safety: {dry_run: false, destructive_execution_all_nodes: true}\n" + minimalPolicy,
		"safety: {flap: {count: -1, window: -1h}, verify_quiet_window: -1s}\n" + minimalPolicy,
		"approvals: {ttl: -1h}\n" + minimalPolicy,
		"safety: {taint_degraded_nodes: {effect: NoExecute}}\n" + minimalPolicy,
		"safety: {checkpoint_coordination: {enabled: true, namespaces: [ml], max_wait: 1000h}}\n" + minimalPolicy,
		"agent_journal: {node_overrides: [{dir: none, node_selector: {}}]}\n" + minimalPolicy,
		"policies: [{match: {class: \"a\\e[31m\"}}]\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		c, err, decoded := loadConfigBytes(data)
		if err != nil {
			if decoded {
				assertPrintable(t, err)
			}
			return
		}
		s := c.Safety
		if !s.DryRun && len(s.DestructiveExecutionNodeSelector) == 0 && !s.DestructiveExecutionAllNodes {
			t.Fatal("live configuration without a node selector accepted")
		}
		if c.Approvals.TTL <= 0 || s.Flap.Count <= 0 || s.Flap.Window <= 0 || s.VerifyQuietWindow < 0 {
			t.Fatalf("non-positive duration or count accepted: %+v %+v", c.Approvals, s)
		}
		if s.MaxConcurrentRemediations <= 0 || s.MaxConcurrentReboots <= 0 {
			t.Fatalf("non-positive concurrency accepted: %+v", s)
		}
		if j := c.AgentJournal; j != nil {
			for _, o := range j.NodeOverrides {
				if len(o.NodeSelector) == 0 {
					t.Fatal("agent journal override with an empty node selector accepted")
				}
			}
		}
		out, err := yaml.Marshal(c)
		if err != nil {
			t.Fatalf("marshal a loaded configuration: %v", err)
		}
		back, err, _ := loadConfigBytes(out)
		if err != nil {
			t.Fatalf("a written configuration no longer loads: %v\n%s", err, out)
		}
		// Written again, not compared field by field: an empty list and an
		// absent one are both written as [] and mean the same.
		again, err := yaml.Marshal(back)
		if err != nil {
			t.Fatalf("marshal a read-back configuration: %v", err)
		}
		if !bytes.Equal(out, again) {
			t.Fatalf("round trip changed the configuration:\n%s\n%s", out, again)
		}
	})
}

// FuzzSignalOverridesYAML: an overrides document either fails with a
// printable error or loads into overrides with exactly one matcher, a class,
// a known severity and positive XID codes, and reads back the same.
func FuzzSignalOverridesYAML(f *testing.F) {
	for _, s := range []string{
		"",
		"overrides: []\n",
		"overrides:\n  - {name: a, xid_codes: [79], class: fell-off-bus, severity: critical}\n",
		"overrides:\n  - {name: a, alert_name: GpuHot, class: thermal, severity: warning}\n",
		"overrides:\n  - {name: a, faults: [{vendor: nvidia, code: ecc-dbe}], class: ecc-dbe, severity: critical}\n",
		"overrides:\n  - {name: a, xid_codes: [-1], class: x, severity: info}\n",
		"overrides:\n  - {name: a, xid_codes: [1], alert_name: b, class: x, severity: info}\n",
		"overrides:\n  - {name: \"\\e]0;x\\a\", class: x, severity: bogus}\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		var probe overridesFile
		decoded := decodeStrict(data, &probe) == nil
		got, err := LoadSignalOverridesFromBytes(data)
		if err != nil {
			if decoded {
				assertPrintable(t, err)
			}
			return
		}
		for _, o := range got {
			if err := o.Validate(); err != nil {
				t.Fatalf("loaded override fails validation: %v", err)
			}
		}
		out, err := yaml.Marshal(overridesFile{Overrides: got})
		if err != nil {
			t.Fatalf("marshal loaded overrides: %v", err)
		}
		back, err := LoadSignalOverridesFromBytes(out)
		if err != nil {
			t.Fatalf("written overrides no longer load: %v\n%s", err, out)
		}
		if !reflect.DeepEqual(normalOverrides(got), normalOverrides(back)) {
			t.Fatalf("round trip changed the overrides:\n%#v\n%#v", got, back)
		}
	})
}

// normalOverrides treats an empty list as none: omitempty writes neither.
func normalOverrides(in []SignalOverride) []SignalOverride {
	if len(in) == 0 {
		return nil
	}
	out := make([]SignalOverride, len(in))
	for i, o := range in {
		if len(o.XIDCodes) == 0 {
			o.XIDCodes = nil
		}
		if len(o.Faults) == 0 {
			o.Faults = nil
		}
		out[i] = o
	}
	return out
}

// FuzzNodeConfigsYAML: a node configuration document either fails with a
// printable error or loads into named nodes and reads back the same.
func FuzzNodeConfigsYAML(f *testing.F) {
	for _, s := range []string{
		"",
		"nodes: []\n",
		"nodes:\n  - {node_name: gpu-1, paused: true}\n",
		"nodes:\n  - {paused: true}\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		var probe nodeConfigsFile
		decoded := decodeStrict(data, &probe) == nil
		got, err := LoadNodeConfigsFromBytes(data)
		if err != nil {
			if decoded {
				assertPrintable(t, err)
			}
			return
		}
		out, err := yaml.Marshal(nodeConfigsFile{Nodes: got})
		if err != nil {
			t.Fatalf("marshal loaded nodes: %v", err)
		}
		back, err := LoadNodeConfigsFromBytes(out)
		if err != nil {
			t.Fatalf("written nodes no longer load: %v\n%s", err, out)
		}
		if len(got) != len(back) || len(got) > 0 && !reflect.DeepEqual(got, back) {
			t.Fatalf("round trip changed the nodes:\n%#v\n%#v", got, back)
		}
	})
}

// FuzzWindowsYAML: a windows document either fails with a printable error
// or loads into named windows that end after they start, and reads back the
// same.
func FuzzWindowsYAML(f *testing.F) {
	for _, s := range []string{
		"",
		"windows: []\n",
		"windows:\n  - {name: w, starts_at: 2026-01-01T00:00:00Z, ends_at: 2026-01-02T00:00:00Z, match_labels: {pool: gpu}}\n",
		"windows:\n  - {name: w, starts_at: 2026-01-02T00:00:00Z, ends_at: 2026-01-01T00:00:00Z}\n",
		"windows:\n  - {name: w, starts_at: 2026-01-01T00:00:00+05:00, ends_at: 2026-01-01T00:00:00Z}\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		var probe windowsFile
		decoded := decodeStrict(data, &probe) == nil
		got, err := LoadWindowsFromBytes(data)
		if err != nil {
			if decoded {
				assertPrintable(t, err)
			}
			return
		}
		for _, w := range got {
			if !w.StartsAt.Before(w.EndsAt) {
				t.Fatalf("window %q that does not end after it starts accepted", w.Name)
			}
		}
		out, err := yaml.Marshal(windowsFile{Windows: got})
		if err != nil {
			t.Fatalf("marshal loaded windows: %v", err)
		}
		back, err := LoadWindowsFromBytes(out)
		if err != nil {
			t.Fatalf("written windows no longer load: %v\n%s", err, out)
		}
		if len(got) != len(back) {
			t.Fatalf("round trip changed the number of windows: %d, %d", len(got), len(back))
		}
		for i := range got {
			a, b := got[i], back[i]
			if a.Name != b.Name || !a.StartsAt.Equal(b.StartsAt) || !a.EndsAt.Equal(b.EndsAt) ||
				len(a.MatchLabels)+len(b.MatchLabels) > 0 && !reflect.DeepEqual(a.MatchLabels, b.MatchLabels) {
				t.Fatalf("round trip changed window %d:\n%#v\n%#v", i, a, b)
			}
		}
	})
}
