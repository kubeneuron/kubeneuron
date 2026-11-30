// SPDX-License-Identifier: Apache-2.0

// Command runtime-standin stands in for the NVIDIA container runtime as the
// containerd default runtime of one kind node, for hack/test-install-quiet.sh
// only; no image or release carries it. For a container whose environment
// asks for NVIDIA devices it bind-mounts the synthetic nvidia-smi of
// test/replacement/smi, which lies beside it, read-only at
// /usr/bin/nvidia-smi, then runs runc with the same arguments. Every other
// container and every other runc command passes through unchanged.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// runc is where the kind node image has it.
const runc = "/usr/local/sbin/runc"

func main() {
	args := os.Args[1:]
	if bundle, ok := createBundle(args); ok {
		self, err := os.Executable()
		if err == nil {
			err = addSMI(filepath.Join(bundle, "config.json"), filepath.Join(filepath.Dir(self), "nvidia-smi"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "runtime-standin:", err)
			os.Exit(1)
		}
	}
	err := syscall.Exec(runc, append([]string{runc}, args...), os.Environ())
	fmt.Fprintln(os.Stderr, "runtime-standin: run runc:", err)
	os.Exit(1)
}

// globalWithValue are the runc options before the command that take a value
// in the next argument.
var globalWithValue = map[string]bool{"--root": true, "--log": true, "--log-format": true, "--criu": true, "--rootless": true}

// createBundle returns the bundle directory when runc is asked to create a
// container, and false for every other command.
func createBundle(args []string) (string, bool) {
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		if globalWithValue[args[i]] {
			i++
		}
	}
	if i >= len(args) || (args[i] != "create" && args[i] != "run") {
		return "", false
	}
	bundle := "."
	for j := i + 1; j < len(args); j++ {
		switch a := args[j]; {
		case (a == "--bundle" || a == "-b") && j+1 < len(args):
			bundle = args[j+1]
			j++
		case strings.HasPrefix(a, "--bundle="):
			bundle = strings.TrimPrefix(a, "--bundle=")
		}
	}
	return bundle, true
}

// addSMI adds the bind mount of smi to the OCI spec at path when the
// container's environment asks for NVIDIA devices.
func addSMI(path, smi string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var spec map[string]any
	if err := dec.Decode(&spec); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	process, _ := spec["process"].(map[string]any)
	env, _ := process["env"].([]any)
	wanted := false
	for _, e := range env {
		s, _ := e.(string)
		if v, ok := strings.CutPrefix(s, "NVIDIA_VISIBLE_DEVICES="); ok {
			wanted = v != "" && v != "void" && v != "none"
		}
	}
	if !wanted {
		return nil
	}
	mounts, _ := spec["mounts"].([]any)
	spec["mounts"] = append(mounts, map[string]any{
		"destination": "/usr/bin/nvidia-smi",
		"type":        "bind",
		"source":      smi,
		"options":     []any{"rbind", "ro", "nosuid", "nodev"},
	})
	out, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, info.Mode().Perm())
}
