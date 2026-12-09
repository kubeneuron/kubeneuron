// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A transport error named without its query keeps everything a caller can
// inspect: its type, its cause, whether it timed out, and the explanation
// chosen for it. Only the query leaves the text.
func TestTransportErrorsKeepTheirCauseWithoutTheQuery(t *testing.T) {
	const query = "?actor=test-actor"
	hangup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	defer hangup.Close()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	untrusted := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	untrusted.Config.ErrorLog = log.New(io.Discard, "", 0)
	untrusted.StartTLS()
	defer untrusted.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + listener.Addr().String()
	_ = listener.Close()

	for _, tc := range []struct {
		name    string
		base    string
		timeout time.Duration
		// explained is the start of the explanation, or "" for an error
		// returned as it is.
		explained string
	}{
		{name: "closed without an answer", base: hangup.URL},
		{name: "timed out", base: slow.URL, timeout: 50 * time.Millisecond},
		{name: "refused", base: refused, explained: "Cannot reach the controller at " + refused + ". "},
		{name: "unknown authority", base: untrusted.URL, explained: "The controller's certificate is signed by a CA this computer does not trust."},
		{name: "plain HTTP answer", base: strings.Replace(plain.URL, "http://", "https://", 1), explained: "The controller answered over plain HTTP."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodDelete, tc.base+"/api/v1/pause"+query, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, raw := (&http.Client{Timeout: tc.timeout}).Do(req)
			if raw == nil {
				_ = resp.Body.Close()
				t.Fatal("the request got an answer")
			}
			if !strings.Contains(raw.Error(), query) {
				t.Fatalf("raw error %q does not name the query", raw)
			}
			got := explainTransport(tc.base, "kubeneuronctl resume", raw)
			wantText := strings.Replace(raw.Error(), query, "", 1)

			var explained *connectError
			if tc.explained != "" {
				if !errors.As(got, &explained) || !strings.HasPrefix(explained.message, tc.explained) {
					t.Fatalf("error %q, want an explanation that starts with %q", got, tc.explained)
				}
				if explained.cause != wantText {
					t.Fatalf("cause %q, want %q", explained.cause, wantText)
				}
				return
			}
			if errors.As(got, &explained) {
				t.Fatalf("error %q was explained", got)
			}
			if got.Error() != wantText {
				t.Fatalf("error %q, want %q", got, wantText)
			}
			var gotURL, rawURL *url.Error
			if !errors.As(got, &gotURL) || !errors.As(raw, &rawURL) || gotURL.Op != rawURL.Op || gotURL.Err != rawURL.Err {
				t.Fatalf("error %#v does not wrap the cause of %#v", got, raw)
			}
			for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, context.DeadlineExceeded, os.ErrDeadlineExceeded, syscall.ECONNREFUSED, syscall.ECONNRESET} {
				if errors.Is(got, target) != errors.Is(raw, target) {
					t.Errorf("errors.Is(%v) = %v, before the cut %v", target, errors.Is(got, target), errors.Is(raw, target))
				}
			}
			var gotNet, rawNet net.Error
			if errors.As(got, &gotNet) != errors.As(raw, &rawNet) || gotNet.Timeout() != rawNet.Timeout() {
				t.Errorf("net.Error with Timeout %v, before the cut %v", gotNet != nil && gotNet.Timeout(), rawNet != nil && rawNet.Timeout())
			}
			var gotOp, rawOp *net.OpError
			var gotAuthority, rawAuthority x509.UnknownAuthorityError
			if errors.As(got, &gotOp) != errors.As(raw, &rawOp) || errors.As(got, &gotAuthority) != errors.As(raw, &rawAuthority) {
				t.Errorf("error %#v does not match the types of %#v", got, raw)
			}
			if tc.timeout > 0 && !gotNet.Timeout() {
				t.Errorf("error %q is not a timeout", got)
			}
		})
	}
}

// The 404s that --round can meet are told apart as before: a handler's 404
// leads to the guidance, the mux's 404 to an older controller. The query is
// gone from the text these start from, so this checks that nothing relied
// on it.
func TestRoundNotFoundPathsAreToldApartWithoutTheQuery(t *testing.T) {
	const handler404, mux404 = "handler", "mux"
	for _, tc := range []struct {
		name     string
		args     []string
		preview  string // which 404 the preview read gets
		incident string // answer to GET /api/v1/incidents/inc-1: "" for a 404
		out      string
		err      string
	}{
		{
			name: "impact of an unknown incident", args: []string{"incidents", "impact", "inc-1", "--round", "2"}, preview: handler404,
			err: "No incident inc-1. To list incidents, run: kubeneuronctl --server SERVER incidents",
		},
		{
			name: "impact of a round without a preview", args: []string{"incidents", "impact", "inc-1", "--round", "2"}, preview: handler404,
			incident: `{"incident":{"id":"inc-1","approval_epoch":3}}`,
			err:      "No impact preview is recorded for round 2 of incident inc-1: either the preview is turned off or the incident has no such round. To see its rounds, run: kubeneuronctl --server SERVER incidents show inc-1",
		},
		{
			name: "impact on an older controller", args: []string{"incidents", "impact", "inc-1", "--round", "2"}, preview: mux404,
			err: "This controller does not support kubeneuronctl incidents impact; it is from an older release. Upgrade the controller, or use the kubeneuronctl of the controller's release\ncause: 404 Not Found: 404 page not found",
		},
		{
			name: "approve a round without a preview", args: []string{"approve", "inc-1", "--round", "2"}, preview: handler404,
			out: "Approving without an impact digest: round 2 has no impact preview.\napprove: inc-1\nApproval recorded. The controller will check the step again before it runs it.\n",
		},
		{
			name: "approve on a controller without the preview route", args: []string{"approve", "inc-1", "--round", "2"}, preview: mux404,
			out: "Approving without an impact digest: this controller has no impact preview route.\napprove: inc-1\nApproval recorded. The controller will check the step again before it runs it.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, requests := queryServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/incidents/inc-1/impact-preview" && tc.preview == mux404:
					http.NotFound(w, r)
				case r.URL.Path == "/api/v1/incidents/inc-1" && tc.incident != "":
					_, _ = io.WriteString(w, tc.incident)
				case r.Method == http.MethodPost:
					_, _ = io.WriteString(w, `{}`)
				default:
					http.Error(w, "incident not found", http.StatusNotFound)
				}
			})
			out, err := runRoot(t, append([]string{"--server", server.URL, "--token", "test-token"}, tc.args...)...)
			gotErr := ""
			if err != nil {
				gotErr = strings.ReplaceAll(err.Error(), server.URL, "SERVER")
			}
			if out != tc.out || gotErr != tc.err {
				t.Fatalf("output %q, error %q; want %q, %q", out, gotErr, tc.out, tc.err)
			}
			if got := requests(); len(got) == 0 || got[0] != "GET /api/v1/incidents/inc-1/impact-preview?round=2" {
				t.Fatalf("requests %q", got)
			}
		})
	}
}
