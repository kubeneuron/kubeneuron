// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
)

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
			http.Error(w, "actor is required with the static operator token", http.StatusBadRequest)
			return
		}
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

// Any other refusal of the resume is not sent again.
func TestResumeDoesNotRetryAnotherRefusal(t *testing.T) {
	t.Setenv("USER", "test-actor")
	for _, answer := range []struct {
		code int
		body string
	}{
		{http.StatusBadRequest, httpapi.ActorHeader + " is not path-escaped"},
		{http.StatusBadRequest, "actor is required with the static operator token, and more"},
		{http.StatusConflict, "actor is required with the static operator token"},
	} {
		var lines []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lines = append(lines, r.Method+" "+r.URL.RequestURI())
			http.Error(w, answer.body, answer.code)
		}))
		_, err := runRoot(t, "--server", server.URL, "--token", "test-token", "resume")
		server.Close()
		if err == nil || !strings.Contains(err.Error(), answer.body) {
			t.Fatalf("%d %q: err %v", answer.code, answer.body, err)
		}
		if !reflect.DeepEqual(lines, []string{"DELETE /api/v1/pause"}) {
			t.Fatalf("%d %q: requests %q, want one without a query", answer.code, answer.body, lines)
		}
	}
}
