// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

type frontFixture struct {
	front   *Front
	addr    string
	local   *Listener
	leading atomic.Bool
	leader  atomic.Pointer[netip.AddrPort]
}

// newFront serves a public port of this replica on listener.
func newFront(t *testing.T, listener net.Listener, dialer *Dialer) *frontFixture {
	t.Helper()
	f := &frontFixture{addr: listener.Addr().String(), local: NewListener(listener.Addr())}
	f.front = &Front{
		Local:   f.local,
		Leading: f.leading.Load,
		Leader: func() (netip.AddrPort, bool) {
			if p := f.leader.Load(); p != nil {
				return *p, true
			}
			return netip.AddrPort{}, false
		},
		Dialer: dialer,
	}
	go func() { _ = f.front.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close(); _ = f.local.Close() })
	return f
}

func publicListener(t *testing.T) (net.Listener, uint16) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l, netip.MustParseAddrPort(l.Addr().String()).Port()
}

func TestStandbyFrontCarriesTheConnectionToTheLeader(t *testing.T) {
	l, port := publicListener(t)
	leader := newPairFixtureOn(t, port)
	front := newFront(t, l, leader.dialer)
	front.leader.Store(&leader.addr)

	client, err := net.Dial("tcp", front.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	carried, ok := acceptWithin(t, leader.target, 5*time.Second)
	if !ok {
		t.Fatal("leader received no carried connection")
	}
	defer func() { _ = carried.Close() }()
	if got, want := carried.RemoteAddr().String(), client.LocalAddr().String(); got != want {
		t.Fatalf("leader sees the client as %s, want %s", got, want)
	}
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(carried, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("leader read %q, %v", buf, err)
	}
	if _, err := carried.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, buf); err != nil || string(buf) != "pong" {
		t.Fatalf("client read %q, %v", buf, err)
	}
	// The leader ends the connection: the client sees it end too.
	_ = carried.Close()
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := client.Read(buf); err == nil {
		t.Fatal("client connection stayed open after the leader closed it")
	}
}

func TestLeadingFrontServesLocally(t *testing.T) {
	l, _ := publicListener(t)
	front := newFront(t, l, nil)
	front.leading.Store(true)
	client, err := net.Dial("tcp", front.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	conn, ok := acceptWithin(t, front.local, 5*time.Second)
	if !ok {
		t.Fatal("leading front did not serve the connection locally")
	}
	defer func() { _ = conn.Close() }()
	if got, want := conn.RemoteAddr().String(), client.LocalAddr().String(); got != want {
		t.Fatalf("remote address %s, want the client's %s", got, want)
	}
}

func TestStandbyFrontWithoutLeaderClosesTheConnection(t *testing.T) {
	l, _ := publicListener(t)
	front := newFront(t, l, nil)
	client, err := net.Dial("tcp", front.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection stayed open with no leader")
	}
}

func TestStandbyFrontToALeaderThatStoppedLeading(t *testing.T) {
	// The other replica lost the Lease too: it refuses, and the client's
	// connection is closed rather than served by a replica that does not lead.
	l, port := publicListener(t)
	leader := newPairFixtureOn(t, port)
	leader.leading.Store(false)
	front := newFront(t, l, leader.dialer)
	front.leader.Store(&leader.addr)
	client, err := net.Dial("tcp", front.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection stayed open although no replica leads")
	}
	if _, ok := acceptWithin(t, leader.target, 300*time.Millisecond); ok {
		t.Fatal("a replica that does not lead served the connection")
	}
}
