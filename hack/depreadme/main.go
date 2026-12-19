// SPDX-License-Identifier: Apache-2.0

// Command depreadme prints the commands of deploy/kubernetes/dependencies/
// README.md as one bash program, so the kind scripts run the README's own
// commands. It has three modes:
//
//   - install (the default): the "Install in dependency order" section, for
//     hack/kind-dependencies-profile.sh;
//   - upgrade: steps 2 and 3 of the "Upgrade order" section, which are the
//     install section's download and VictoriaMetrics Operator blocks
//     followed by the upgrade section's own blocks of step 3;
//   - install-rc.2: the install section of the README of v1.0.0-rc.2, the
//     form hack/kind-dependencies-upgrade.sh upgrades from.
//
// Every sh block of a section must be one the mode knows by the heading it
// stands under and its first line; it fails on a block it does not know, on
// a known block that is missing, on a block in another language, on an
// opening or closing fence that does not start at the section's column, on
// a closing fence followed by spaces or tabs and on a ~~~ fence, none of
// which it would read as a fence, and on a second heading of the section.
// The install sections' blocks start at column 0, under "### " headings. The upgrade
// section's blocks belong to its numbered steps and start at column 3, and
// every non-blank line of them must start there too; the program drops those
// 3 columns. The only other change it makes to a block is to drop the lines
// of the mode's skip lines, and each of those must match one whole line of
// the section exactly once. -block prints the lines of one block of the mode
// and nothing else.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const (
	sectionHeading = "## Install in dependency order"
	upgradeHeading = "## Upgrade order"
	defaultReadme  = "deploy/kubernetes/dependencies/README.md"
	// upgradeIndent is the indent of a numbered step's content.
	upgradeIndent = "   "
)

// block is one sh block of a section, known by the heading it stands under
// ("" before the first one) and its first line. In the upgrade section the
// heading is the step's number, as "3.".
type block struct {
	name, heading, first string
}

// form is the blocks of one section and the order they run in.
type form struct {
	heading, indent string
	known           []block
	runOrder        []string
	skipLines       []string
}

var knownBlocks = []block{
	{"download", "", "PROFILE=deploy/kubernetes/dependencies"},
	{"gpu-operator", "### 1. NVIDIA GPU Operator", `kubectl apply -k "$PROFILE/gpu-operator"`},
	{"vm-operator", "### 2. VictoriaMetrics Operator", `kubectl apply --server-side \`},
	{"namespace", "### 3. Observability resources", `kubectl apply -f "$PROFILE/observability/namespace.yaml"`},
	{"token-new", "### 3. Observability resources", `openssl rand -hex 32 | tr -d '\n' |`},
	{"token-copy", "### 3. Observability resources", `kubectl -n kube-neuron get secret kubeneuron-webhook-token -o json |`},
	{"observability", "### 3. Observability resources", `kubectl apply -f "$PROFILE/observability/vmsingle.yaml"`},
	{"kubeneuron-token", "### 4. KubeNeuron", `kubectl create namespace kube-neuron`},
}

// runOrder is the order on a cluster without KubeNeuron: a new token in
// step 3, KubeNeuron's token Secret copied from it in step 4, and last the
// copy for an installed KubeNeuron, which must find the same token.
var runOrder = []string{
	"download", "gpu-operator", "vm-operator", "namespace", "token-new", "observability",
	"kubeneuron-token", "token-copy",
}

// skipLines need a GPU node: kind has none, so the GPU Operator creates no
// dcgm-exporter DaemonSet.
var skipLines = []string{
	`kubectl rollout status daemonset/nvidia-dcgm-exporter \`,
	`  --namespace gpu-operator --timeout=15m`,
}

var installForm = form{sectionHeading, "", knownBlocks, runOrder, skipLines}

// rc2Form is the install section of the README of v1.0.0-rc.2: one block
// for all of step 3, no token commands and no step 4 block. It has the same
// dcgm-exporter wait.
var rc2Form = form{sectionHeading, "", []block{
	{"download", "", "PROFILE=deploy/kubernetes/dependencies"},
	{"gpu-operator", "### 1. NVIDIA GPU Operator", `kubectl apply -k "$PROFILE/gpu-operator"`},
	{"vm-operator", "### 2. VictoriaMetrics Operator", `kubectl apply --server-side \`},
	{"observability", "### 3. Observability resources", `kubectl apply -f "$PROFILE/observability/namespace.yaml"`},
}, []string{"download", "gpu-operator", "vm-operator", "observability"}, skipLines}

// upgradeForm is the "Upgrade order" section. Step 3 has the check for the
// Alertmanager token Secret and the applies with their waits; step 4's GPU
// Operator upgrade is known but not run, as the upgrade program is steps 2
// and 3.
var upgradeForm = form{upgradeHeading, upgradeIndent, []block{
	{"secret-check", "3.", "kubectl get secret kubeneuron-alertmanager-webhook-token --namespace kubeneuron-monitoring"},
	{"rollout", "3.", `kubectl apply -f "$PROFILE/observability/vmsingle.yaml"`},
	{"gpu-operator-upgrade", "4.", `helm upgrade gpu-operator "$GPU_CHART" \`},
}, []string{"secret-check", "rollout"}, nil}

// upgradeStep2 are the install section's blocks that step 2 of the upgrade
// names: "the download block and the block of install step 2, unchanged".
var upgradeStep2 = []string{"download", "vm-operator"}

type fenced struct {
	heading, info string
	line          int // README line of the opening fence
	lines         []string
}

var stepRE = regexp.MustCompile(`^([0-9]+\.) `)

// sectionBlocks returns the fenced blocks between sectionHeading and the
// next "## " heading.
func sectionBlocks(md string) ([]fenced, error) {
	return blocksOf(md, sectionHeading, "")
}

// blocksOf returns the fenced blocks between heading and the next "## "
// heading, with indent dropped from their lines. Without an indent a block
// stands under the last "### " heading, with one under the last numbered
// step.
func blocksOf(md, heading, indent string) ([]fenced, error) {
	var (
		blocks []fenced
		in     bool
		found  bool
		under  string
		cur    *fenced
		col    = len(indent)
	)
	for i, line := range strings.Split(md, "\n") {
		if cur != nil {
			switch {
			case line == indent+"```":
				blocks = append(blocks, *cur)
				cur = nil
			case strings.TrimRight(line, " \t") == indent+"```":
				return nil, fmt.Errorf("line %d: a closing fence followed by spaces or tabs; the block at line %d must be closed by ``` alone", i+1, cur.line)
			case strings.TrimSpace(line) == "```":
				return nil, fmt.Errorf("line %d: a closing fence that does not start at column %d; the block at line %d must be closed there", i+1, col, cur.line)
			case line == "":
				cur.lines = append(cur.lines, line)
			case !strings.HasPrefix(line, indent):
				return nil, fmt.Errorf("line %d: a line of the block at line %d that does not start at column %d", i+1, cur.line, col)
			default:
				cur.lines = append(cur.lines, strings.TrimPrefix(line, indent))
			}
			continue
		}
		switch {
		case line == heading && found:
			return nil, fmt.Errorf("line %d: a second %q heading; the section must have one", i+1, heading)
		case line == heading:
			in, found = true, true
		case in && strings.HasPrefix(line, "## "):
			in = false
		case in && indent == "" && strings.HasPrefix(line, "### "):
			under = line
		case in && indent != "" && stepRE.MatchString(line):
			under = stepRE.FindStringSubmatch(line)[1]
		case in && strings.HasPrefix(line, indent+"```"):
			cur = &fenced{heading: under, info: strings.TrimPrefix(line, indent+"```"), line: i + 1}
		case in && strings.HasPrefix(strings.TrimLeft(line, " \t"), "```"):
			return nil, fmt.Errorf("line %d: a fence that does not start at column %d; the section's blocks must start there", i+1, col)
		case in && strings.HasPrefix(strings.TrimLeft(line, " \t"), "~~~"):
			return nil, fmt.Errorf("line %d: a ~~~ fence; the section's blocks must use ```", i+1)
		}
	}
	if !found {
		return nil, fmt.Errorf("no %q section", heading)
	}
	if cur != nil {
		return nil, fmt.Errorf("the block at line %d is not closed", cur.line)
	}
	return blocks, nil
}

// place returns the section's blocks by name, after every check of the
// form.
func (f form) place(md string) (map[string]fenced, error) {
	blocks, err := blocksOf(md, f.heading, f.indent)
	if err != nil {
		return nil, err
	}
	var errs []error
	byName := map[string]fenced{}
	for _, b := range blocks {
		if b.info != "sh" {
			errs = append(errs, fmt.Errorf("line %d: a %q block; the section may hold only sh blocks", b.line, b.info))
			continue
		}
		first := ""
		if len(b.lines) > 0 {
			first = b.lines[0]
		}
		name := ""
		for _, k := range f.known {
			if k.heading == b.heading && k.first == first {
				name = k.name
			}
		}
		switch {
		case name == "":
			errs = append(errs, fmt.Errorf("line %d: unknown block under %q starting %q", b.line, b.heading, first))
		case seen(byName, name):
			errs = append(errs, fmt.Errorf("line %d: block %s appears twice", b.line, name))
		default:
			byName[name] = b
		}
	}
	for _, k := range f.known {
		if _, ok := byName[k.name]; !ok {
			errs = append(errs, fmt.Errorf("block %s (under %q, starting %q) is missing", k.name, k.heading, k.first))
		}
	}
	counts := map[string]int{}
	for _, s := range f.skipLines {
		counts[s] = 0
	}
	for _, b := range byName {
		for _, l := range b.lines {
			if _, ok := counts[l]; ok {
				counts[l]++
			}
		}
	}
	for _, s := range f.skipLines {
		if counts[s] != 1 {
			errs = append(errs, fmt.Errorf("skip line %q matches %d lines, want 1", s, counts[s]))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return byName, nil
}

// writeBlock writes one block with its marker line, without the skip lines.
func writeBlock(out *strings.Builder, name string, b fenced, skip []string) {
	fmt.Fprintf(out, "\nprintf 'README block %%s (line %%d)\\n' %s %d\n", name, b.line)
	for _, l := range b.lines {
		if !contains(skip, l) {
			fmt.Fprintln(out, l)
		}
	}
}

// program returns the bash program that runs the install section's blocks
// in runOrder, without skipLines.
func program(md, source string) (string, error) {
	return installProgram(installForm, md, source)
}

func installProgram(f form, md, source string) (string, error) {
	byName, err := f.place(md)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# The commands of %q in %s, in this order: %s.\n", f.heading, source, strings.Join(f.runOrder, ", "))
	fmt.Fprintf(&out, "# Not run, as they need a GPU node:\n")
	for _, s := range f.skipLines {
		fmt.Fprintf(&out, "#   %s\n", s)
	}
	for _, name := range f.runOrder {
		writeBlock(&out, name, byName[name], f.skipLines)
	}
	return out.String(), nil
}

// upgradeProgram returns the bash program of upgrade steps 2 and 3: the
// install section's upgradeStep2 blocks, then the upgrade section's blocks
// in their runOrder. Both sections must pass all their checks.
func upgradeProgram(md, source string) (string, error) {
	install, ierr := installForm.place(md)
	upgrade, uerr := upgradeForm.place(md)
	if err := errors.Join(ierr, uerr); err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# Steps 2 and 3 of %q in %s: the blocks %s of %q, as step 2 says, then %s.\n",
		upgradeHeading, source, strings.Join(upgradeStep2, " and "), sectionHeading, strings.Join(upgradeForm.runOrder, ", "))
	fmt.Fprintf(&out, "# Not run: the other blocks of the upgrade section:\n")
	for _, k := range upgradeForm.known {
		if !contains(upgradeForm.runOrder, k.name) {
			fmt.Fprintf(&out, "#   %s (step %s, line %d)\n", k.name, strings.TrimSuffix(k.heading, "."), upgrade[k.name].line)
		}
	}
	for _, name := range upgradeStep2 {
		writeBlock(&out, name, install[name], nil)
	}
	for _, name := range upgradeForm.runOrder {
		writeBlock(&out, name, upgrade[name], nil)
	}
	return out.String(), nil
}

// blockLines returns the lines of one block of the mode's form, after every
// check of that form.
func blockLines(f form, md, name string) (string, error) {
	byName, err := f.place(md)
	if err != nil {
		return "", err
	}
	b, ok := byName[name]
	if !ok {
		return "", fmt.Errorf("no block %s in %q", name, f.heading)
	}
	return strings.Join(b.lines, "\n") + "\n", nil
}

var modes = map[string]form{"install": installForm, "install-rc.2": rc2Form, "upgrade": upgradeForm}

func run(mode, name, md, source string) (string, error) {
	f, ok := modes[mode]
	switch {
	case !ok:
		return "", fmt.Errorf("unknown mode %q; want install, install-rc.2 or upgrade", mode)
	case name != "":
		return blockLines(f, md, name)
	case mode == "upgrade":
		return upgradeProgram(md, source)
	default:
		return installProgram(f, md, source)
	}
}

func seen(m map[string]fenced, name string) bool {
	_, ok := m[name]
	return ok
}

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

func main() {
	readme := flag.String("readme", defaultReadme, "the dependency profile README")
	mode := flag.String("mode", "install", "install, install-rc.2 or upgrade")
	name := flag.String("block", "", "print only the lines of this block of the mode's section")
	flag.Parse()
	md, err := os.ReadFile(*readme)
	if err == nil {
		var p string
		if p, err = run(*mode, *name, string(md), *readme); err == nil {
			_, err = os.Stdout.WriteString(p)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "depreadme: %v\n", err)
		os.Exit(1)
	}
}
