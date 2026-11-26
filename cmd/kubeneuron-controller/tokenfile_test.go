// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// The operator always passes the webhook token flag, but the Secret's
// "token" key is optional: a missing file must not stop the controller.
func TestReadOptionalTokenFile(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "token")
	if err := os.WriteFile(present, []byte("secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if token, err := readOptionalTokenFile(present); err != nil || token != "secret-value" {
		t.Fatalf("present file = %q, %v; want the trimmed token", token, err)
	}
	if token, err := readOptionalTokenFile(filepath.Join(dir, "missing")); err != nil || token != "" {
		t.Fatalf("missing file = %q, %v; want no token and no error", token, err)
	}
	if _, err := readOptionalTokenFile(empty); err == nil {
		t.Fatal("empty file: want an error, as for every other token file")
	}
}

// The operator mounts the whole webhook Secret in one directory and passes
// its "url" and "token" files; the notifier built from them sends the token.
func TestWebhookNotifierFromTheMountedSecret(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keys  map[string]string
		want  string
		start bool
	}{
		{name: "with token", keys: map[string]string{"token": "hook-token\n"}, want: "Bearer hook-token", start: true},
		{name: "without token", keys: map[string]string{}, want: "", start: true},
		{name: "empty token", keys: map[string]string{"token": ""}, start: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := "unset"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
			}))
			defer server.Close()
			dir := t.TempDir()
			tc.keys["url"] = server.URL + "\n"
			for key, value := range tc.keys {
				if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			n, err := newWebhookNotifier(filepath.Join(dir, "url"), filepath.Join(dir, "token"))
			if !tc.start {
				if err == nil {
					t.Fatal("empty token key: want a startup error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := n.Notify(context.Background(), notify.NotifyEvent{
				Kind: notify.EventNeedsHuman, Incident: &types.Incident{ID: "inc-1"},
			}); err != nil {
				t.Fatal(err)
			}
			if auth != tc.want {
				t.Fatalf("Authorization = %q, want %q", auth, tc.want)
			}
		})
	}
}
