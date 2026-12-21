// SPDX-License-Identifier: Apache-2.0

// Package serverlog carries the lines Go's HTTP server writes on its own,
// such as a failed TLS handshake, into our log without the peer's address.
package serverlog

import (
	"log"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
)

const removed = "[address removed]"

var (
	// addressWithPort is an address the way net prints it: an IPv6 one in
	// brackets, either kind with its port if it has one.
	addressWithPort = regexp.MustCompile(`\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[^\]\s]+)?\](?::\d+)?|\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	// bareIPv6 only finds candidates; removeAddresses parses each one.
	bareIPv6 = regexp.MustCompile(`[0-9A-Fa-f]*:[0-9A-Fa-f]*:[0-9A-Fa-f:.]*`)
)

// New returns a logger for http.Server.ErrorLog that writes to l.
func New(l *slog.Logger) *log.Logger { return log.New(Writer{l}, "", 0) }

// Writer logs each write as one warning with every IP address removed.
type Writer struct{ Log *slog.Logger }

func (w Writer) Write(line []byte) (int, error) {
	w.Log.Warn(removeAddresses(strings.TrimRight(string(line), "\n")))
	return len(line), nil
}

func removeAddresses(line string) string {
	line = addressWithPort.ReplaceAllString(line, removed)
	return bareIPv6.ReplaceAllStringFunc(line, func(s string) string {
		// A word and a colon may come before the address, and punctuation
		// of the sentence after it.
		for start := 0; ; {
			for end := len(s); end > start; end-- {
				if _, err := netip.ParseAddr(s[start:end]); err == nil {
					return s[:start] + removed + s[end:]
				}
				if c := s[end-1]; c != ':' && c != '.' {
					break
				}
			}
			colon := strings.IndexByte(s[start:], ':')
			if colon < 0 {
				return s
			}
			start += colon + 1
		}
	})
}
