// SPDX-License-Identifier: Apache-2.0

// Package pair carries client connections from a PostgreSQL standby
// controller to the elected leader.
package pair

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// signature opens every PROXY protocol version 2 header.
var signature = []byte("\r\n\r\n\x00\r\nQUIT\n")

const (
	headerFixedLength = 16
	commandProxy      = 0x21 // version 2, PROXY
	commandLocal      = 0x20 // version 2, LOCAL: the standby's health check
	familyUnspec      = 0x00
	familyTCP4        = 0x11
	familyTCP6        = 0x21
	addressLengthTCP4 = 12
	addressLengthTCP6 = 36
	// maxAddressBlock bounds what a peer can make the reader allocate. The
	// standby sends no TLVs; room for a few is left so a header from a
	// newer peer still parses.
	maxAddressBlock = 256
)

// Header is the part of a PROXY version 2 header the leader acts on: who the
// client is and which public listener it connected to on the standby.
type Header struct {
	Source      netip.AddrPort
	Destination netip.AddrPort
	// Local marks a LOCAL header: the standby checks its path to the
	// leader and carries no client.
	Local bool
}

// ErrMalformedHeader reports bytes that are not a PROXY version 2 header the
// leader accepts. The connection is closed; nothing after it is read.
var ErrMalformedHeader = errors.New("malformed PROXY protocol header")

// WriteHeader writes h as a PROXY version 2 header for a TCP connection.
// Both addresses must be of the same family.
func WriteHeader(w io.Writer, h Header) error {
	source, destination := h.Source.Addr().Unmap(), h.Destination.Addr().Unmap()
	var block []byte
	var family byte
	switch {
	case source.Is4() && destination.Is4():
		family = familyTCP4
		block = make([]byte, 0, addressLengthTCP4)
	case source.Is6() && destination.Is6():
		family = familyTCP6
		block = make([]byte, 0, addressLengthTCP6)
	default:
		return fmt.Errorf("pair: PROXY header needs two addresses of one family, got %s and %s", h.Source, h.Destination)
	}
	block = append(block, source.AsSlice()...)
	block = append(block, destination.AsSlice()...)
	block = binary.BigEndian.AppendUint16(block, h.Source.Port())
	block = binary.BigEndian.AppendUint16(block, h.Destination.Port())

	out := make([]byte, 0, headerFixedLength+len(block))
	out = append(out, signature...)
	out = append(out, commandProxy, family)
	out = binary.BigEndian.AppendUint16(out, uint16(len(block)))
	out = append(out, block...)
	_, err := w.Write(out)
	return err
}

// WriteLocalHeader writes a PROXY version 2 LOCAL header, which carries no
// addresses.
func WriteLocalHeader(w io.Writer) error {
	out := append(append([]byte{}, signature...), commandLocal, familyUnspec, 0, 0)
	_, err := w.Write(out)
	return err
}

// ReadHeader reads one PROXY version 2 header from r and nothing more, so the
// client's own bytes that follow stay unread. It accepts the PROXY command
// over TCP and the LOCAL command, whose address block it skips: version 1,
// UDP and UNIX headers are refused.
func ReadHeader(r io.Reader) (Header, error) {
	fixed := make([]byte, headerFixedLength)
	if _, err := io.ReadFull(r, fixed); err != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrMalformedHeader, err)
	}
	if !bytes.Equal(fixed[:len(signature)], signature) {
		return Header{}, fmt.Errorf("%w: no version 2 signature", ErrMalformedHeader)
	}
	if fixed[12] != commandProxy && fixed[12] != commandLocal {
		return Header{}, fmt.Errorf("%w: version and command byte %#x, want %#x or %#x", ErrMalformedHeader, fixed[12], commandProxy, commandLocal)
	}
	length := int(binary.BigEndian.Uint16(fixed[14:]))
	if length > maxAddressBlock {
		return Header{}, fmt.Errorf("%w: address block of %d bytes", ErrMalformedHeader, length)
	}
	if fixed[12] == commandLocal {
		if _, err := io.ReadFull(r, make([]byte, length)); err != nil {
			return Header{}, fmt.Errorf("%w: %v", ErrMalformedHeader, err)
		}
		return Header{Local: true}, nil
	}
	var want int
	switch fixed[13] {
	case familyTCP4:
		want = addressLengthTCP4
	case familyTCP6:
		want = addressLengthTCP6
	default:
		return Header{}, fmt.Errorf("%w: family and protocol byte %#x is not TCP over IPv4 or IPv6", ErrMalformedHeader, fixed[13])
	}
	if length < want {
		return Header{}, fmt.Errorf("%w: address block of %d bytes, want at least %d", ErrMalformedHeader, length, want)
	}
	block := make([]byte, length)
	if _, err := io.ReadFull(r, block); err != nil {
		return Header{}, fmt.Errorf("%w: %v", ErrMalformedHeader, err)
	}
	size := (want - 4) / 2
	source, _ := netip.AddrFromSlice(block[:size])
	destination, _ := netip.AddrFromSlice(block[size : 2*size])
	ports := block[2*size:]
	return Header{
		Source:      netip.AddrPortFrom(source, binary.BigEndian.Uint16(ports[:2])),
		Destination: netip.AddrPortFrom(destination, binary.BigEndian.Uint16(ports[2:4])),
	}, nil
}
