// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func readme(t *testing.T) string {
	t.Helper()
	md, err := os.ReadFile("../../" + defaultReadme)
	if err != nil {
		t.Fatal(err)
	}
	return string(md)
}

func TestRunOrderNamesEveryKnownBlockOnce(t *testing.T) {
	var names []string
	for _, k := range knownBlocks {
		names = append(names, k.name)
	}
	order := slices.Clone(runOrder)
	slices.Sort(names)
	slices.Sort(order)
	if !slices.Equal(names, order) {
		t.Fatalf("runOrder %v, known blocks %v", runOrder, names)
	}
}

// The README's section is placed in full: every block known, every skip
// line found once, and only the skip lines dropped.
func TestReadmeProgram(t *testing.T) {
	md := readme(t)
	p, err := program(md, defaultReadme)
	if err != nil {
		t.Fatal(err)
	}
	blocks, err := sectionBlocks(md)
	if err != nil {
		t.Fatal(err)
	}
	var want int
	for _, b := range blocks {
		want += len(b.lines)
	}
	var got int
	for _, l := range strings.Split(p, "\n") {
		if !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, "printf 'README block ") && l != "" {
			got++
		}
	}
	var blank int
	for _, b := range blocks {
		for _, l := range b.lines {
			if l == "" {
				blank++
			}
		}
	}
	if got != want-blank-len(skipLines) {
		t.Errorf("the program has %d command lines, the section %d, %d of them blank, %d skipped", got, want, blank, len(skipLines))
	}
	for i, name := range runOrder {
		at := strings.Index(p, "README block %s (line %d)\\n' "+name+" ")
		if at < 0 {
			t.Errorf("no marker for block %s", name)
		}
		if i > 0 && at < strings.Index(p, "README block %s (line %d)\\n' "+runOrder[i-1]+" ") {
			t.Errorf("block %s runs before %s", name, runOrder[i-1])
		}
	}
	for _, s := range skipLines {
		for _, l := range strings.Split(p, "\n") {
			if l == s {
				t.Errorf("the program runs skip line %q", s)
			}
		}
	}
}

func TestProgramRefusesChangedReadme(t *testing.T) {
	md := readme(t)
	replace := func(old, new string) func(t *testing.T) string {
		return func(t *testing.T) string {
			t.Helper()
			// The section's copy: other sections repeat some lines.
			start := strings.Index(md, sectionHeading)
			if start < 0 || !strings.Contains(md[start:], old) {
				t.Fatalf("%q is not in the README's section", old)
			}
			return md[:start] + strings.Replace(md[start:], old, new, 1)
		}
	}
	tokenNew := "```sh\nopenssl rand -hex 32 | tr -d '\\n' |\n"
	for _, tc := range []struct {
		name, want string
		change     func(t *testing.T) string
	}{
		{"unknown block", "unknown block", replace("```sh\nkubectl create namespace kube-neuron\n",
			"```sh\nkubectl get namespaces\n```\n\n```sh\nkubectl create namespace kube-neuron\n")},
		{"changed first line", "unknown block", replace("```sh\nkubectl create namespace kube-neuron\n",
			"```sh\nkubectl create namespace kubeneuron\n")},
		{"block under another heading", "unknown block", replace("### 4. KubeNeuron\n", "### 4. Install KubeNeuron\n")},
		{"missing block", "block token-copy", replace("```sh\nkubectl -n kube-neuron get secret kubeneuron-webhook-token -o json |\n",
			"```text\nkubectl -n kube-neuron get secret kubeneuron-webhook-token -o json |\n")},
		{"another language", `a "text" block`, replace("```sh\nkubectl create namespace kube-neuron\n",
			"```text\nkubectl create namespace kube-neuron\n")},
		{"duplicate block", "appears twice", replace(tokenNew, tokenNew+"```\n\n"+tokenNew)},
		{"changed skip line", "matches 0 lines", replace("  --namespace gpu-operator --timeout=15m\n",
			"  --namespace gpu-operator --timeout=20m\n")},
		{"skip line twice", "matches 2 lines", replace("kubectl rollout status daemonset/nvidia-dcgm-exporter \\\n  --namespace gpu-operator --timeout=15m\n",
			"kubectl rollout status daemonset/nvidia-dcgm-exporter \\\n  --namespace gpu-operator --timeout=15m\nkubectl rollout status daemonset/nvidia-dcgm-exporter \\\n  --namespace gpu-operator --timeout=15m\n")},
		{"no section", "no \"## Install in dependency order\" section", replace(sectionHeading+"\n", "## Install\n")},
		{"open block", "not closed", func(t *testing.T) string {
			last := "  kubectl create -f -\n```"
			end := strings.LastIndex(md, last)
			if end < 0 || !strings.Contains(md[:end], sectionHeading) {
				t.Fatal("no step 4 block")
			}
			return md[:end] + "  kubectl create -f -\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := program(tc.change(t), defaultReadme)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// A fence inside a list item is indented; the program reads only fences at
// column 0, so it must refuse such a block, not drop it.
func TestProgramRefusesIndentedBlock(t *testing.T) {
	md := readme(t)
	at := strings.Index(md, "### 4. KubeNeuron\n")
	if at < 0 || !strings.Contains(md[:at], sectionHeading) {
		t.Fatal("no step 4 heading in the section")
	}
	for _, tc := range []struct{ name, fence string }{
		{"spaces", "   ```sh"}, {"tab", "\t```sh"}, {"no language", "  ```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := md[:at] + "1. Check the pods:\n\n" + tc.fence + "\n   kubectl get pods\n   ```\n\n" + md[at:]
			line := strings.Count(md[:at], "\n") + 3
			_, err := program(changed, defaultReadme)
			want := fmt.Sprintf("line %d: a fence that does not start at column 0", line)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v, want one containing %q", err, want)
			}
		})
	}
}

func TestProgramRefusesIndentedClosingFence(t *testing.T) {
	md := readme(t)
	at := strings.Index(md, "### 4. KubeNeuron\n")
	if at < 0 || !strings.Contains(md[:at], sectionHeading) {
		t.Fatal("no step 4 heading in the section")
	}
	for _, tc := range []struct{ name, fence string }{
		{"spaces", "   ```"}, {"tab", "\t```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := md[:at] + "```sh\nkubectl get pods\n" + tc.fence + "\n\n" + md[at:]
			open := strings.Count(md[:at], "\n") + 1
			want := fmt.Sprintf("line %d: a closing fence that does not start at column 0; the block at line %d", open+2, open)
			_, err := program(changed, defaultReadme)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v, want one containing %q", err, want)
			}
		})
	}
}

func TestSectionBlocksKeepsBacktickBodyLines(t *testing.T) {
	md := sectionHeading + "\n```sh\necho '```'\n  ```sh\n```\n"
	blocks, err := sectionBlocks(md)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || strings.Join(blocks[0].lines, "\n") != "echo '```'\n  ```sh" {
		t.Fatalf("blocks %+v, want one block with both body lines", blocks)
	}
}

func TestProgramRefusesTildeFence(t *testing.T) {
	md := readme(t)
	at := strings.Index(md, "### 4. KubeNeuron\n")
	if at < 0 || !strings.Contains(md[:at], sectionHeading) {
		t.Fatal("no step 4 heading in the section")
	}
	for _, tc := range []struct{ name, fence string }{
		{"column 0", "~~~sh"}, {"spaces", "  ~~~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := md[:at] + tc.fence + "\nkubectl get pods\n~~~\n\n" + md[at:]
			want := fmt.Sprintf("line %d: a ~~~ fence", strings.Count(md[:at], "\n")+1)
			_, err := program(changed, defaultReadme)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v, want one containing %q", err, want)
			}
		})
	}
}

func TestFormsRunOnlyKnownBlocksOnce(t *testing.T) {
	for mode, f := range modes {
		var known []string
		for _, k := range f.known {
			if slices.Contains(known, k.name) {
				t.Errorf("%s: block %s is known twice", mode, k.name)
			}
			known = append(known, k.name)
		}
		for i, name := range f.runOrder {
			if !slices.Contains(known, name) || slices.Contains(f.runOrder[:i], name) {
				t.Errorf("%s: run order %v names %s, known %v", mode, f.runOrder, name, known)
			}
		}
	}
	for _, name := range upgradeStep2 {
		if !slices.Contains(runOrder, name) {
			t.Errorf("upgrade step 2 names install block %s, which is not known", name)
		}
	}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The two programs that ran on kind. A change to one of the README's blocks
// they read changes its hash: run the kind check again, then update it.
const (
	installProgramSHA = "a5c265bc316baeb853386add283209b3056640282e7e86de0b32a3ac132e196a"
	// The upgrade section's step 3 block, de-indented, as rehearsed.
	upgradeRolloutSHA = "5697f3af9da27990ca645e111b208ddc92242ed43aa126727292eb6648666c61"
)

func TestReadmeProgramsAreTheRehearsedOnes(t *testing.T) {
	md := readme(t)
	p, err := run("install", "", md, defaultReadme)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha(p); got != installProgramSHA {
		t.Errorf("install program sha256 %s, want %s", got, installProgramSHA)
	}
	b, err := run("upgrade", "rollout", md, defaultReadme)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha(b); got != upgradeRolloutSHA {
		t.Errorf("upgrade rollout block sha256 %s, want %s", got, upgradeRolloutSHA)
	}
}

// The upgrade program is the install section's download and VictoriaMetrics
// Operator blocks unchanged, then the step 3 blocks with the step's 3
// columns dropped and nothing else changed.
func TestReadmeUpgradeProgram(t *testing.T) {
	md := readme(t)
	p, err := upgradeProgram(md, defaultReadme)
	if err != nil {
		t.Fatal(err)
	}
	install, err := installForm.place(md)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for _, name := range upgradeStep2 {
		b := install[name]
		fmt.Fprintf(&want, "\nprintf 'README block %%s (line %%d)\\n' %s %d\n%s\n", name, b.line, strings.Join(b.lines, "\n"))
	}
	// The upgrade section as the README has it: every line of a step 3
	// block is blank or starts with the step's indent.
	sec := md[strings.Index(md, "\n"+upgradeHeading+"\n"):]
	sec = sec[:strings.Index(sec, "\n## Removal order")]
	lines := strings.Split(sec, "\n")
	for _, name := range upgradeForm.runOrder {
		var k block
		for _, kb := range upgradeForm.known {
			if kb.name == name {
				k = kb
			}
		}
		at := slices.Index(lines, upgradeIndent+k.first)
		if at < 1 || lines[at-1] != upgradeIndent+"```sh" {
			t.Fatalf("no block in the upgrade section starts with %q", k.first)
		}
		line := strings.Count(md[:strings.Index(md, "\n"+upgradeHeading+"\n")+1], "\n") + at - 1
		fmt.Fprintf(&want, "\nprintf 'README block %%s (line %%d)\\n' %s %d\n", name, line)
		for _, l := range lines[at:] {
			if l == upgradeIndent+"```" {
				break
			}
			fmt.Fprintln(&want, strings.TrimPrefix(l, upgradeIndent))
		}
	}
	_, body, ok := strings.Cut(p, "\n\nprintf")
	if !ok {
		t.Fatalf("program without blocks:\n%s", p)
	}
	if got := "\nprintf" + body; got != want.String() {
		t.Errorf("upgrade program blocks\n%s\nwant\n%s", got, want.String())
	}
	if !strings.Contains(p, "#   gpu-operator-upgrade (step 4, line ") {
		t.Errorf("the program does not say that the step 4 block is not run:\n%s", p)
	}
	for _, not := range []string{"helm upgrade gpu-operator", "namespace.yaml", "openssl", "kubectl create secret", "kube-neuron get secret"} {
		for _, l := range strings.Split(p, "\n") {
			if !strings.HasPrefix(l, "#") && strings.Contains(l, not) {
				t.Errorf("the upgrade program runs %q: %s", not, l)
			}
		}
	}
}

// Only the section between "## Upgrade order" and the next "## " heading is
// read: the removal section's blocks, indented the same way, are not.
func TestUpgradeSectionBounds(t *testing.T) {
	md := readme(t)
	blocks, err := blocksOf(md, upgradeHeading, upgradeIndent)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != len(upgradeForm.known) {
		t.Fatalf("%d blocks in the upgrade section, want %d", len(blocks), len(upgradeForm.known))
	}
	start := strings.Count(md[:strings.Index(md, "\n"+upgradeHeading+"\n")], "\n") + 2
	end := strings.Count(md[:strings.Index(md, "\n## Removal order")], "\n") + 2
	for _, b := range blocks {
		if b.line <= start || b.line >= end {
			t.Errorf("block at line %d is outside the section (lines %d to %d)", b.line, start, end)
		}
	}
	extra := strings.Replace(md, "\n## Removal order", "\n## Removal order\n\n1. Remove:\n\n   ```sh\n   kubectl get pods\n   ```\n", 1)
	if _, err := upgradeProgram(extra, defaultReadme); err != nil {
		t.Errorf("a block after the section was read: %v", err)
	}
	before := strings.Replace(md, "\n"+upgradeHeading+"\n", "\n1. Check:\n\n   ```sh\n   kubectl get pods\n   ```\n\n"+upgradeHeading+"\n", 1)
	if _, err := upgradeProgram(before, defaultReadme); err != nil {
		t.Errorf("a block before the section was read: %v", err)
	}
}

func TestUpgradeProgramRefusesChangedReadme(t *testing.T) {
	md := readme(t)
	start := strings.Index(md, "\n"+upgradeHeading+"\n")
	if start < 0 {
		t.Fatal("no upgrade section")
	}
	replace := func(old, new string) string {
		t.Helper()
		if !strings.Contains(md[start:], old) {
			t.Fatalf("%q is not in the upgrade section", old)
		}
		return md[:start] + strings.Replace(md[start:], old, new, 1)
	}
	open := strings.Count(md[:start], "\n") + 1 + strings.Count(md[start:strings.Index(md, "   ```sh\n   kubectl get secret")], "\n")
	check := "   ```sh\n   kubectl get secret kubeneuron-alertmanager-webhook-token --namespace kubeneuron-monitoring\n   ```\n"
	for _, tc := range []struct{ name, md, want string }{
		{"unknown block", replace(check, check+"\n   ```sh\n   kubectl get pods\n   ```\n"), `unknown block under "3." starting "kubectl get pods"`},
		{"changed first line", replace("   kubectl get secret kubeneuron-alertmanager-webhook-token", "   kubectl get secrets kubeneuron-alertmanager-webhook-token"), "block secret-check"},
		{"block under another step", replace("4. Upgrade GPU Operator", "5. Upgrade GPU Operator"), `unknown block under "5."`},
		{"missing block", replace(check, ""), "block secret-check (under \"3.\""},
		{"another language", replace(check, strings.Replace(check, "```sh", "```text", 1)), `a "text" block`},
		{"duplicate block", replace(check, check+"\n"+check), "appears twice"},
		{"fence at column 0", replace(check, "```sh\nkubectl get pods\n```\n"), fmt.Sprintf("line %d: a fence that does not start at column 3", open)},
		{"fence at column 4", replace(check, " "+check), fmt.Sprintf("line %d: a fence that does not start at column 3", open)},
		{"closing fence at column 0", replace(check, strings.Replace(check, "   ```\n", "```\n", 1)), fmt.Sprintf("line %d: a closing fence that does not start at column 3; the block at line %d", open+2, open)},
		{"closing fence with spaces", replace(check, strings.Replace(check, "   ```\n", "   ```  \n", 1)), fmt.Sprintf("line %d: a closing fence followed by spaces or tabs; the block at line %d", open+2, open)},
		{"closing fence with a tab", replace(check, strings.Replace(check, "   ```\n", "   ```\t\n", 1)), fmt.Sprintf("line %d: a closing fence followed by spaces or tabs; the block at line %d", open+2, open)},
		{"line at column 2", replace(check, strings.Replace(check, "   kubectl", "  kubectl", 1)), fmt.Sprintf("line %d: a line of the block at line %d that does not start at column 3", open+1, open)},
		{"tilde fence", replace(check, "   ~~~sh\n   kubectl get pods\n   ~~~\n"), fmt.Sprintf("line %d: a ~~~ fence", open)},
		{"no section", replace(upgradeHeading+"\n", "## Upgrades\n"), `no "## Upgrade order" section`},
		{"second heading", replace(check, check+"\n"+upgradeHeading+"\n"), fmt.Sprintf("line %d: a second %q heading", open+4, upgradeHeading)},
		{"second heading after the section", strings.Replace(md, "\n## Removal order", "\n"+upgradeHeading+"\n\n## Removal order", 1), fmt.Sprintf("a second %q heading", upgradeHeading)},
		{"open block", md[:strings.LastIndex(md[:strings.Index(md, "\n## Removal order")], "   ```")], "not closed"},
		{"broken install section", strings.Replace(md, "```sh\nkubectl create namespace kube-neuron\n", "```sh\nkubectl create namespace kubeneuron\n", 1), "block kubeneuron-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := upgradeProgram(tc.md, defaultReadme)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// The install section of the README of v1.0.0-rc.2, as published, is the
// form the upgrade rehearsal installs first.
func TestRC2InstallProgram(t *testing.T) {
	md, err := os.ReadFile("testdata/install-v1.0.0-rc.2.txt")
	if err != nil {
		t.Fatal(err)
	}
	p, err := run("install-rc.2", "", string(md), "rc.2")
	if err != nil {
		t.Fatal(err)
	}
	var markers []string
	for _, l := range strings.Split(p, "\n") {
		if strings.HasPrefix(l, "printf 'README block ") {
			markers = append(markers, strings.Fields(l)[6])
		}
	}
	if !slices.Equal(markers, rc2Form.runOrder) {
		t.Errorf("blocks %v, want %v", markers, rc2Form.runOrder)
	}
	if strings.Contains(p, "openssl") || strings.Contains(p, "\nkubectl rollout status daemonset/nvidia-dcgm-exporter") {
		t.Errorf("unexpected line in the rc.2 program:\n%s", p)
	}
	// The current README is not that form.
	if _, err := run("install-rc.2", "", readme(t), defaultReadme); err == nil || !strings.Contains(err.Error(), "unknown block") {
		t.Errorf("the current README placed as rc.2: %v", err)
	}
}

func TestRunRefusesUnknownModeAndBlock(t *testing.T) {
	md := readme(t)
	if _, err := run("remove", "", md, defaultReadme); err == nil || !strings.Contains(err.Error(), `unknown mode "remove"`) {
		t.Errorf("mode remove: %v", err)
	}
	if _, err := run("upgrade", "token-new", md, defaultReadme); err == nil || !strings.Contains(err.Error(), "no block token-new") {
		t.Errorf("block token-new of upgrade: %v", err)
	}
	b, err := run("install", "token-new", md, defaultReadme)
	if err != nil || !strings.HasPrefix(b, "openssl rand -hex 32") || !strings.HasSuffix(b, "  kubectl create -f -\n") {
		t.Errorf("block token-new: %q, %v", b, err)
	}
}
