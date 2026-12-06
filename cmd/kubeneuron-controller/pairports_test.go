// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/pair"
	"github.com/kubeneuron/kubeneuron/internal/pki"
)

type anyPeer struct{}

func (anyPeer) AuthenticatePeer(context.Context, string, netip.Addr) (string, error) {
	return "kn-controller-b", nil
}

// replica is one controller of a pair: a local port that is never carried,
// and an API port that is, each answering with the replica's name.
type replica struct {
	name    string
	ports   *pairPorts
	local   string
	api     string
	pair    netip.AddrPort
	leading atomic.Bool
	servers []*http.Server
}

// alias, when not zero, is another replica's API port number this replica's
// pair port also delivers to its API server: on one host the two replicas
// cannot bind the same port, as they do in their Pods.
func startReplica(t *testing.T, name string, serverTLS *tls.Config, dialer *pair.Dialer, leader func() (netip.AddrPort, bool), alias uint16) *replica {
	t.Helper()
	r := &replica{name: name}
	r.ports = newPairPorts(serverTLS, anyPeer{}, r.leading.Load, leader, dialer, nil)
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, r.name+" "+req.RemoteAddr)
	})
	localL, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	apiL, err := r.ports.listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if alias != 0 {
		r.ports.server.Targets[alias] = apiL
	}
	pairL, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pairAddr := pairL.Addr().String()
	_ = pairL.Close()
	if err := r.ports.serve(pairAddr); err != nil {
		t.Fatal(err)
	}
	r.local, r.api, r.pair = localL.Addr().String(), apiL.Addr().String(), netip.MustParseAddrPort(pairAddr)
	for _, l := range []net.Listener{localL, apiL} {
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		r.servers = append(r.servers, srv)
		go func() { _ = srv.Serve(l) }()
	}
	t.Cleanup(func() {
		r.ports.close()
		for _, srv := range r.servers {
			_ = srv.Close()
		}
	})
	return r
}

func get(t *testing.T, addr string) string {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET %s: %v", addr, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func pairTLS(t *testing.T) (*tls.Config, *pair.Dialer) {
	t.Helper()
	const serverName = "kn-controller.kube-neuron.svc"
	ca, err := pki.NewAuthority("controller-server-ca", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueServer(serverName, []string{serverName}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(leaf.CertPEM, leaf.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("pair-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		&pair.Dialer{RootCAs: pool, ServerName: serverName, TokenFile: token}
}

func TestPairPortsCarryOnlyTheAPIPortToTheLeader(t *testing.T) {
	serverTLS, dialer := pairTLS(t)
	var leaderAddr atomic.Pointer[netip.AddrPort]
	leaderOf := func() (netip.AddrPort, bool) {
		if a := leaderAddr.Load(); a != nil {
			return *a, true
		}
		return netip.AddrPort{}, false
	}
	a := startReplica(t, "a", serverTLS, dialer, leaderOf, 0)
	b := startReplica(t, "b", serverTLS, dialer, leaderOf, netip.MustParseAddrPort(a.api).Port())

	b.leading.Store(true)
	leaderAddr.Store(&b.pair)

	// The standby's API port reaches the leader, which sees the client.
	got := get(t, a.api)
	if want := "b 127.0.0.1:"; len(got) < len(want) || got[:len(want)] != want {
		t.Fatalf("standby API port answered %q, want the leader", got)
	}
	// The standby's own port is never carried: health and metrics there
	// are the standby's.
	if got := get(t, a.local); got[:2] != "a " {
		t.Fatalf("standby local port answered %q, want the standby itself", got)
	}
	// The leader serves its API port itself.
	if got := get(t, b.api); got[:2] != "b " {
		t.Fatalf("leader API port answered %q", got)
	}
	// Failover: a leads, no leader address is known any more.
	b.leading.Store(false)
	a.leading.Store(true)
	leaderAddr.Store(nil)
	if got := get(t, a.api); got[:2] != "a " {
		t.Fatalf("new leader API port answered %q", got)
	}
}

func TestLeaderAddressFollowsTheLeaseHolder(t *testing.T) {
	var mu sync.Mutex
	ips := map[string]string{"kn-controller-b": "10.0.0.8"}
	calls := map[string]int{}
	l := &leaderAddress{
		self:  "kn-controller-a",
		port:  9444,
		retry: 10 * time.Millisecond,
		podIP: func(_ context.Context, pod string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			calls[pod]++
			if ip, ok := ips[pod]; ok {
				return ip, nil
			}
			return "", errors.New("pod has no IP yet")
		},
	}
	ctx := context.Background()
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			got, ok := l.get()
			if (want == "" && !ok) || (ok && got.String() == want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("leader address %v %v, want %q", got, ok, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	l.observe(ctx, "kn-controller-b")
	waitFor("10.0.0.8:9444")
	// This replica takes the Lease: it carries nothing.
	l.observe(ctx, "kn-controller-a")
	waitFor("")
	// A new holder whose Pod has no IP yet: no address until it has one.
	l.observe(ctx, "kn-controller-c")
	waitFor("")
	mu.Lock()
	ips["kn-controller-c"] = "10.0.0.9"
	mu.Unlock()
	waitFor("10.0.0.9:9444")
	// The holder changes while the old one is still being resolved: the old
	// address never shows up.
	l.observe(ctx, "kn-controller-d")
	l.observe(ctx, "")
	time.Sleep(50 * time.Millisecond)
	waitFor("")
}

// The pair-port server CA reports its expiry like every other loaded TLS
// artifact: the bundle's earliest NotAfter, set when pair mode loads it, and
// nothing when pair mode is off or the file holds no certificate.
func TestPairServerCAExpiryIsExported(t *testing.T) {
	const label = "controller-server-ca"
	exported := func() bool { return metrics.TLSCertificateNotAfter.DeleteLabelValues(label) }
	exported()

	if _, _, err := setupPairMode(slog.New(slog.DiscardHandler), electionConfig{}, agentServerConfig{}, nil, nil, nil); err == nil {
		t.Fatal("pair mode without leader election must be refused")
	}
	if exported() {
		t.Fatal("no series may appear outside pair mode")
	}

	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("pair-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(dir, "ca.crt")
	load := func(bundle []byte) error {
		t.Helper()
		if err := os.WriteFile(caFile, bundle, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := pairDialer(pairConfig{tokenFile: token, serverCAFile: caFile}, "kn-controller.kube-neuron.svc")
		return err
	}

	if err := load([]byte("not pem")); err == nil {
		t.Fatal("a CA file without a certificate must be refused")
	}
	if exported() {
		t.Fatal("a refused CA file must record nothing")
	}

	older, err := pki.NewAuthority(label, time.Now().Add(-72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := pki.NewAuthority(label, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !older.NotAfter().Before(newer.NotAfter()) {
		t.Fatal("test setup: the older CA must expire first")
	}
	for _, step := range []struct {
		name   string
		bundle []byte
		want   time.Time
	}{
		{"bundle", append(newer.CertificatePEM(), older.CertificatePEM()...), older.NotAfter()},
		{"next load", newer.CertificatePEM(), newer.NotAfter()},
	} {
		if err := load(step.bundle); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		got := testutil.ToFloat64(metrics.TLSCertificateNotAfter.WithLabelValues(label))
		if int64(got) != step.want.Unix() {
			t.Fatalf("%s: exported expiry = %d, want %d", step.name, int64(got), step.want.Unix())
		}
	}
	exported()
}
