// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"context"
	"net"
	"testing"
	"time"
)

// The scheme of the endpoint decides whether the connection uses TLS;
// OTEL_EXPORTER_OTLP_INSECURE does not override it.
func TestEndpointSchemeDecidesTLS(t *testing.T) {
	const tlsHandshake = 0x16 // The first byte of a TLS connection.
	for _, tc := range []struct {
		name, scheme, insecure string
		tls                    bool
	}{
		{"https with insecure true", "https", "true", true},
		{"http with insecure false", "http", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			first := make(chan byte, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				b := make([]byte, 1)
				if _, err := conn.Read(b); err == nil {
					first <- b[0]
				}
			}()
			fastExport(t, tc.scheme+"://"+listener.Addr().String())
			t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", tc.insecure)
			reg := testRegistry()
			stop := Start(t.Context(), Options{ServiceName: "kubeneuron-test", Gatherer: reg, Registerer: reg})
			defer func() {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_ = stop(ctx) // The listener speaks no OTLP: do not wait for a flush.
			}()
			select {
			case b := <-first:
				if got := b == tlsHandshake; got != tc.tls {
					t.Errorf("TLS = %v, want %v (first byte %#x)", got, tc.tls, b)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the exporter did not connect")
			}
		})
	}
}
