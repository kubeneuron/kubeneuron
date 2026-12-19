// SPDX-License-Identifier: Apache-2.0

package main

import (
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
