// SPDX-License-Identifier: Apache-2.0

package agentauth

import (
	"context"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/lru"

	"github.com/kubeneuron/kubeneuron/internal/metrics"
)

// pendingPodReadInterval is how often the Pod of a token may be read from the
// API because the cache shows it Pending, so that the token of a Pod that does
// not start cannot make the controller read the API at every request.
const pendingPodReadInterval = 10 * time.Second

// pendingPodReads holds, by Pod UID, when each Pod was last read from the API
// because the cache showed it Pending.
type pendingPodReads struct {
	mu   sync.Mutex
	read *lru.Cache
}

func newPendingPodReads() *pendingPodReads {
	return &pendingPodReads{read: lru.New(4096)}
}

// allow reports whether the Pod with uid may be read from the API at now, and
// if so records the read.
func (r *pendingPodReads) allow(uid string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if last, ok := r.read.Get(uid); ok && now.Sub(last.(time.Time)) < pendingPodReadInterval {
		return false
	}
	r.read.Add(uid, now)
	return true
}

// currentPod returns the token's Pod, which the cache shows Pending, as the
// API has it: a new agent asks within moments of starting, and the API may
// show its Pod Running before the cache does. The Pod it reads is checked
// again with tokenPod. If the Pod was read in the last pendingPodReadInterval,
// it returns the cached Pod.
func (a *Authenticator) currentPod(ctx context.Context, cached *corev1.Pod, podName, podUID string) (*corev1.Pod, error) {
	if !a.pendingPods.allow(podUID, a.now()) {
		return cached, nil
	}
	metrics.AgentAuthLiveGets.WithLabelValues("pods").Inc()
	pod, err := a.client.CoreV1().Pods(a.cfg.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, lookupError("Pod", err)
	}
	if err := a.tokenPod(pod, podUID); err != nil {
		return nil, err
	}
	return pod, nil
}
