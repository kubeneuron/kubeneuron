// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

// A writer's name and an audit search value use separate headers.
func checkActorHeaders(t *testing.T, r *http.Request, writer, filter string) {
	t.Helper()
	for name, value := range map[string]string{"X-KubeNeuron-Actor": writer, "X-KubeNeuron-Audit-Actor": filter} {
		var want []string
		if value != "" {
			want = []string{value}
		}
		if got := r.Header.Values(name); !slices.Equal(got, want) {
			t.Errorf("%s on %s %s = %q, want %q", name, r.Method, r.URL.Path, got, want)
		}
	}
}

// A resume sends its actor in a header: the request line, which a proxy or
// an ingress in front of the controller may log, carries no name, and the
// DELETE carries no body, which some proxies drop.
func TestResumeSendsTheActorInAHeader(t *testing.T) {
	t.Setenv("USER", "test-actor")
	for _, tc := range []struct {
		args   []string
		header string
	}{
		{[]string{"resume"}, "test-actor"},
		{[]string{"resume", "--actor", "Ann Lee/ops"}, "Ann%20Lee%2Fops"},
	} {
		var lines []string
		var header string
		var body []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ = io.ReadAll(r.Body)
			lines, header = append(lines, r.Method+" "+r.URL.RequestURI()), r.Header.Get(httpapi.ActorHeader)
			w.WriteHeader(http.StatusNoContent)
		}))
		out, err := runRoot(t, append([]string{"--server", server.URL, "--token", "test-token"}, tc.args...)...)
		server.Close()
		if err != nil || out != "automation resumed\n" {
			t.Fatalf("%v: out %q err %v", tc.args, out, err)
		}
		if !reflect.DeepEqual(lines, []string{"DELETE /api/v1/pause"}) || header != tc.header || len(body) != 0 {
			t.Fatalf("%v: requests %q header %q body %q, want one DELETE /api/v1/pause with header %q and no body", tc.args, lines, header, body, tc.header)
		}
	}
}

// A controller from before the header answers a resume without a query actor
// as rc.1 and rc.2 do; the resume is sent once more with the actor in the
// query, and only then.
func TestResumeRetriesWithTheQueryForAnOlderController(t *testing.T) {
	t.Setenv("USER", "test-actor")
	var lines []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines = append(lines, r.Method+" "+r.URL.RequestURI())
		if r.URL.Query().Get("actor") == "" {
			checkActorHeaders(t, r, "Ann%20Lee%2Fops", "")
			http.Error(w, "actor is required with the static operator token", http.StatusBadRequest)
			return
		}
		checkActorHeaders(t, r, "", "")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	out, err := runRoot(t, "--server", server.URL, "--token", "test-token", "resume", "--actor", "Ann Lee/ops")
	if err != nil || out != "automation resumed\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	if want := []string{"DELETE /api/v1/pause", "DELETE /api/v1/pause?actor=Ann+Lee%2Fops"}; !reflect.DeepEqual(lines, want) {
		t.Fatalf("requests %q, want %q", lines, want)
	}
}

// Only the complete, unmarked reply from the older controller allows the
// name in the URL. Even two such replies must not cause a third request.
func TestResumeAndUploadRetryOnlyTheOlderActorRefusalOnce(t *testing.T) {
	t.Setenv("USER", "test-actor")
	const refusal = "actor is required with the static operator token\n"
	for _, command := range []struct {
		args []string
		line string
	}{
		{[]string{"resume"}, "DELETE /api/v1/pause"},
		{[]string{"candidates", "upload", "testdata/candidate-v1-get.json"}, "POST /api/v1/candidates"},
	} {
		for _, answer := range []struct {
			name string
			code int
			body string
		}{
			{"invalid header", 400, httpapi.ActorHeader + " is not path-escaped\n"},
			{"extra text", 400, refusal + "more"},
			{"trailing space", 400, refusal + " "},
			{"no newline", 400, strings.TrimSpace(refusal)},
			{"wrong status", 409, refusal},
			{"marked", 400, refusal},
			{"empty marker", 400, refusal},
			{"truncated", 400, refusal},
			{"after redirect", 400, refusal},
			{"refused twice", 400, refusal},
		} {
			t.Run(command.args[0]+"/"+answer.name, func(t *testing.T) {
				var calls atomic.Int32
				server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) > 2 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					switch answer.name {
					case "marked":
						w.Header().Set("KubeNeuron-Error", "v1")
					case "empty marker":
						w.Header().Set("KubeNeuron-Error", "")
					case "truncated":
						w.Header().Set("Content-Length", strconv.Itoa(len(answer.body)+1))
					case "after redirect":
						if r.URL.Path != "/moved" {
							http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
							return
						}
					}
					w.WriteHeader(answer.code)
					_, _ = io.WriteString(w, answer.body)
				})
				err := runAgainst(t, server.URL, command.args...)
				if err == nil || !strings.Contains(err.Error(), strings.TrimSpace(answer.body)) || strings.Contains(err.Error(), "test-actor") {
					t.Fatalf("unexpected error %v", err)
				}
				want := []string{command.line}
				switch answer.name {
				case "refused twice":
					want = append(want, command.line+"?actor=test-actor")
				case "after redirect":
					want = append(want, strings.Fields(command.line)[0]+" /moved")
				}
				if got := requests(); !reflect.DeepEqual(got, want) {
					t.Fatalf("requests %q, want %q", got, want)
				}
			})
		}
	}
}
