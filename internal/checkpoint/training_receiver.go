// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/flowcontrol"
)

type TrainingReceiver struct {
	Authenticate func(*http.Request) (*corev1.Pod, error)
	Monitored    func(context.Context, string) bool
	Owner        func(context.Context, *corev1.Pod) (types.TrainingOwner, bool)
	Record       func(context.Context, *corev1.Pod, types.TrainingOwner, TrainingReport, time.Time) error

	senderMu   sync.Mutex
	senders    map[netip.Addr]*senderBudget
	lastSweep  time.Time
	authOnce   sync.Once
	authBudget flowcontrol.RateLimiter
	authSlots  chan struct{}

	mu     sync.Mutex
	window time.Time
	counts map[string]int
}

type senderBudget struct {
	limiter  flowcontrol.RateLimiter
	lastSeen time.Time
}

func (h *TrainingReceiver) allowSender(remote string, now time.Time) bool {
	peer, err := netip.ParseAddrPort(remote)
	if err != nil {
		return false
	}
	addr := peer.Addr().Unmap()
	h.senderMu.Lock()
	defer h.senderMu.Unlock()
	if h.senders == nil {
		h.senders = make(map[netip.Addr]*senderBudget)
	}
	if now.Sub(h.lastSweep) >= time.Minute {
		for ip, budget := range h.senders {
			if now.Sub(budget.lastSeen) >= time.Minute {
				delete(h.senders, ip)
			}
		}
		h.lastSweep = now
	}
	budget := h.senders[addr]
	if budget == nil {
		if len(h.senders) >= 16384 {
			return false
		}
		budget = &senderBudget{limiter: flowcontrol.NewTokenBucketRateLimiter(5, 10)}
		h.senders[addr] = budget
	}
	budget.lastSeen = now
	return budget.limiter.TryAccept()
}

// authStatus answers 503 when the sender could not be checked at all, so a
// worker retries; every other refusal is 401.
func authStatus(err error) int {
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) && status.HTTPStatus() == http.StatusServiceUnavailable {
		return http.StatusServiceUnavailable
	}
	return http.StatusUnauthorized
}

func (h *TrainingReceiver) allow(uid string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counts == nil || now.Sub(h.window) >= time.Minute {
		h.window = now
		h.counts = make(map[string]int)
	}
	if h.counts[uid] >= 60 || (h.counts[uid] == 0 && len(h.counts) >= 16384) {
		return false
	}
	h.counts[uid]++
	return true
}

func (h *TrainingReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// All senders share this budget before any Kubernetes identity lookup.
	h.authOnce.Do(func() {
		h.authBudget = flowcontrol.NewTokenBucketRateLimiter(100, 200)
		h.authSlots = make(chan struct{}, 32)
	})
	if !h.allowSender(r.RemoteAddr, time.Now()) || !h.authBudget.TryAccept() {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	select {
	case h.authSlots <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	pod, err := h.Authenticate(r)
	<-h.authSlots
	if err != nil || pod == nil || pod.UID == "" {
		w.WriteHeader(authStatus(err))
		return
	}
	if !h.allow(string(pod.UID), time.Now()) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	report, status := ReadTrainingReport(w, r)
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	ctx := r.Context()
	if !h.Monitored(ctx, pod.Spec.NodeName) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	owner, ok := h.Owner(ctx, pod)
	if !ok || owner.UID == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if err := h.Record(ctx, pod, owner, report, time.Now().UTC()); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
