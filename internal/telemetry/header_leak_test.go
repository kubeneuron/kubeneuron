// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const headerLeakChild = "KUBENEURON_TEST_HEADER_LEAK_CHILD"

// The exporter reports a malformed header setting on the process's stderr.
// Such a setting usually holds a collector credential, so the report must
// name the variable and never quote it (GHSA-g3pw-h497-xqr9).
func TestMalformedHeadersAreReportedWithoutTheirValue(t *testing.T) {
	if os.Getenv(headerLeakChild) != "" {
		// The child process: its stderr is what a Pod's log would hold.
		reg := testRegistry()
		stop := Start(t.Context(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg,
			Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = stop(ctx) // Nothing listens; only the start-up report matters.
		return
	}
	for _, variable := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_METRICS_HEADERS"} {
		for _, tc := range []struct{ name, headers string }{
			{"comma in the credential", "Authorization=Bearer canary-first,canary-second"},
			{"bad percent escape", "Authorization=canary%ZZcanary"},
			{"bad header name", "canary name=canary-value"},
		} {
			t.Run(variable+"/"+tc.name, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()[:strings.Index(t.Name(), "/")]+"$")
				cmd.Env = append(os.Environ(), headerLeakChild+"=1",
					"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1", variable+"="+tc.headers)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("child: %v\n%s", err, out)
				}
				if !strings.Contains(string(out), "OTLP metrics export enabled") {
					t.Fatalf("the exporter did not start:\n%s", out)
				}
				if strings.Contains(string(out), "canary") {
					t.Errorf("the log quotes the header setting:\n%s", out)
				}
				if !strings.Contains(string(out), variable) {
					t.Errorf("the log does not name %s:\n%s", variable, out)
				}
			})
		}
	}
}

// The operator sets the standard variable next to AuthorizationEnv. A value
// that does not fit the format of the first is no error when the second
// carries it.
func TestAuthorizationIsNotReportedAsMalformed(t *testing.T) {
	const child = "KUBENEURON_TEST_AUTHORIZATION_CHILD"
	if os.Getenv(child) != "" {
		reg := testRegistry()
		stop := Start(t.Context(), Options{Gatherer: reg, Registerer: reg,
			Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_ = stop(ctx)
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), child+"=1", "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1",
		AuthorizationEnv+"=Bearer canary,canary%ZZ", headersEnv+"=Authorization=Bearer canary,canary%ZZ")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "OTLP metrics export enabled") {
		t.Fatalf("the exporter did not start:\n%s", out)
	}
	if strings.Contains(string(out), "canary") || strings.Contains(string(out), "parse headers") || strings.Contains(string(out), "escape header value") {
		t.Errorf("the log reports a usable credential:\n%s", out)
	}
}
