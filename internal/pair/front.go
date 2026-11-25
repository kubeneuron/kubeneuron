// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Front accepts one public port on either replica. While this replica leads,
// a connection goes to Local, which the port's server serves. On the standby
// it is carried to the leader's pair port, byte for byte: TLS, if the port
// speaks it, ends at the leader, and the leader sees the client's address.
type Front struct {
	Local   *Listener
	Leading func() bool
	// Leader returns the leader's pair address, or false while there is no
	// leader this replica can name.
	Leader func() (netip.AddrPort, bool)
	Dialer *Dialer
	Log    *slog.Logger

	slots chan struct{}
	once  sync.Once
}

// Serve accepts connections on l until it is closed.
func (f *Front) Serve(l net.Listener) error {
	f.once.Do(func() { f.slots = make(chan struct{}, MaxConnections) })
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		if f.Leading() {
			if !f.Local.deliver(conn) {
				_ = conn.Close()
			}
			continue
		}
		select {
		case f.slots <- struct{}{}:
		default:
			f.drop(conn, "connection limit reached", nil)
			continue
		}
		go func() {
			defer func() { <-f.slots }()
			f.carry(conn)
		}()
	}
}

func (f *Front) carry(conn net.Conn) {
	leader, ok := f.Leader()
	if !ok {
		f.drop(conn, "no leader to carry the connection to", nil)
		return
	}
	source, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		f.drop(conn, "client address is not an IP address", nil)
		return
	}
	destination, err := netip.ParseAddrPort(conn.LocalAddr().String())
	if err != nil {
		f.drop(conn, "local address is not an IP address", nil)
		return
	}
	upstream, err := f.Dialer.Dial(context.Background(), leader, Header{Source: source, Destination: destination})
	if err != nil {
		f.drop(conn, "leader not reachable", err)
		return
	}
	splice(conn, upstream)
}

// Bounds on a carried connection that has stopped moving. Each holds one of
// the standby's MaxConnections slots, so none may wait on a client forever.
var (
	// halfCloseTimeout bounds the wait for the leader's answer after the
	// client has finished sending: the leader's idle timeout.
	halfCloseTimeout = 60 * time.Second
	// writeStallTimeout bounds one write to the client: the leader's write
	// timeout, so a client that stops reading does not outlast it.
	writeStallTimeout = 30 * time.Second
)

// splice carries client to upstream and back. The leader ends the
// connection: once upstream has nothing more, the client connection is
// closed whole, which also ends a client that never sent anything. When the
// client finishes sending first, the half-close is passed on and the leader
// gets halfCloseTimeout to finish its answer.
func splice(client, upstream net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyToClient(client, upstream)
		_ = client.Close()
		_ = upstream.Close()
	}()
	_, _ = io.CopyBuffer(upstream, onlyReader{client}, make([]byte, copyBufferSize))
	if c, ok := upstream.(interface{ CloseWrite() error }); ok && c.CloseWrite() == nil {
		_ = upstream.SetReadDeadline(time.Now().Add(halfCloseTimeout))
	} else {
		_ = upstream.Close()
	}
	<-done
}

// copyBufferSize is one TLS record, the most the leader sends at once.
const copyBufferSize = 16 * 1024

// onlyReader hides WriteTo and ReadFrom, so io.CopyBuffer uses the buffer
// it is given.
type onlyReader struct{ io.Reader }

// copyToClient copies src to client with a deadline on every write.
func copyToClient(client, src net.Conn) {
	buf := make([]byte, copyBufferSize)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_ = client.SetWriteDeadline(time.Now().Add(writeStallTimeout))
			if _, werr := client.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (f *Front) drop(conn net.Conn, reason string, err error) {
	if f.Log != nil {
		attrs := []any{"reason", reason, "client", conn.RemoteAddr().String()}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		f.Log.Warn("public connection not carried to the leader", attrs...)
	}
	_ = conn.Close()
}
