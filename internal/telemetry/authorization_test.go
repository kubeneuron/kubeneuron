// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The value of the collector Secret is the whole Authorization header. The
// operator passes it in AuthorizationEnv, and a collector must receive it as
// written: not cut at a comma, not percent-decoded, not dropped.
func TestAuthorizationIsSentAsWritten(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"plain", "Bearer canary", "Bearer canary"},
		{"comma", "Bearer canary-1,canary-2", "Bearer canary-1,canary-2"},
		{"comma and equals sign", "Digest user=canary-1,x=canary-2", "Digest user=canary-1,x=canary-2"},
		{"valid percent escape", "Bearer canary%2Fcanary", "Bearer canary%2Fcanary"},
		{"bad percent escape", "Bearer canary%ZZcanary", "Bearer canary%ZZcanary"},
		{"base64 padding", "Basic Y2FuYXJ5OmNhbmFyeQ==", "Basic Y2FuYXJ5OmNhbmFyeQ=="},
		{"tab inside", "Bearer\tcanary", "Bearer\tcanary"},
		// White space around a header value is not part of it (RFC 9110,
		// 5.5), and a Secret made from a file often ends in a newline.
		{"space around", "  Bearer canary \n", "Bearer canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan []string, 16)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case got <- r.Header.Values("Authorization"):
				default:
				}
			}))
			defer srv.Close()
			fastExport(t, srv.URL)
			t.Setenv(AuthorizationEnv, tc.value)
			t.Setenv(headersEnv, "Authorization="+tc.value) // As the operator sets both.
			reg := testRegistry()
			stop := Start(t.Context(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg})
			defer func() { _ = stop(t.Context()) }()
			select {
			case h := <-got:
				if len(h) != 1 || h[0] != tc.want {
					t.Errorf("Authorization = %q, want %q", h, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no OTLP export arrived")
			}
		})
	}
}

// A credential that is configured but cannot be a header stops the export at
// start, before anything is sent, with a line that names the variable and does
// not quote the value.
func TestUnusableAuthorizationStopsTheExport(t *testing.T) {
	for _, tc := range []struct{ name, value, why string }{
		{"empty", "", "is empty or has only white space"},
		{"only white space", " \t\r\n", "is empty or has only white space"},
		{"line break inside", "Bearer canary\ncanary", "has a control character"},
		{"carriage return inside", "Bearer canary\rcanary", "has a control character"},
		{"last control character before the space", "Bearer canary\x1fcanary", "has a control character"},
		{"DEL inside", "Bearer canary\x7fcanary", "has a control character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
			defer srv.Close()
			fastExport(t, srv.URL)
			t.Setenv(AuthorizationEnv, tc.value)
			t.Setenv(headersEnv, "Authorization="+tc.value) // As the operator sets both.
			var log bytes.Buffer
			reg := testRegistry()
			stop := Start(t.Context(), Options{Gatherer: reg, Registerer: reg, Log: slog.New(slog.NewTextHandler(&log, nil))})
			// Stopping sends the last batch when the export is on.
			if err := stop(t.Context()); err != nil {
				t.Error(err)
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("the collector received %d requests, want none", n)
			}
			if !strings.Contains(log.String(), "OTLP metrics export disabled: could not start") ||
				!strings.Contains(log.String(), AuthorizationEnv+" "+tc.why) {
				t.Errorf("the log does not say why export is off: %s", log.String())
			}
			if strings.Contains(log.String(), "canary") {
				t.Errorf("the log quotes the credential: %s", log.String())
			}
		})
	}
}

// Without a configured credential the standard variable stays in force: the
// operator's own export takes its headers from there.
func TestStandardHeadersApplyWithoutAuthorization(t *testing.T) {
	got := make(chan string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.Header.Get("Authorization"):
		default:
		}
	}))
	defer srv.Close()
	fastExport(t, srv.URL)
	t.Setenv(headersEnv, "Authorization=Bearer canary%2C1")
	reg := testRegistry()
	stop := Start(t.Context(), Options{Gatherer: reg, Registerer: reg})
	defer func() { _ = stop(t.Context()) }()
	select {
	case h := <-got:
		if h != "Bearer canary,1" {
			t.Errorf("Authorization = %q, want the decoded standard header", h)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no OTLP export arrived")
	}
}
