// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestCandidateUploadActor(t *testing.T) {
	t.Setenv("USER", "local user")
	const actor = "Å Lee/ops+50%"
	const expires = "2030-06-01T01:02:03+02:00"
	const path = "POST /api/v1/candidates"
	scope := "cluster=east&expires_at=" + url.QueryEscape(expires) + "&tenant=team"
	for _, tc := range []struct {
		name, file, payload, contentType, header string
		flags, want                              []string
	}{
		{"default", "in.json", "{\"name\":\"x\"}\n", "application/json", "local%20user", nil, []string{path}},
		{"older controller", "in.yaml", "name: x\n", "application/yaml", "%C3%85%20Lee%2Fops+50%25",
			[]string{"--actor", actor, "--tenant", "team", "--cluster", "east", "--expires-at", expires},
			[]string{path + "?" + scope, path + "?actor=" + url.QueryEscape(actor) + "&" + scope}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), tc.file)
			if err := os.WriteFile(file, []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var keys []string
			server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.payload || r.Header.Get("Content-Type") != tc.contentType {
					t.Errorf("content type %q, body %q, error %v", r.Header.Get("Content-Type"), body, err)
				}
				keys = append(keys, r.Header.Get("Idempotency-Key"))
				if len(keys) == 1 {
					checkActorHeaders(t, r, tc.header, "")
					if len(tc.want) == 2 {
						http.Error(w, "actor is required with the static operator token", http.StatusBadRequest)
						return
					}
				} else {
					checkActorHeaders(t, r, "", "")
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"cand-1"}`)
			})
			out, err := runRoot(t, append([]string{"--server", server.URL, "--token", "t", "candidates", "upload", file}, tc.flags...)...)
			server.Close()
			if err != nil || !strings.Contains(out, "cand-1") {
				t.Fatalf("output %q, error %v", out, err)
			}
			if got := requests(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("requests %q, want %q", got, tc.want)
			}
			if keys[0] == "" || keys[0] != keys[len(keys)-1] {
				t.Errorf("idempotency keys %q", keys)
			}
		})
	}
}

// A controller of an earlier release sends a candidate with the profiles
// and policies under their Go field names and the recovery settings under
// camelCase keys, as testdata/candidate-v1-get.json has them. Upload, show
// and revoke print the candidate as the controller sent it, so none of it
// is lost or renamed.
func TestCandidateCommandsPrintTheCandidateAsTheControllerSendsIt(t *testing.T) {
	sent, err := os.ReadFile(filepath.Join("testdata", "candidate-v1-get.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(sent, &want); err != nil {
		t.Fatal(err)
	}
	id, _ := want["id"].(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/candidates":
			w.WriteHeader(http.StatusCreated)
		case (r.Method == http.MethodGet || r.Method == http.MethodDelete) && r.URL.Path == "/api/v1/candidates/"+id:
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(sent)
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "candidate.yaml")
	if err := os.WriteFile(file, []byte("apiVersion: kubeneuron.io/v1alpha1\nkind: CandidateConfiguration\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"candidates", "upload", file, "--actor", "alice"},
		{"candidates", "show", id},
		{"candidates", "revoke", id, "--actor", "alice", "--reason", "superseded"},
	} {
		out, err := runRoot(t, append([]string{"--server", server.URL, "--token", "t"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%v prints no JSON: %v\n%s", args, err, out)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%v prints\n%s\nwant the candidate as sent\n%s", args, out, sent)
		}
	}
}

// The controller refuses a candidate file larger than one upload carries
// with 413, and kubeneuronctl prints its answer, which gives the limit.
func TestCandidateUploadOverTheLimitSaysWhy(t *testing.T) {
	server := fleetServer(t, 0)
	file := filepath.Join(t.TempDir(), "candidate.yaml")
	if err := os.WriteFile(file, bytes.Repeat([]byte("#"), 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := runCommandErr(t, server.URL, "candidates", "upload", file, "--actor", "alice")
	if err == nil || !strings.Contains(err.Error(), "413 Request Entity Too Large: candidate is too large: one upload carries at most 1048576 bytes") {
		t.Fatalf("candidates upload of a file over the limit: %v", err)
	}
}
