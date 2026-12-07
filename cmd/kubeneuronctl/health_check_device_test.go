// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
)

// health-check --device-id says on stderr that the diagnostic runs on the
// whole node; the JSON on stdout stays the record alone.
func TestHealthCheckDeviceIDSaysTheWholeNodeIsDiagnosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"hc-1","node":"gpu-a","device_id":"GPU-a"}`))
	}))
	defer server.Close()
	const note = "--device-id is recorded with the run; the diagnostic runs on the whole node\n"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"health-check", "gpu-a", "--reason", "r", "--device-id", "GPU-a"}, note},
		{[]string{"health-check", "gpu-a", "--reason", "r"}, ""},
	} {
		root := &cobra.Command{Use: "kubeneuronctl", SilenceUsage: true, SilenceErrors: true}
		root.PersistentFlags().String("server", server.URL, "")
		root.PersistentFlags().String("token", "test-token", "")
		root.PersistentFlags().String("token-file", "", "")
		root.AddCommand(cmdHealthCheck())
		var out, errOut bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetArgs(tc.args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if errOut.String() != tc.want {
			t.Fatalf("%v: stderr = %q, want %q", tc.args, errOut.String(), tc.want)
		}
		var record map[string]any
		if err := json.Unmarshal(out.Bytes(), &record); err != nil || record["id"] != "hc-1" {
			t.Fatalf("%v: stdout = %q, want the record alone", tc.args, out.String())
		}
	}
}
