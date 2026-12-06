// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeneuron/kubeneuron/internal/agentauth"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/pair"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
)

// pairConfig enables the PostgreSQL pair mode: the standby takes traffic on
// the public ports and carries it to the leader's pair port.
type pairConfig struct {
	listenAddr   string // the pair port, on both replicas
	tokenFile    string // projected ServiceAccount token proving this Pod to the leader
	serverCAFile string // CA of the controller serving certificate
}

func (c pairConfig) enabled() bool { return c.listenAddr != "" }

// pairPorts is the set of public ports a replica serves in pair mode, and its
// pair port. Every public port accepts on both replicas: the leader serves it,
// the standby carries each connection to the leader.
type pairPorts struct {
	server *pair.Server
	front  pair.Front
	// leaderName is the leader's Pod name, for the log.
	leaderName func() string
	fronts     []frontPort
	pairL      net.Listener
}

type frontPort struct {
	raw   net.Listener
	front *pair.Front
}

func newPairPorts(serverTLS *tls.Config, auth pair.Authenticator, leading func() bool, leader func() (netip.AddrPort, bool), dialer *pair.Dialer, log *slog.Logger) *pairPorts {
	return &pairPorts{
		server: &pair.Server{TLSConfig: serverTLS, Auth: auth, Leading: leading, Targets: map[uint16]*pair.Listener{}, Log: log},
		front:  pair.Front{Leading: leading, Leader: leader, Dialer: dialer, Log: log},
	}
}

// listen opens a public port and returns the listener its server serves.
// Call it for every public port before serve.
func (p *pairPorts) listen(addr string) (*pair.Listener, error) {
	raw, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	bound, err := netip.ParseAddrPort(raw.Addr().String())
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	local := pair.NewListener(raw.Addr())
	p.server.Targets[bound.Port()] = local
	front := &pair.Front{Local: local, Leading: p.front.Leading, Leader: p.front.Leader, Dialer: p.front.Dialer, Log: p.front.Log}
	p.fronts = append(p.fronts, frontPort{raw: raw, front: front})
	return local, nil
}

// serve starts the public ports and the pair port at pairAddr.
func (p *pairPorts) serve(pairAddr string) error {
	l, err := net.Listen("tcp", pairAddr)
	if err != nil {
		return err
	}
	p.pairL = l
	for _, f := range p.fronts {
		go func() { _ = f.front.Serve(f.raw) }()
	}
	go func() { _ = p.server.Serve(l) }()
	return nil
}

// health returns the monitor of this replica's path to the leader.
func (p *pairPorts) health(log *slog.Logger) *pairHealth {
	return &pairHealth{check: p.front.Dialer.Check, leader: p.front.Leader, leaderName: p.leaderName, leading: p.front.Leading, now: time.Now, log: log}
}

func (p *pairPorts) close() {
	for _, f := range p.fronts {
		_ = f.raw.Close()
	}
	if p.pairL != nil {
		_ = p.pairL.Close()
	}
}

func pairServerTLS(certFile, keyFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load the pair port certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}, nil
}

func pairDialer(cfg pairConfig, serverName string) (*pair.Dialer, error) {
	caPEM, err := os.ReadFile(cfg.serverCAFile)
	if err != nil {
		return nil, fmt.Errorf("read the controller server CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("controller server CA %s holds no certificate", cfg.serverCAFile)
	}
	// The same bundle the agents trust and export under this name; the
	// standby stops reaching the leader when it expires.
	metrics.RecordCertBundleExpiry("controller-server-ca", caPEM)
	if _, err := os.Stat(cfg.tokenFile); err != nil {
		return nil, fmt.Errorf("pair token: %w", err)
	}
	return &pair.Dialer{RootCAs: pool, ServerName: serverName, TokenFile: cfg.tokenFile}, nil
}

// leaderAddress follows the Lease holder and resolves it to the pair address
// of its Pod. It knows no address while this replica holds the Lease, while
// the holder is unknown, or until the holder's Pod has an IP.
type leaderAddress struct {
	self   string
	port   uint16
	podIP  func(ctx context.Context, pod string) (string, error)
	log    *slog.Logger
	retry  time.Duration
	addr   atomic.Pointer[netip.AddrPort]
	holder atomic.Pointer[string]
	mu     sync.Mutex
	cancel context.CancelFunc
}

// name is the Lease holder last observed.
func (l *leaderAddress) name() string {
	if h := l.holder.Load(); h != nil {
		return *h
	}
	return ""
}

func (l *leaderAddress) get() (netip.AddrPort, bool) {
	if a := l.addr.Load(); a != nil {
		return *a, true
	}
	return netip.AddrPort{}, false
}

// observe is called with each new Lease holder.
func (l *leaderAddress) observe(ctx context.Context, holder string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	l.addr.Store(nil)
	l.holder.Store(&holder)
	if holder == "" || holder == l.self {
		return
	}
	resolveCtx, cancel := context.WithCancel(ctx)
	l.cancel = cancel
	go l.resolve(resolveCtx, holder)
}

func (l *leaderAddress) resolve(ctx context.Context, holder string) {
	retry := l.retry
	if retry <= 0 {
		retry = time.Second
	}
	for {
		ip, err := l.podIP(ctx, holder)
		if err == nil {
			if addr, perr := netip.ParseAddr(ip); perr == nil {
				l.mu.Lock()
				if ctx.Err() == nil {
					a := netip.AddrPortFrom(addr.Unmap(), l.port)
					l.addr.Store(&a)
				}
				l.mu.Unlock()
				return
			}
			err = fmt.Errorf("pod IP %q is not an IP address", ip)
		}
		if l.log != nil {
			l.log.Warn("cannot resolve the leader's pair address yet", "leader", holder, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// setupPairMode builds the pair port and the leader lookup. Pair mode needs
// leader election, the Kubernetes platform and the controller serving
// certificate, which the pair port also presents. The peer check shares the
// agents' identity caches.
func setupPairMode(log *slog.Logger, election electionConfig, agentServer agentServerConfig, platform *kubernetes.Platform, agents *agentauth.Authenticator, leading func() bool) (*pairPorts, *leaderAddress, error) {
	cfg := election.pair
	if !election.enabled || platform == nil {
		return nil, nil, fmt.Errorf("pair mode requires -leader-elect on the kubernetes platform")
	}
	if agentServer.InstallationName == "" || election.namespace == "" {
		return nil, nil, fmt.Errorf("pair mode requires -installation-name and the Pod namespace")
	}
	if election.apiListen == "" {
		return nil, nil, fmt.Errorf("pair mode requires -api-listen: the standby must not carry the health and metrics port")
	}
	_, portText, err := net.SplitHostPort(cfg.listenAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("-pair-listen: %w", err)
	}
	port, err := netip.ParseAddrPort("0.0.0.0:" + portText)
	if err != nil || port.Port() == 0 {
		return nil, nil, fmt.Errorf("-pair-listen %q has no port", cfg.listenAddr)
	}
	serverName := agentServer.InstallationName + "-controller." + election.namespace + ".svc"
	dialer, err := pairDialer(cfg, serverName)
	if err != nil {
		return nil, nil, err
	}
	serverTLS, err := pairServerTLS(agentServer.TLSCertFile, agentServer.TLSKeyFile)
	if err != nil {
		return nil, nil, err
	}
	auth, err := agents.Peer(agentauth.PeerConfig{
		Audience:         pairTokenAudience,
		Namespace:        election.namespace,
		ServiceAccount:   agentServer.InstallationName + "-controller",
		InstallationName: agentServer.InstallationName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("configure the pair peer identity: %w", err)
	}
	pods := platform.Client().CoreV1().Pods(election.namespace)
	leader := &leaderAddress{
		self: electionIdentity(),
		port: port.Port(),
		podIP: func(ctx context.Context, name string) (string, error) {
			pod, err := pods.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return "", err
			}
			if pod.Status.PodIP == "" {
				return "", fmt.Errorf("pod %s has no IP yet", name)
			}
			return pod.Status.PodIP, nil
		},
		log: log,
	}
	ports := newPairPorts(serverTLS, auth, leading, leader.get, dialer, log)
	ports.leaderName = leader.name
	return ports, leader, nil
}

// pairTokenAudience is the audience of the token a standby presents on the
// leader's pair port. It differs from the agents' audience, so neither token
// is accepted in the other's place.
const pairTokenAudience = "kubeneuron-controller-pair"

// electionIdentity is this replica's Lease identity: its Pod name.
func electionIdentity() string {
	if identity := os.Getenv("POD_NAME"); identity != "" {
		return identity
	}
	identity, _ := os.Hostname()
	return identity
}
