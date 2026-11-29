// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
