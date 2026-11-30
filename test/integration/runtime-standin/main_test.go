// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Only a create or run names a bundle; the value of a global option is not
// the command.
func TestOnlyCreateAndRunNameABundle(t *testing.T) {
	for _, c := range []struct {
		args   string
		bundle string
		ok     bool
	}{
		{"--root /run/containerd/runc/k8s.io --log /l/log.json --log-format json --systemd-cgroup create --bundle /b --pid-file /p id", "/b", true},
		{"create --bundle=/b id", "/b", true},
		{"run -b /b id", "/b", true},
		{"create id", ".", true},
		{"--root /r start id", "", false},
		{"--log create delete id", "", false},
		{"", "", false},
	} {
		bundle, ok := createBundle(strings.Fields(c.args))
		if bundle != c.bundle || ok != c.ok {
			t.Errorf("createBundle(%q) = %q, %v, want %q, %v", c.args, bundle, ok, c.bundle, c.ok)
		}
	}
}

// A container that asks for NVIDIA devices gets the synthetic nvidia-smi,
// read-only, and the rest of its spec as it was; any other container's spec
// is not rewritten.
func TestOnlyAContainerThatAsksForDevicesGetsTheSMI(t *testing.T) {
	spec := func(env ...string) string {
		return `{"ociVersion":"1.2.1","process":{"env":` + mustJSON(t, env) + `,"user":{"uid":0}},` +
			`"linux":{"resources":{"memory":{"limit":18446744073709551615}}},"mounts":[{"destination":"/proc","type":"proc","source":"proc"}]}`
	}
	for _, c := range []struct {
		name string
		env  []string
		want bool
	}{
		{"all", []string{"PATH=/bin", "NVIDIA_VISIBLE_DEVICES=all"}, true},
		{"void", []string{"NVIDIA_VISIBLE_DEVICES=void"}, false},
		{"none", []string{"NVIDIA_VISIBLE_DEVICES=none"}, false},
		{"empty", []string{"NVIDIA_VISIBLE_DEVICES="}, false},
		{"last wins", []string{"NVIDIA_VISIBLE_DEVICES=all", "NVIDIA_VISIBLE_DEVICES=void"}, false},
		{"unset", []string{"PATH=/bin"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			before := spec(c.env...)
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := addSMI(path, "/opt/standin/nvidia-smi"); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !c.want {
				if string(raw) != before {
					t.Fatalf("spec rewritten: %s", raw)
				}
				return
			}
			var got, want map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(before), &want); err != nil {
				t.Fatal(err)
			}
			want["mounts"] = append(want["mounts"].([]any), map[string]any{
				"destination": "/usr/bin/nvidia-smi", "type": "bind", "source": "/opt/standin/nvidia-smi",
				"options": []any{"rbind", "ro", "nosuid", "nodev"},
			})
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("spec = %s", raw)
			}
			if !strings.Contains(string(raw), `"limit":18446744073709551615`) {
				t.Fatalf("a number lost its digits: %s", raw)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
