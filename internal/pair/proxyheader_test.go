// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"bytes"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestHeaderRoundTrip(t *testing.T) {
	for _, h := range []Header{
		{Source: netip.MustParseAddrPort("10.0.0.7:51234"), Destination: netip.MustParseAddrPort("10.0.1.9:8443")},
		{Source: netip.MustParseAddrPort("[fd00::7]:51234"), Destination: netip.MustParseAddrPort("[fd00::9]:8080")},
	} {
		var buf bytes.Buffer
		if err := WriteHeader(&buf, h); err != nil {
			t.Fatal(err)
		}
		buf.WriteString("GET / HTTP/1.1\r\n")
		got, err := ReadHeader(&buf)
		if err != nil {
			t.Fatalf("%v: %v", h, err)
		}
		if got != h {
			t.Fatalf("read %v, wrote %v", got, h)
		}
		if rest := buf.String(); rest != "GET / HTTP/1.1\r\n" {
			t.Fatalf("reader consumed client bytes: %q left", rest)
		}
	}
}

func TestWriteHeaderRefusesMixedFamilies(t *testing.T) {
	err := WriteHeader(&bytes.Buffer{}, Header{
		Source:      netip.MustParseAddrPort("10.0.0.7:1"),
		Destination: netip.MustParseAddrPort("[fd00::9]:8080"),
	})
	if err == nil {
		t.Fatal("mixed families written")
	}
}

func TestReadHeaderRefuses(t *testing.T) {
	valid := func() []byte {
		var buf bytes.Buffer
		if err := WriteHeader(&buf, Header{
			Source:      netip.MustParseAddrPort("10.0.0.7:51234"),
			Destination: netip.MustParseAddrPort("10.0.1.9:8443"),
		}); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	with := func(i int, b byte) []byte { h := valid(); h[i] = b; return h }
	for name, input := range map[string][]byte{
		"empty":                {},
		"version 1":            []byte("PROXY TCP4 10.0.0.7 10.0.1.9 51234 8443\r\n"),
		"plain HTTP":           []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
		"TLS client hello":     {0x16, 0x03, 0x01, 0x00, 0xa5, 0x01, 0x00, 0x00, 0xa1, 0x03, 0x03, 0, 0, 0, 0, 0},
		"truncated LOCAL":      append(with(12, 0x20)[:14], 0, 8),
		"version 3":            with(12, 0x31),
		"UDP over IPv4":        with(13, 0x12),
		"UNIX stream":          with(13, 0x31),
		"truncated fixed part": valid()[:10],
		"truncated addresses":  valid()[:20],
		"short address block":  with(15, 4),
		"oversized block":      append(with(14, 0x10), make([]byte, 0x1000)...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadHeader(bytes.NewReader(input))
			if !errors.Is(err, ErrMalformedHeader) {
				t.Fatalf("err = %v, want ErrMalformedHeader", err)
			}
		})
	}
}

func TestReadHeaderSkipsTLVs(t *testing.T) {
	var buf bytes.Buffer
	h := Header{Source: netip.MustParseAddrPort("10.0.0.7:51234"), Destination: netip.MustParseAddrPort("10.0.1.9:8443")}
	if err := WriteHeader(&buf, h); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	tlv := []byte{0x04, 0x00, 0x03, 'a', 'b', 'c'} // PP2_TYPE_NOOP
	raw[15] += byte(len(tlv))
	raw = append(raw, tlv...)
	raw = append(raw, []byte("rest")...)
	r := bytes.NewReader(raw)
	got, err := ReadHeader(r)
	if err != nil || got != h {
		t.Fatalf("got %v, %v", got, err)
	}
	var rest strings.Builder
	if _, err := r.WriteTo(&rest); err != nil || rest.String() != "rest" {
		t.Fatalf("rest %q, %v", rest.String(), err)
	}
}

func TestReadHeaderLocal(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteLocalHeader(&buf); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("rest")
	r := bytes.NewReader(buf.Bytes())
	got, err := ReadHeader(r)
	if err != nil || !got.Local || got.Source.IsValid() {
		t.Fatalf("got %+v, %v", got, err)
	}
	var rest strings.Builder
	if _, err := r.WriteTo(&rest); err != nil || rest.String() != "rest" {
		t.Fatalf("rest %q, %v", rest.String(), err)
	}
}
