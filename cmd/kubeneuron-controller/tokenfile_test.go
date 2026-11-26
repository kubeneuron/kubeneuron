// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

			n, err := newWebhookNotifier(filepath.Join(dir, "url"), filepath.Join(dir, "token"), slog.New(slog.DiscardHandler))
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

// A key changed in the mounted Secret is used by the next delivery, without
// a restart: a new URL and token, then the token key removed, then emptied
// mid-rotation, which keeps the last good token.
func TestWebhookNotifierReadsTheSecretAgain(t *testing.T) {
	ttl := tokenFileTTL
	tokenFileTTL = 0
	t.Cleanup(func() { tokenFileTTL = ttl })

	type delivery struct{ path, auth string }
	var got []delivery
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, delivery{r.URL.Path, r.Header.Get("Authorization")})
	}))
	defer server.Close()
	dir := t.TempDir()
	write := func(key, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, key), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("url", server.URL+"/a\n")
	write("token", "first\n")
	var logs bytes.Buffer
	n, err := newWebhookNotifier(filepath.Join(dir, "url"), filepath.Join(dir, "token"), slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	send := func() {
		t.Helper()
		if err := n.Notify(context.Background(), notify.NotifyEvent{
			Kind: notify.EventNeedsHuman, Incident: &types.Incident{ID: "inc-1"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	send()
	write("url", server.URL+"/b\n")
	write("token", "second\n")
	send()
	if err := os.Remove(filepath.Join(dir, "token")); err != nil {
		t.Fatal(err)
	}
	send()
	write("token", "third\n")
	send()
	write("token", "")
	send()

	want := []delivery{
		{"/a", "Bearer first"},
		{"/b", "Bearer second"},
		{"/b", ""},
		{"/b", "Bearer third"},
		{"/b", "Bearer third"},
	}
	// The warning names the Secret and the key, never a value.
	if !strings.Contains(logs.String(), `msg="notification Secret key cannot be read; keeping the value read before" secret=spec.notifications.webhook key=token`) {
		t.Fatalf("no warning naming the Secret and the key for the emptied token:\n%s", logs.String())
	}
	for _, value := range []string{"first", "second", "third"} {
		if strings.Contains(logs.String(), value) {
			t.Fatalf("the log carries the token %q:\n%s", value, logs.String())
		}
	}
	if len(got) != len(want) {
		t.Fatalf("deliveries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("delivery %d = %v, want %v (all: %v)", i, got[i], want[i], got)
		}
	}
}
