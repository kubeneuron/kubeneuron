// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func executeCLI(server string, args ...string) (string, error) {
	root := newRootCommand()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs(append([]string{"--server", server}, args...))
	err := root.Execute()
	return out.String(), err
}

func TestStrayArgumentsBeforeRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))
	defer server.Close()
	for _, path := range []string{
		"pause", "resume", "passwd", "status", "nodes", "incidents", "report", "audit-events",
		"autonomy", "autonomy list", "candidates", "candidates list", "health-check list",
		"simulate list", "runtime-contracts", "runtime-qualifications", "runtime-qualifications create",
		"runtime-qualifications list", "pools", "completion", "completion bash",
		"completion fish", "completion powershell", "completion zsh",
	} {
		t.Run(path, func(t *testing.T) {
			args := append(strings.Fields(path), "/", "resume")
			out, err := executeCLI(server.URL, args...)
			if err == nil || !strings.Contains(err.Error(), `"/"`) || out != "" {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
	for _, group := range []string{"autonomy", "candidates", "runtime-contracts", "runtime-qualifications", "completion"} {
		out, err := executeCLI(server.URL, group)
		if err != nil || !strings.Contains(out, "Available Commands:") {
			t.Errorf("%s: help output %q, error %v", group, out, err)
		}
	}
}

func TestKeptMachinesCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		probe      int
		want       string
	}{
		{"ordinary incidents", `[{"id":"ordinary","state":"RESOLVED"}]`, 0, "upgrade the controller"},
		{"mixed rows", `[{"incident":"kept"},{"id":"ordinary"}]`, 0, "upgrade the controller"},
		{"old empty", "[]", http.StatusOK, "upgrade the controller"},
		{"new empty", "[]", http.StatusBadRequest, ""},
		{"access refused", "[]", http.StatusForbidden, "403"},
		{"controller failure", "[]", http.StatusServiceUnavailable, "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					if r.URL.RequestURI() != "/api/v1/incidents?kept_machines=true" {
						t.Errorf("unexpected query %s", r.URL)
					}
					_, _ = fmt.Fprint(w, tc.body)
					return
				}
				if tc.probe == 0 || calls != 2 || r.URL.RequestURI() != "/api/v1/incidents?kept_machines=true&limit=1" {
					t.Errorf("unexpected request %d %s", calls, r.URL)
					return
				}
				w.WriteHeader(tc.probe)
			}))
			defer server.Close()
			out, err := executeCLI(server.URL, "incidents", "--kept-machines")
			if tc.want == "" {
				if err != nil || out != "No kept machines.\n" {
					t.Fatalf("output %q, error %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Fatalf("output %q, error %v", out, err)
			}
		})
	}
}
