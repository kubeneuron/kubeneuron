// SPDX-License-Identifier: Apache-2.0

package serverlog

import "testing"

func TestRemoveAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"http: TLS handshake error from 192.0.2.7:51234: EOF":                                                           "http: TLS handshake error from [address removed]: EOF",
		"http: TLS handshake error from [2001:db8::7]:51234: EOF":                                                       "http: TLS handshake error from [address removed]: EOF",
		"http: TLS handshake error from [fe80::1%eth0]:51234: EOF":                                                      "http: TLS handshake error from [address removed]: EOF",
		"http: TLS handshake error from 192.0.2.7:5: read tcp 198.51.100.1:8443->192.0.2.7:5: connection reset by peer": "http: TLS handshake error from [address removed]: read tcp [address removed]->[address removed]: connection reset by peer",
		"http: panic serving [::1]:80: lookup 2001:db8::7: failed":                                                      "http: panic serving [address removed]: lookup [address removed]: failed",
		"dial addr:2001:db8::7: refused":                                                                                "dial addr:[address removed]: refused",
		"dial deadbeef:2001:db8::7: refused":                                                                            "dial deadbeef:[address removed]: refused",
		"panic at 10:20:30 in server.go:733 +0x1b":                                                                      "panic at 10:20:30 in server.go:733 +0x1b",
	} {
		if got := removeAddresses(in); got != want {
			t.Errorf("removeAddresses(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
