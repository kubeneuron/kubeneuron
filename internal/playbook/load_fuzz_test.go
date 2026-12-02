// SPDX-License-Identifier: Apache-2.0

package playbook

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/kubeneuron/kubeneuron/internal/action"
)

// fuzzInputLimit bounds a fuzzed document: a playbook is a few kilobytes, and
// the YAML decoder's own limits are not what these targets check.
const fuzzInputLimit = 64 << 10

// seedPlaybooks adds the shipped playbooks as seeds.
func seedPlaybooks(f *testing.F) {
	f.Helper()
	for _, dir := range []string{"../../configs/playbooks", "../../configs/cloud-playbooks"} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
		if err != nil {
			f.Fatal(err)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				f.Fatal(err)
			}
			f.Add(data)
		}
	}
	for _, s := range []string{
		"",
		"name: p\ntarget: gpu\nsteps: []\n",
		"name: p\ntarget: node\ncooldown: -1s\nsteps:\n  - {name: c, action: platform.cordon}\n",
		"name: p\ntarget: gpu\nsteps:\n  - {name: d, action: platform.drain, params: {force: \"true\"}, approval: required}\n",
		"name: p\ntarget: gpu\nsteps:\n  - {name: r, action: agent.reboot}\n",
		"name: p\ntarget: gpu\nsteps:\n  - {name: c, action: platform.cordon, timeout: 9999999999h}\n",
		"name: p\ntarget: gpu\napprove: required\nsteps:\n  - {name: c, action: platform.cordon}\n",
		"name: p\ntarget: gpu\nsteps:\n  - {name: c, action: platform.cordon}\n---\nname: q\n",
	} {
		f.Add([]byte(s))
	}
}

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

// FuzzPlaybookYAML: a playbook file either fails to load (with a printable
// error where the validation refuses it), or loads into a playbook whose steps all have a known action, no
// negative duration, and the approval the action needs; and that playbook
// written out and read back is the same playbook.
func FuzzPlaybookYAML(f *testing.F) {
	seedPlaybooks(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			return
		}
		var p Playbook
		// The YAML decoder quotes the document it could not read, for the
		// person who wrote it; only our own errors are checked for text.
		if err := decodeStrict(data, &p); err != nil {
			return
		}
		if err := p.Validate(); err != nil {
			assertPrintable(t, err)
			return
		}
		if p.Cooldown < 0 {
			t.Fatalf("negative cooldown %v accepted", p.Cooldown.Std())
		}
		for _, s := range p.Steps {
			def, ok := action.ByWire(s.Action)
			if !ok || !action.Supported(s.Action) {
				t.Fatalf("step %q: unknown action %q accepted", s.Name, s.Action)
			}
			if s.Timeout < 0 {
				t.Fatalf("step %q: negative timeout accepted", s.Name)
			}
			if def.ForcesApproval && !s.NeedsApproval() {
				t.Fatalf("step %q: %s accepted without approval", s.Name, s.Action)
			}
		}
		out, err := yaml.Marshal(&p)
		if err != nil {
			t.Fatalf("marshal a loaded playbook: %v", err)
		}
		var back Playbook
		if err := decodeStrict(out, &back); err != nil {
			t.Fatalf("read back a written playbook: %v\n%s", err, out)
		}
		if err := back.Validate(); err != nil {
			t.Fatalf("a written playbook no longer validates: %v\n%s", err, out)
		}
		if !reflect.DeepEqual(normalPlaybook(p), normalPlaybook(back)) {
			t.Fatalf("round trip changed the playbook:\n%#v\n%#v", p, back)
		}
	})
}

// normalPlaybook treats an empty params map as none: omitempty writes
// neither.
func normalPlaybook(p Playbook) Playbook {
	steps := make([]Step, len(p.Steps))
	for i, s := range p.Steps {
		if len(s.Params) == 0 {
			s.Params = nil
		}
		steps[i] = s
	}
	p.Steps = steps
	return p
}

// FuzzPlaybookEscalation: a set of playbooks that passes the escalation check
// has no reference to a missing playbook and no cycle.
func FuzzPlaybookEscalation(f *testing.F) {
	f.Add("a", "b", "c", "b", "c", "")
	f.Add("a", "b", "c", "b", "a", "")
	f.Add("a", "b", "c", "a", "", "")
	f.Add("a", "b", "c", "x", "", "")
	f.Fuzz(func(t *testing.T, a, b, c, ea, eb, ec string) {
		books := map[string]*Playbook{}
		for _, pair := range [][2]string{{a, ea}, {b, eb}, {c, ec}} {
			books[pair[0]] = &Playbook{Name: pair[0], OnFailure: OnFailure{EscalateTo: pair[1]}}
		}
		if err := ValidateEscalationGraph(books); err != nil {
			assertPrintable(t, err)
			return
		}
		for name := range books {
			seen := map[string]bool{}
			for cur := name; cur != ""; cur = books[cur].OnFailure.EscalateTo {
				if seen[cur] {
					t.Fatalf("cycle through %q accepted", cur)
				}
				seen[cur] = true
				if books[cur] == nil {
					t.Fatalf("escalation to missing playbook %q accepted", cur)
				}
			}
		}
	})
}
