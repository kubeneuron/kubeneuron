// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	// MaxConnections bounds the client connections a standby carries to the
	// leader at once; the leader holds the same bound on its pair port. An
	// agent holds at most two connections to the controller (its report
	// loop and its action loop), so a 500-node fleet needs about 1000,
	// operators and webhooks a few more: 4096 leaves four times that, even
	// if the Service sends every connection to the standby. A carried
	// connection costs the standby two goroutines, two 16 KiB copy buffers
	// and the TLS state of the pair connection, about 64 KiB, so a full
	// standby holds about 256 MiB for them.
	MaxConnections = 4096
	// DialTimeout bounds the standby's TCP connect and TLS handshake to the
	// leader, and the leader's wait for the token and the PROXY header.
	DialTimeout    = 2 * time.Second
	maxTokenLength = 8192
	// checkAck is the leader's answer to a health check.
	checkAck = 0x01
)

// Authenticator proves that a pair-port connection comes from the other
// controller of this installation. Errors must not contain the token.
type Authenticator interface {
	AuthenticatePeer(ctx context.Context, token string, source netip.Addr) (string, error)
}

// Server accepts the pair port on the leader. A connection is admitted only
// while this replica leads, after TLS, a projected ServiceAccount token that
// binds the connecting Pod, and a PROXY version 2 header naming a known
// public port. The connection is then handed to that port's listener with
// the client's own address as its remote address. Nothing received on the
// pair port is ever carried further.
type Server struct {
	TLSConfig *tls.Config
	Auth      Authenticator
	Leading   func() bool
	// Targets maps a public port on the standby to the listener of the same
	// port's server here.
	Targets map[uint16]*Listener
	Log     *slog.Logger

	slots chan struct{}
	once  sync.Once
}

// Serve accepts connections on l until it is closed.
func (s *Server) Serve(l net.Listener) error {
	s.once.Do(func() { s.slots = make(chan struct{}, MaxConnections) })
	for {
		conn, err := l.Accept()
		if err != nil {
			return err
		}
		select {
		case s.slots <- struct{}{}:
		default:
			s.refuse(conn, "connection limit reached", nil)
			continue
		}
		go s.admit(conn)
	}
}

func (s *Server) release() { <-s.slots }

func (s *Server) admit(conn net.Conn) {
	if s.Leading == nil || !s.Leading() {
		s.refuse(conn, "this replica does not lead", nil)
		s.release()
		return
	}
	source, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		s.refuse(conn, "source address is not an IP address", nil)
		s.release()
		return
	}
	_ = conn.SetDeadline(time.Now().Add(DialTimeout))
	secure := tls.Server(conn, s.TLSConfig)
	ctx, cancel := context.WithTimeout(context.Background(), DialTimeout)
	defer cancel()
	if err := secure.HandshakeContext(ctx); err != nil {
		s.refuse(secure, "TLS handshake failed", err)
		s.release()
		return
	}
	token, err := readToken(secure)
	if err != nil {
		s.refuse(secure, "no peer token", err)
		s.release()
		return
	}
	peer, err := s.Auth.AuthenticatePeer(ctx, token, source.Addr())
	if err != nil {
		s.refuse(secure, "peer not authenticated", err)
		s.release()
		return
	}
	header, err := ReadHeader(secure)
	if err != nil {
		s.refuse(secure, "no PROXY header", err)
		s.release()
		return
	}
	if header.Local {
		// The standby's health check: the path, its TLS and its token work.
		_, _ = secure.Write([]byte{checkAck})
		_ = secure.Close()
		s.release()
		return
	}
	// Loopback stays allowed: kubectl port-forward to the standby arrives
	// from it, and nothing on the leader trusts a loopback address.
	if client := header.Source.Addr(); client.IsUnspecified() || client.IsMulticast() {
		s.refuse(secure, fmt.Sprintf("PROXY header names %s as the client, which no client connects from", client), nil)
		s.release()
		return
	}
	target := s.Targets[header.Destination.Port()]
	if target == nil {
		s.refuse(secure, fmt.Sprintf("no listener for port %d", header.Destination.Port()), nil)
		s.release()
		return
	}
	_ = secure.SetDeadline(time.Time{})
	carried := &carriedConn{Conn: secure, remote: net.TCPAddrFromAddrPort(header.Source), release: s.release}
	if !target.deliver(carried) {
		_ = carried.Close()
		return
	}
	if s.Log != nil {
		s.Log.Debug("pair connection admitted", "peer", peer, "client", header.Source, "port", header.Destination.Port())
	}
}

// refuse closes conn. The token is never part of what is logged: the
// authenticator keeps it out of its errors and nothing here prints it.
func (s *Server) refuse(conn net.Conn, reason string, err error) {
	if s.Log != nil {
		attrs := []any{"reason", reason, "source", conn.RemoteAddr().String()}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		s.Log.Warn("pair connection refused", attrs...)
	}
	_ = conn.Close()
}

func readToken(r io.Reader) (string, error) {
	var length [2]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return "", err
	}
	n := int(binary.BigEndian.Uint16(length[:]))
	if n == 0 || n > maxTokenLength {
		return "", fmt.Errorf("token frame of %d bytes", n)
	}
	token := make([]byte, n)
	if _, err := io.ReadFull(r, token); err != nil {
		return "", err
	}
	return string(token), nil
}

// carriedConn is a client connection received through the standby. Its
// remote address is the client's, from the PROXY header.
type carriedConn struct {
	net.Conn
	remote  net.Addr
	release func()
	once    sync.Once
}

func (c *carriedConn) RemoteAddr() net.Addr { return c.remote }

func (c *carriedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// Listener is a net.Listener fed by the pair server, so the server of a
// public port serves carried connections exactly like direct ones.
type Listener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

// NewListener returns a listener reporting addr as its address.
func NewListener(addr net.Addr) *Listener {
	return &Listener{addr: addr, conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *Listener) deliver(conn net.Conn) bool {
	select {
	case l.conns <- conn:
		return true
	case <-l.closed:
		return false
	}
}

// Accept implements net.Listener.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr implements net.Listener.
func (l *Listener) Addr() net.Addr { return l.addr }

// ErrRefusedByLeader reports a health check the leader answered by closing:
// it did not accept this replica's token or address, or it no longer leads.
var ErrRefusedByLeader = errors.New("peer rejected")

// ErrTLS reports a TLS handshake with the leader that failed.
var ErrTLS = errors.New("TLS handshake failed")

// Dialer opens the standby's side of a pair connection.
type Dialer struct {
	// RootCAs verifies the leader's serving certificate, under ServerName,
	// a name the certificate carries.
	RootCAs    *x509.CertPool
	ServerName string
	// TokenFile is the projected ServiceAccount token, read on every dial
	// because the kubelet replaces it.
	TokenFile string
}

// Dial connects to the leader's pair port at leader, proves this Pod's
// identity, and announces the client connection h describes. The token is
// sent only after the leader's certificate has been verified.
func (d *Dialer) Dial(ctx context.Context, leader netip.AddrPort, h Header) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	secure, err := d.authenticate(ctx, leader)
	if err != nil {
		return nil, err
	}
	if err := WriteHeader(secure, h); err != nil {
		_ = secure.Close()
		return nil, fmt.Errorf("pair: send the PROXY header: %w", err)
	}
	_ = secure.SetWriteDeadline(time.Time{})
	return secure, nil
}

// Check proves the whole path to the leader's pair port at leader without
// carrying a client: the connection, the leader's certificate, and the
// leader's acceptance of this Pod's token and address.
func (d *Dialer) Check(ctx context.Context, leader netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(ctx, DialTimeout)
	defer cancel()
	secure, err := d.authenticate(ctx, leader)
	if err != nil {
		return err
	}
	defer func() { _ = secure.Close() }()
	if err := WriteLocalHeader(secure); err != nil {
		return fmt.Errorf("pair: send the health check: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = secure.SetReadDeadline(deadline)
	}
	var ack [1]byte
	if _, err := io.ReadFull(secure, ack[:]); err != nil || ack[0] != checkAck {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("pair: no answer from the leader at %s: %w", leader, err)
		}
		return fmt.Errorf("pair: the leader at %s refused this replica, see its log for \"pair connection refused\": %w", leader, ErrRefusedByLeader)
	}
	return nil
}

// authenticate connects, verifies the leader and sends this Pod's token.
func (d *Dialer) authenticate(ctx context.Context, leader netip.AddrPort) (*tls.Conn, error) {
	if d.RootCAs == nil || d.ServerName == "" {
		return nil, errors.New("pair: dialing the leader needs its CA and server name")
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", leader.String())
	if err != nil {
		return nil, fmt.Errorf("pair: dial leader %s: %w", leader, err)
	}
	secure := tls.Client(raw, &tls.Config{RootCAs: d.RootCAs, ServerName: d.ServerName, MinVersion: tls.VersionTLS13})
	if err := secure.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("pair: TLS to leader %s: %w: %w", leader, ErrTLS, err)
	}
	token, err := os.ReadFile(d.TokenFile)
	if err != nil {
		_ = secure.Close()
		return nil, fmt.Errorf("pair: read the pair token: %w", err)
	}
	trimmed := strings.TrimSpace(string(token))
	if trimmed == "" || len(trimmed) > maxTokenLength {
		_ = secure.Close()
		return nil, errors.New("pair: the pair token file is empty or too long")
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = secure.SetWriteDeadline(deadline)
	}
	frame := binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(trimmed)), uint16(len(trimmed)))
	frame = append(frame, trimmed...)
	if _, err := secure.Write(frame); err != nil {
		_ = secure.Close()
		return nil, fmt.Errorf("pair: send the pair token: %w", err)
	}
	return secure, nil
}
