// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/pair"
)

const (
	// pairCheckInterval spaces the standby's checks of its path to the
	// leader's pair port.
	pairCheckInterval = 5 * time.Second
	// pairUnreadyAfter is how long the checks must fail in a row before the
	// standby stops being ready. It is longer than a change of leader takes
	// (the Lease expiring and the standby winning it), so a failover never
	// makes the surviving replica unready. With the readiness probe on top,
	// a standby that cannot reach the leader stays ready for more than a
	// minute; docs/operations.md says so, so change it there if this shrinks.
	pairUnreadyAfter = 45 * time.Second
)

// pairHealth follows whether this standby can carry connections to the
// leader. A standby that is ready but cannot reach the leader would drop
// every connection the Service sends it: a NetworkPolicy that blocks the
// pair port, a CNI that rewrites the source address between Pods, or a
// certificate the leader's CA no longer signs.
type pairHealth struct {
	check  func(context.Context, netip.AddrPort) error
	leader func() (netip.AddrPort, bool)
	// leaderName is the leader's Pod, for the log.
	leaderName func() string
	leading    func() bool
	now        func() time.Time
	log        *slog.Logger

	mu           sync.Mutex
	target       netip.AddrPort
	failingSince time.Time
	lastErr      error
	unready      bool
}

func (h *pairHealth) run(ctx context.Context) {
	ticker := time.NewTicker(pairCheckInterval)
	defer ticker.Stop()
	for {
		h.probe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *pairHealth) probe(ctx context.Context) {
	addr, ok := h.leader()
	if h.leading() || !ok {
		// Leading, or no leader to reach: nothing to carry connections to,
		// and the failover itself must not count against the path.
		h.record(netip.AddrPort{}, nil)
		return
	}
	h.record(addr, h.check(ctx, addr))
}

func (h *pairHealth) record(addr netip.AddrPort, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if addr != h.target {
		h.target, h.failingSince = addr, time.Time{}
	}
	if err == nil {
		if h.unready && h.log != nil {
			h.log.Info("standby reaches the leader's pair port again; ready")
		}
		h.failingSince, h.lastErr, h.unready = time.Time{}, nil, false
		return
	}
	now := h.now()
	if h.failingSince.IsZero() {
		h.failingSince = now
	}
	h.lastErr = err
	if !h.unready && now.Sub(h.failingSince) >= pairUnreadyAfter {
		h.unready = true
		if h.log != nil {
			name := addr.Addr().String()
			if h.leaderName != nil && h.leaderName() != "" {
				name = h.leaderName()
			}
			h.log.Warn(fmt.Sprintf("this standby is not ready: it cannot reach the leader %s on port %d (%s). Check that no NetworkPolicy blocks port %d between the controller pods",
				name, addr.Port(), checkFailure(err), addr.Port()),
				"leader_address", addr.String(), "failing_for", now.Sub(h.failingSince).Round(time.Second).String(), "err", err)
		}
	}
}

// err is the reason this standby is not ready, or nil.
func (h *pairHealth) err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.unready {
		return nil
	}
	return fmt.Errorf("cannot reach the leader's pair port at %s: %w", h.target, h.lastErr)
}

// checkFailure names why a check failed in the words an operator looks for.
func checkFailure(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, pair.ErrRefusedByLeader):
		return "peer rejected: the leader's log says why, under \"pair connection refused\""
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, pair.ErrTLS):
		return "TLS handshake failed: check the controller server CA and certificate"
	default:
		return err.Error()
	}
}
