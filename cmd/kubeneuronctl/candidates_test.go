// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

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
