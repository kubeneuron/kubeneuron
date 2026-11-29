// SPDX-License-Identifier: Apache-2.0

// Command kubeneuron-test-dcgmi is our test double of the dcgmi client.
// hack/kind-dcgm-wiring.sh copies it into a kind node's
// spec.agent.hostTooling.binDir, under its own name, and points dcgmiPath at
// it.
//
// It is our own program, not NVIDIA's: it talks to no DCGM host engine and
// tests no GPU. It answers the three commands the agent runs, in the forms
// the agent sends them:
//
//	kubeneuron-test-dcgmi --version
//	kubeneuron-test-dcgmi discovery [--host <endpoint>] -l
//	kubeneuron-test-dcgmi diag [--host <endpoint>] -r <level>
//
// --version names a version no DCGM release has, dcgm-0.0.1-kubeneuron-test
// once the agent normalizes it, so a profile that pins it can only be
// satisfied by this double. Discovery finds one GPU, as the synthetic
// nvidia-smi does. Anything else, such as --host before the subcommand, is
// refused.
//
// Every call, refused or not, is appended to the file calls in the double's
// directory, one call per line with its arguments. A diag fails when the file
// mode there holds "fail". The directory is
// /var/lib/kube-neuron/kubeneuron-test-dcgmi: the agent's state directory is
// the same host path inside its container, so the harness reads and writes
// these files on the node, and an uninstall that deletes the agent's data
// removes them. A call that cannot be recorded fails, so a check of the record
// never passes on a call it missed.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Version is what --version prints, in the form dcgmi prints it.
const Version = "0.0.1-kubeneuron-test"

var level = regexp.MustCompile(`^[0-9]+$`)

func main() {
	dir := os.Getenv("KUBENEURON_TEST_DCGMI_DIR")
	if dir == "" {
		dir = "/var/lib/kube-neuron/kubeneuron-test-dcgmi"
	}
	os.Exit(run(dir, os.Args[1:], os.Stdout, os.Stderr))
}

func run(dir string, args []string, stdout, stderr io.Writer) int {
	if err := record(dir, args); err != nil {
		_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot record the call: %v\n", err)
		return 3
	}
	command, rest := "", args
	if len(args) > 0 {
		command, rest = args[0], args[1:]
	}
	host := len(rest) >= 2 && rest[0] == "--host" && rest[1] != ""
	if host {
		rest = rest[2:]
	}
	switch {
	case command == "--version" && len(rest) == 0 && !host:
		_, _ = fmt.Fprintf(stdout, "kubeneuron-test-dcgmi version: %s\n", Version)
		return 0
	case command == "discovery" && len(rest) == 1 && rest[0] == "-l":
		_, _ = fmt.Fprintln(stdout, "1 GPU found.")
		return 0
	case command == "diag" && len(rest) == 2 && rest[0] == "-r" && level.MatchString(rest[1]):
		mode, err := os.ReadFile(filepath.Join(dir, "mode"))
		if err != nil && !os.IsNotExist(err) {
			_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: cannot read the mode: %v\n", err)
			return 3
		}
		if strings.TrimSpace(string(mode)) == "fail" {
			_, _ = fmt.Fprintf(stdout, "Diagnostic level %s: Fail (kubeneuron-test-dcgmi: the failure was asked for, no GPU was tested)\n", rest[1])
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Diagnostic level %s: Pass (kubeneuron-test-dcgmi: no GPU was tested)\n", rest[1])
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "kubeneuron-test-dcgmi: unsupported arguments %q\n", args)
	return 2
}

func record(dir string, args []string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, strings.Join(args, " ")); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
