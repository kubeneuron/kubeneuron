// SPDX-License-Identifier: Apache-2.0

package pair

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/pki"
)

const testServerName = "fleet-controller.kube-neuron.svc"

type recordingAuth struct {
	mu      sync.Mutex
	tokens  []string
	sources []netip.Addr
	refuse  error
}

func (a *recordingAuth) AuthenticatePeer(_ context.Context, token string, source netip.Addr) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = append(a.tokens, token)
	a.sources = append(a.sources, source)
	if a.refuse != nil {
		return "", a.refuse
	}
	return "fleet-controller-b", nil
}

func (a *recordingAuth) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.tokens)
}

type pairFixture struct {
	server   *Server
	auth     *recordingAuth
	target   *Listener
	addr     netip.AddrPort
	dialer   *Dialer
	logs     *lockedWriter
	leading  atomic.Bool
	listener net.Listener
}

func authority(t *testing.T, name string) (*pki.Authority, *x509.CertPool) {
	t.Helper()
	ca, err := pki.NewAuthority(name, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.CertPEM) {
		t.Fatal("CA PEM")
	}
	return ca, pool
}

func newPairFixture(t *testing.T) *pairFixture {
	t.Helper()
	return newPairFixtureOn(t, 8443)
}

// newPairFixtureOn serves the pair port with one target, for public port
// port.
func newPairFixtureOn(t *testing.T, port uint16) *pairFixture {
	t.Helper()
	ca, pool := authority(t, "controller-server-ca")
	leaf, err := ca.IssueServer(testServerName, []string{testServerName}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(leaf.CertPEM, leaf.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("pair-token-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &pairFixture{
		auth:     &recordingAuth{},
		target:   NewListener(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)}),
		addr:     netip.MustParseAddrPort(listener.Addr().String()),
		dialer:   &Dialer{RootCAs: pool, ServerName: testServerName, TokenFile: tokenFile},
		logs:     &lockedWriter{w: &bytes.Buffer{}},
		listener: listener,
	}
	f.leading.Store(true)
	f.server = &Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		Auth:      f.auth,
		Leading:   f.leading.Load,
		Targets:   map[uint16]*Listener{port: f.target},
		Log:       slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	go func() { _ = f.server.Serve(listener) }()
	t.Cleanup(func() { _ = listener.Close(); _ = f.target.Close() })
	return f
}

type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.String()
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

var client = Header{Source: netip.MustParseAddrPort("192.0.2.10:40000"), Destination: netip.MustParseAddrPort("10.0.0.8:8443")}

func acceptWithin(t *testing.T, l *Listener, d time.Duration) (net.Conn, bool) {
	t.Helper()
	got := make(chan net.Conn, 1)
	go func() {
		if conn, err := l.Accept(); err == nil {
			got <- conn
		}
	}()
	select {
	case conn := <-got:
		return conn, true
	case <-time.After(d):
		return nil, false
	}
}

func TestCarriedConnectionReachesItsPortWithTheClientAddress(t *testing.T) {
	f := newPairFixture(t)
	conn, err := f.dialer.Dial(context.Background(), f.addr, client)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	carried, ok := acceptWithin(t, f.target, 5*time.Second)
	if !ok {
		t.Fatal("no carried connection")
	}
	defer func() { _ = carried.Close() }()
	if got := carried.RemoteAddr().String(); got != "192.0.2.10:40000" {
		t.Fatalf("remote address %s, want the client's", got)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(carried, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("read %q, %v", buf, err)
	}
	if f.auth.tokens[0] != "pair-token-secret-value" || f.auth.sources[0] != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("authenticated %v from %v", len(f.auth.tokens), f.auth.sources)
	}
}

func TestTokenIsNotSentToALeaderWithAnotherCA(t *testing.T) {
	f := newPairFixture(t)
	_, foreign := authority(t, "someone-else")
	f.dialer.RootCAs = foreign
	if _, err := f.dialer.Dial(context.Background(), f.addr, client); err == nil {
		t.Fatal("dial succeeded against a certificate of another CA")
	}
	// A server that lies about its CA learns nothing either: the token goes
	// out only after verification, so a listener that just records bytes
	// sees no token.
	recorder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recorder.Close() }()
	ca, _ := authority(t, "impostor")
	leaf, _ := ca.IssueServer(testServerName, []string{testServerName}, time.Now())
	cert, _ := tls.X509KeyPair(leaf.CertPEM, leaf.KeyPEM)
	received := make(chan []byte, 1)
	go func() {
		conn, err := recorder.Accept()
		if err != nil {
			return
		}
		secure := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		_ = secure.SetDeadline(time.Now().Add(3 * time.Second))
		data, _ := io.ReadAll(secure)
		received <- data
	}()
	f.dialer.RootCAs = x509.NewCertPool()
	if _, err := f.dialer.Dial(context.Background(), netip.MustParseAddrPort(recorder.Addr().String()), client); err == nil {
		t.Fatal("dial succeeded against an unverified certificate")
	}
	if data := <-received; bytes.Contains(data, []byte("pair-token")) {
		t.Fatal("token sent before the leader was verified")
	}
	if f.auth.calls() != 0 {
		t.Fatalf("leader authenticated %d connections", f.auth.calls())
	}
}

func TestPairConnectionRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*pairFixture)
		hdr   Header
		auths int
	}{{
		name:  "replica does not lead",
		setup: func(f *pairFixture) { f.leading.Store(false) },
		hdr:   client,
	}, {
		name: "peer not authenticated",
		setup: func(f *pairFixture) {
			f.auth.refuse = errors.New("connection does not come from the Pod the token is bound to")
		},
		hdr: client, auths: 1,
	}, {
		name:  "unspecified client address",
		setup: func(*pairFixture) {},
		hdr:   Header{Source: netip.MustParseAddrPort("0.0.0.0:40000"), Destination: client.Destination},
		auths: 1,
	}, {
		name:  "multicast client address",
		setup: func(*pairFixture) {},
		hdr:   Header{Source: netip.MustParseAddrPort("[ff02::1]:40000"), Destination: netip.MustParseAddrPort("[fd00::8]:8443")},
		auths: 1,
	}, {
		name:  "port with no listener",
		setup: func(*pairFixture) {},
		hdr:   Header{Source: client.Source, Destination: netip.MustParseAddrPort("10.0.0.8:9444")},
		auths: 1,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPairFixture(t)
			tc.setup(f)
			conn, err := f.dialer.Dial(context.Background(), f.addr, tc.hdr)
			if err == nil {
				// The leader closes after reading what the standby sent.
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				if _, err := conn.Read(make([]byte, 1)); err == nil {
					t.Fatal("refused connection stayed open")
				}
				_ = conn.Close()
			}
			if _, ok := acceptWithin(t, f.target, 300*time.Millisecond); ok {
				t.Fatal("refused connection was delivered")
			}
			if f.auth.calls() != tc.auths {
				t.Fatalf("authentications = %d, want %d", f.auth.calls(), tc.auths)
			}
			if strings.Contains(f.logs.String(), "pair-token-secret-value") {
				t.Fatalf("log carries the token:\n%s", f.logs.String())
			}
		})
	}
}

func TestPairPortNeverCarriesAConnectionOnward(t *testing.T) {
	// A standby (not leading) closes whatever arrives on its pair port, so a
	// connection cannot be passed from replica to replica.
	f := newPairFixture(t)
	f.leading.Store(false)
	raw, err := net.Dial("tcp", f.addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := raw.Read(make([]byte, 1)); err == nil {
		t.Fatal("standby kept a pair connection open")
	}
	if f.auth.calls() != 0 {
		t.Fatal("standby authenticated a pair connection")
	}
}

func TestPairServerConnectionLimit(t *testing.T) {
	f := newPairFixture(t)
	// Fill every slot with connections that never finish the handshake.
	f.server.once.Do(func() { f.server.slots = make(chan struct{}, MaxConnections) })
	for range MaxConnections {
		f.server.slots <- struct{}{}
	}
	raw, err := net.Dial("tcp", f.addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := raw.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection over the limit stayed open")
	}
	if !strings.Contains(f.logs.String(), "connection limit reached") {
		t.Fatalf("no refusal logged:\n%s", f.logs.String())
	}
}

func TestPairServerTimesOutASilentPeer(t *testing.T) {
	f := newPairFixture(t)
	raw, err := net.Dial("tcp", f.addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetReadDeadline(time.Now().Add(DialTimeout + 3*time.Second))
	started := time.Now()
	if _, err := raw.Read(make([]byte, 1)); err == nil {
		t.Fatal("silent connection stayed open")
	}
	if waited := time.Since(started); waited > DialTimeout+2*time.Second {
		t.Fatalf("closed after %s", waited)
	}
}

func TestHealthCheckProvesThePathWithoutCarryingAClient(t *testing.T) {
	f := newPairFixture(t)
	if err := f.dialer.Check(context.Background(), f.addr); err != nil {
		t.Fatalf("check: %v", err)
	}
	if _, ok := acceptWithin(t, f.target, 300*time.Millisecond); ok {
		t.Fatal("a health check was delivered to a public port")
	}
	if f.auth.calls() != 1 {
		t.Fatalf("authentications = %d, want 1", f.auth.calls())
	}
	if strings.Contains(f.logs.String(), "refused") {
		t.Fatalf("a passing check logged a refusal:\n%s", f.logs.String())
	}
}

func TestHealthCheckFailsWhenTheLeaderRefusesThisReplica(t *testing.T) {
	for name, setup := range map[string]func(*pairFixture){
		"peer not authenticated": func(f *pairFixture) {
			f.auth.refuse = errors.New("connection does not come from the Pod the token is bound to")
		},
		"replica does not lead": func(f *pairFixture) { f.leading.Store(false) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPairFixture(t)
			setup(f)
			if err := f.dialer.Check(context.Background(), f.addr); err == nil {
				t.Fatal("check passed against a leader that refuses this replica")
			}
		})
	}
}

func TestHealthCheckFailsWithoutALeaderListening(t *testing.T) {
	f := newPairFixture(t)
	_ = f.listener.Close()
	if err := f.dialer.Check(context.Background(), f.addr); err == nil {
		t.Fatal("check passed with nothing listening")
	}
}

// Each way a check fails is told apart, so the standby's log can name it.
func TestHealthCheckFailureCauses(t *testing.T) {
	t.Run("connection refused", func(t *testing.T) {
		f := newPairFixture(t)
		_ = f.listener.Close()
		if err := f.dialer.Check(context.Background(), f.addr); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("err = %v, want ECONNREFUSED", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		silent, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = silent.Close() }()
		go func() {
			for {
				c, err := silent.Accept()
				if err != nil {
					return
				}
				defer func() { _ = c.Close() }()
			}
		}()
		f := newPairFixture(t)
		start := time.Now()
		err = f.dialer.Check(context.Background(), netip.MustParseAddrPort(silent.Addr().String()))
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("err = %v, want a timeout", err)
		}
		if time.Since(start) > 2*DialTimeout {
			t.Fatalf("check took %s", time.Since(start))
		}
	})
	t.Run("TLS", func(t *testing.T) {
		f := newPairFixture(t)
		_, otherPool := authority(t, "another-ca")
		f.dialer.RootCAs = otherPool
		if err := f.dialer.Check(context.Background(), f.addr); !errors.Is(err, ErrTLS) {
			t.Fatalf("err = %v, want ErrTLS", err)
		}
	})
	t.Run("peer rejected", func(t *testing.T) {
		f := newPairFixture(t)
		f.auth.refuse = errors.New("connection does not come from the Pod the token is bound to")
		if err := f.dialer.Check(context.Background(), f.addr); !errors.Is(err, ErrRefusedByLeader) {
			t.Fatalf("err = %v, want ErrRefusedByLeader", err)
		}
	})
}

// A check holds one of the leader's pair slots only until it is answered.
func TestHealthChecksReleaseThePairSlots(t *testing.T) {
	if testing.Short() {
		t.Skip("dials the pair port more often than it has slots")
	}
	f := newPairFixture(t)
	for i := 0; i < MaxConnections+10; i++ {
		if err := f.dialer.Check(context.Background(), f.addr); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
	}
}
