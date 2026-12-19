// SPDX-License-Identifier: Apache-2.0

// Command depreadme prints the commands of the "Install in dependency order"
// section of deploy/kubernetes/dependencies/README.md as one bash program, so
// hack/kind-dependencies-profile.sh runs the README's own commands on kind.
//
// Every sh block of the section must be one this program knows by its "### "
// heading and its first line; it fails on a block it does not know, on a
// known block that is missing, on a block in another language, on an opening
// or closing fence that does not start at column 0 and on a ~~~ fence, none
// of which it would read as a fence. The only change it makes to a block is
// to drop the lines of skipLines, and each of those must match one whole line
// of the section exactly once.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

const (
	sectionHeading = "## Install in dependency order"
	defaultReadme  = "deploy/kubernetes/dependencies/README.md"
)

// block is one sh block of the section, known by the "### " heading it
// stands under ("" before the first one) and its first line.
type block struct {
	name, heading, first string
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

type fenced struct {
	heading, info string
	line          int // README line of the opening fence
	lines         []string
}

// sectionBlocks returns the fenced blocks between sectionHeading and the
// next "## " heading.
func sectionBlocks(md string) ([]fenced, error) {
	var (
		blocks  []fenced
		in      bool
		found   bool
		heading string
		cur     *fenced
	)
	for i, line := range strings.Split(md, "\n") {
		if cur != nil {
			switch {
			case line == "```":
				blocks = append(blocks, *cur)
				cur = nil
			case strings.TrimLeft(line, " \t") == "```":
				return nil, fmt.Errorf("line %d: a closing fence that does not start at column 0; the block at line %d must be closed there", i+1, cur.line)
			default:
				cur.lines = append(cur.lines, line)
			}
			continue
		}
		switch {
		case line == sectionHeading:
			in, found = true, true
		case in && strings.HasPrefix(line, "## "):
			in = false
		case in && strings.HasPrefix(line, "### "):
			heading = line
		case in && strings.HasPrefix(line, "```"):
			cur = &fenced{heading: heading, info: strings.TrimPrefix(line, "```"), line: i + 1}
		case in && strings.HasPrefix(strings.TrimLeft(line, " \t"), "```"):
			return nil, fmt.Errorf("line %d: a fence that does not start at column 0; the section's blocks must start there", i+1)
		case in && strings.HasPrefix(strings.TrimLeft(line, " \t"), "~~~"):
			return nil, fmt.Errorf("line %d: a ~~~ fence; the section's blocks must use ```", i+1)
		}
	}
	if !found {
		return nil, fmt.Errorf("no %q section", sectionHeading)
	}
	if cur != nil {
		return nil, fmt.Errorf("the block at line %d is not closed", cur.line)
	}
	return blocks, nil
}

// program returns the bash program that runs the section's blocks in
// runOrder, without skipLines.
func program(md, source string) (string, error) {
	blocks, err := sectionBlocks(md)
	if err != nil {
		return "", err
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
		for _, k := range knownBlocks {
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
	for _, k := range knownBlocks {
		if _, ok := byName[k.name]; !ok {
			errs = append(errs, fmt.Errorf("block %s (under %q, starting %q) is missing", k.name, k.heading, k.first))
		}
	}
	skipped := map[string]int{}
	for _, s := range skipLines {
		skipped[s] = 0
	}
	for _, b := range byName {
		for _, l := range b.lines {
			if _, ok := skipped[l]; ok {
				skipped[l]++
			}
		}
	}
	for _, s := range skipLines {
		if skipped[s] != 1 {
			errs = append(errs, fmt.Errorf("skip line %q matches %d lines, want 1", s, skipped[s]))
		}
	}
	if len(errs) > 0 {
		return "", errors.Join(errs...)
	}

	var out strings.Builder
	fmt.Fprintf(&out, "# The commands of %q in %s, in this order: %s.\n", sectionHeading, source, strings.Join(runOrder, ", "))
	fmt.Fprintf(&out, "# Not run, as they need a GPU node:\n")
	for _, s := range skipLines {
		fmt.Fprintf(&out, "#   %s\n", s)
	}
	for _, name := range runOrder {
		b := byName[name]
		fmt.Fprintf(&out, "\nprintf 'README block %%s (line %%d)\\n' %s %d\n", name, b.line)
		for _, l := range b.lines {
			if _, ok := skipped[l]; !ok {
				fmt.Fprintln(&out, l)
			}
		}
	}
	return out.String(), nil
}

func seen(m map[string]fenced, name string) bool {
	_, ok := m[name]
	return ok
}

func main() {
	readme := flag.String("readme", defaultReadme, "the dependency profile README")
	flag.Parse()
	md, err := os.ReadFile(*readme)
	if err == nil {
		var p string
		if p, err = program(string(md), *readme); err == nil {
			_, err = os.Stdout.WriteString(p)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "depreadme: %v\n", err)
		os.Exit(1)
	}
}
