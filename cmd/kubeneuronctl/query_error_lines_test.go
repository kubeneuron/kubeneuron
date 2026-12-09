// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// queryServer answers every request with answer and records each request's
// method and URI as it arrived.
func queryServer(t *testing.T, answer http.HandlerFunc) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

// runAgainst runs the whole CLI against server and returns its error.
func runAgainst(t *testing.T, server string, args ...string) error {
	t.Helper()
	_, err := runRoot(t, append([]string{"--server", server, "--token", "test-token"}, args...)...)
	return err
}

// An error answer names the request's path without its query, which can
// carry the actor's name; the request itself is sent with its query.
func TestErrorLinesNameThePathWithoutTheQuery(t *testing.T) {
	file := filepath.Join(t.TempDir(), "candidates.json")
	if err := os.WriteFile(file, []byte(`{"name":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USER", "test-actor")
	for _, tc := range []struct {
		args    []string
		request string
		line    string
	}{
		{[]string{"resume"}, "DELETE /api/v1/pause?actor=test-actor", "DELETE /api/v1/pause"},
		{[]string{"resume", "--actor", "test-actor"}, "DELETE /api/v1/pause?actor=test-actor", "DELETE /api/v1/pause"},
		{[]string{"candidates", "upload", file, "--actor", "test-actor"}, "POST /api/v1/candidates?actor=test-actor", "POST /api/v1/candidates"},
		{[]string{"report"}, "GET /api/v1/report/recovery?window=168h0m0s", "GET /api/v1/report/recovery"},
		{[]string{"health", "--node", "n1"}, "GET /api/v1/accelerator-health?node=n1", "GET /api/v1/accelerator-health"},
		{[]string{"health", "n1"}, "GET /api/v1/accelerator-health?node=n1", "GET /api/v1/accelerator-health"},
		{[]string{"incidents", "--state", "open"}, "GET /api/v1/incidents?state=OPEN", "GET /api/v1/incidents"},
		{[]string{"incidents", "--state", "open", "--node", "n1"}, "GET /api/v1/incidents?node=n1&state=OPEN", "GET /api/v1/incidents"},
		{[]string{"incidents", "--kept-machines"}, "GET /api/v1/incidents?kept_machines=true", "GET /api/v1/incidents"},
		{[]string{"incidents", "impact", "inc-1", "--round", "2"}, "GET /api/v1/incidents/inc-1/impact-preview?round=2", "GET /api/v1/incidents/inc-1/impact-preview"},
		{[]string{"runtime-contracts", "coverage", "--vendor", "nvidia"}, "GET /api/v1/runtime-contracts/coverage?vendor=nvidia", "GET /api/v1/runtime-contracts/coverage"},
		{[]string{"runtime-contracts", "coverage", "n1", "--vendor", "nvidia"}, "GET /api/v1/nodes/n1/runtime-contract?vendor=nvidia", "GET /api/v1/nodes/n1/runtime-contract"},
		{[]string{"audit-events", "--actor", "test-actor"}, "GET /api/v1/audit-events?actor=test-actor", "GET /api/v1/audit-events"},
		{[]string{"runtime-qualifications", "list", "--state", "Observing"}, "GET /api/v1/runtime-contract-qualifications?state=Observing", "GET /api/v1/runtime-contract-qualifications"},
		{[]string{"runtime-qualifications", "list", "--tenant", "t1", "--cluster", "c1"}, "GET /api/v1/runtime-contract-qualifications?cluster=c1&tenant=t1", "GET /api/v1/runtime-contract-qualifications"},
		{[]string{"runtime-contracts", "coverage", "--vendor", "nvidia", "--tenant", "t1", "--cluster", "c1"}, "GET /api/v1/runtime-contracts/coverage?cluster=c1&tenant=t1&vendor=nvidia", "GET /api/v1/runtime-contracts/coverage"},
		{[]string{"audit-events", "--tenant", "t1", "--cluster", "c1", "--resource-id", "r1"}, "GET /api/v1/audit-events?cluster=c1&resource_id=r1&tenant=t1", "GET /api/v1/audit-events"},
		{[]string{"candidates", "upload", file, "--actor", "test-actor", "--tenant", "t1", "--cluster", "c1"}, "POST /api/v1/candidates?actor=test-actor&cluster=c1&tenant=t1", "POST /api/v1/candidates"},
		{[]string{"readiness"}, "GET /api/v1/readiness?limit=500", "GET /api/v1/readiness"},
		{[]string{"candidates", "list"}, "GET /api/v1/candidates?limit=500", "GET /api/v1/candidates"},
		{[]string{"health-check", "list"}, "GET /api/v1/health-checks?limit=500", "GET /api/v1/health-checks"},
		{[]string{"simulate", "list"}, "GET /api/v1/simulations?limit=500", "GET /api/v1/simulations"},
		{[]string{"autonomy", "list"}, "GET /api/v1/autonomy/plans?limit=500", "GET /api/v1/autonomy/plans"},
	} {
		for _, answer := range []struct {
			code int
			body string
			want string
		}{
			{http.StatusConflict, "conflict", ": 409 Conflict: conflict"},
			{http.StatusInternalServerError, "boom", ": 500 Internal Server Error: boom"},
		} {
			name := strings.ReplaceAll(strings.Join(tc.args, " "), file, "FILE") + " " + http.StatusText(answer.code)
			t.Run(name, func(t *testing.T) {
				server, requests := queryServer(t, func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, answer.body, answer.code)
				})
				err := runAgainst(t, server.URL, tc.args...)
				if err == nil || err.Error() != tc.line+answer.want {
					t.Fatalf("error %v, want %q", err, tc.line+answer.want)
				}
				if got := requests(); len(got) != 1 || got[0] != tc.request {
					t.Fatalf("requests %q, want [%q]", got, tc.request)
				}
			})
		}
	}
}

// A refusal on a later page names the path without the cursor.
func TestErrorLineOfALaterPageNamesThePathWithoutTheQuery(t *testing.T) {
	server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			_, _ = io.WriteString(w, `{"items":[],"next_cursor":"c2"}`)
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	err := runAgainst(t, server.URL, "readiness")
	if want := "GET /api/v1/readiness: 500 Internal Server Error: boom"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	want := []string{"GET /api/v1/readiness?limit=500", "GET /api/v1/readiness?cursor=c2&limit=500"}
	if got := requests(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests %q, want %q", got, want)
	}
}

// A refusal for an incident in a final state names the path without the
// query as well.
func TestTerminalIncidentLineNamesThePathWithoutTheQuery(t *testing.T) {
	server, requests := queryServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Incident-Terminal-State", "RESOLVED")
		http.Error(w, "conflict", http.StatusConflict)
	})
	err := runAgainst(t, server.URL, "incidents", "impact", "inc-1", "--round", "2")
	if want := "GET /api/v1/incidents/inc-1/impact-preview: 409 Conflict"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	if got := requests(); len(got) != 1 || got[0] != "GET /api/v1/incidents/inc-1/impact-preview?round=2" {
		t.Fatalf("requests %q", got)
	}
}

// approve --round names the preview it could not read without the round.
func TestApproveRoundNamesThePreviewWithoutTheQuery(t *testing.T) {
	server, requests := queryServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	err := runAgainst(t, server.URL, "approve", "inc-1", "--round", "2")
	want := "could not read the impact preview of round 2 of inc-1, so the approval was not sent: GET /api/v1/incidents/inc-1/impact-preview: 500 Internal Server Error: boom\n" +
		"Try again, or read the preview with kubeneuronctl --server " + server.URL + " incidents impact inc-1 --round 2 and approve with its --impact-digest"
	if err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	if got := requests(); len(got) != 1 || got[0] != "GET /api/v1/incidents/inc-1/impact-preview?round=2" {
		t.Fatalf("requests %q", got)
	}
}

// A request that got no answer names its URL without the query: in the
// cause of a refused connection, and in an error that is not explained.
func TestTransportErrorsNameTheURLWithoutTheQuery(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := "http://" + listener.Addr().String()
		_ = listener.Close()
		err = runAgainst(t, server, "resume", "--actor", "test-actor")
		var explained *connectError
		if !errors.As(err, &explained) {
			t.Fatalf("error %v is not explained", err)
		}
		if want := `Delete "` + server + `/api/v1/pause": dial tcp `; !strings.HasPrefix(explained.cause, want) {
			t.Fatalf("cause %q, want it to start with %q", explained.cause, want)
		}
	})
	for _, credentials := range []bool{false, true} {
		t.Run("closed without an answer, credentials "+map[bool]string{false: "absent", true: "given"}[credentials], func(t *testing.T) {
			server, requests := queryServer(t, func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			})
			address := server.URL
			if credentials {
				address = strings.Replace(server.URL, "http://", "http://user:secret@", 1)
			}
			err := runAgainst(t, address, "resume", "--actor", "test-actor")
			if want := `Delete "` + server.URL + `/api/v1/pause": EOF`; err == nil || err.Error() != want {
				t.Fatalf("error %v, want %q", err, want)
			}
			var urlErr *url.Error
			if !errors.As(err, &urlErr) || !errors.Is(err, io.EOF) {
				t.Fatalf("error %#v lost its type or cause", err)
			}
			for _, request := range requests() {
				if request != "DELETE /api/v1/pause?actor=test-actor" {
					t.Fatalf("request %q", request)
				}
			}
		})
	}
}

func TestWithoutQuery(t *testing.T) {
	for in, want := range map[string]string{
		"/api/v1/pause?actor=test-actor":         "/api/v1/pause",
		"/api/v1/pause":                          "/api/v1/pause",
		"/api/v1/pause?":                         "/api/v1/pause",
		"http://host/api/v1/incidents?a=1&b=2?c": "http://host/api/v1/incidents",
	} {
		if got := withoutQuery(in); got != want {
			t.Errorf("withoutQuery(%q) = %q, want %q", in, got, want)
		}
	}
}
