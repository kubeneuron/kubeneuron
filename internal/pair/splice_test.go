// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair returns the two ends of one loopback TCP connection.
func tcpPair(t *testing.T) (dialed, accepted net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	accepts := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			close(accepts)
			return
		}
		accepts <- c
	}()
	dialed, err = net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	accepted = <-accepts
	if accepted == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() { _ = dialed.Close(); _ = accepted.Close() })
	return dialed, accepted
}

// spliced carries a client connection to a leader connection the way the
// standby does and reports when splice returned, which frees the slot.
func spliced(t *testing.T) (client, leader net.Conn, returned <-chan struct{}) {
	t.Helper()
	client, standbyClient := tcpPair(t)
	standbyUpstream, leader := tcpPair(t)
	done := make(chan struct{})
	go func() {
		splice(standbyClient, standbyUpstream)
		close(done)
	}()
	return client, leader, done
}

func waitReturned(t *testing.T, returned <-chan struct{}, within time.Duration, what string) {
	t.Helper()
	select {
	case <-returned:
	case <-time.After(within):
		t.Fatalf("splice still holds the connection %s", what)
	}
}

func setSpliceTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	halfClose, writeStall := halfCloseTimeout, writeStallTimeout
	halfCloseTimeout, writeStallTimeout = d, d
	t.Cleanup(func() { halfCloseTimeout, writeStallTimeout = halfClose, writeStall })
}

// A client that connects and never sends: the leader gives up on it (its
// header timeout) and closes. The standby must let go too, not wait on the
// client's side of the connection.
func TestSpliceEndsWhenTheLeaderClosesOnASilentClient(t *testing.T) {
	client, leader, returned := spliced(t)
	_ = leader.Close()
	waitReturned(t, returned, 2*time.Second, "after the leader closed it")
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("client read after the leader closed: %v, want EOF", err)
	}
}

// A client that sends its request, half-closes and waits: the leader's
// answer still reaches it.
func TestSpliceCarriesTheAnswerAfterTheClientHalfCloses(t *testing.T) {
	client, leader, returned := spliced(t)
	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	_ = client.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(leader)
	if err != nil || string(got) != "request" {
		t.Fatalf("leader read %q, %v", got, err)
	}
	if _, err := leader.Write([]byte("answer")); err != nil {
		t.Fatal(err)
	}
	_ = leader.Close()
	answer, err := io.ReadAll(client)
	if err != nil || string(answer) != "answer" {
		t.Fatalf("client read %q, %v", answer, err)
	}
	waitReturned(t, returned, 2*time.Second, "after both sides finished")
}

// After the client half-closes, a leader that never answers holds the slot
// for halfCloseTimeout at most.
func TestSpliceBoundsTheWaitAfterTheClientHalfCloses(t *testing.T) {
	setSpliceTimeouts(t, 200*time.Millisecond)
	client, _, returned := spliced(t)
	_ = client.(*net.TCPConn).CloseWrite()
	waitReturned(t, returned, 3*time.Second, "with a leader that never answers a half-closed client")
}

// A client that stops reading while the leader writes holds the slot for
// writeStallTimeout at most.
func TestSpliceBoundsAClientThatStopsReading(t *testing.T) {
	setSpliceTimeouts(t, 200*time.Millisecond)
	_, leader, returned := spliced(t)
	go func() {
		chunk := make([]byte, 64*1024)
		for {
			if _, err := leader.Write(chunk); err != nil {
				return
			}
		}
	}()
	waitReturned(t, returned, 5*time.Second, "for a client that stopped reading")
}
