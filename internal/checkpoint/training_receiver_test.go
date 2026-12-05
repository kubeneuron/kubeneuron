// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/flowcontrol"
)

func TestTrainingReceiverLimitsEachPod(t *testing.T) {
	h := new(TrainingReceiver)
	now := time.Now()
	for range 60 {
		if !h.allow("first", now) {
			t.Fatal("initial budget exhausted early")
		}
	}
	if h.allow("first", now) || !h.allow("second", now) || !h.allow("first", now.Add(time.Minute)) {
		t.Fatal("incorrect pod budget or window rollover")
	}
}

func TestTrainingReceiverAuthorizesBeforeRecording(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "worker", Namespace: "training"}, Spec: corev1.PodSpec{NodeName: "node"}}
	owner := types.TrainingOwner{UID: "verified-job"}
	const progress = `{"kind":"progress","step":0}`
	for _, tc := range []struct {
		name, body                      string
		authenticated, monitored, owned bool
		status                          int
	}{
		{"invalid token", progress, false, true, true, 401},
		{"unregistered node", progress, true, false, true, 403},
		{"unverified owner", progress, true, true, false, 403},
		{"client supplied job", `{"kind":"progress","step":0,"job":"other"}`, true, true, true, 400},
		{"verified worker", progress, true, true, true, 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := time.Now()
			writes := 0
			h := TrainingReceiver{
				Authenticate: func(*http.Request) (*corev1.Pod, error) {
					if !tc.authenticated {
						return nil, errors.New("private token details")
					}
					return pod, nil
				},
				Monitored: func(_ context.Context, node string) bool { return node == pod.Spec.NodeName && tc.monitored },
				Owner: func(_ context.Context, sender *corev1.Pod) (types.TrainingOwner, bool) {
					return owner, sender == pod && tc.owned
				},
				Record: func(_ context.Context, sender *corev1.Pod, target types.TrainingOwner, report TrainingReport, at time.Time) error {
					writes++
					if sender != pod || target != owner || report.Step == nil || *report.Step != 0 || at.Before(before) || at.After(time.Now()) {
						t.Fatal("unexpected report identity, step or receive time")
					}
					return nil
				},
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)))
			if response.Code != tc.status || response.Body.Len() != 0 {
				t.Fatalf("status %d, body %q", response.Code, response.Body.String())
			}
			wantWrites := 0
			if tc.status == http.StatusNoContent {
				wantWrites = 1
			}
			if writes != wantWrites {
				t.Fatalf("writes %d, want %d", writes, wantWrites)
			}
		})
	}
}

func TestTrainingReceiverLimitsBeforeAuthentication(t *testing.T) {
	calls := 0
	h := TrainingReceiver{Authenticate: func(*http.Request) (*corev1.Pod, error) {
		calls++
		return nil, errors.New("invalid credentials")
	}}
	h.authOnce.Do(func() {
		h.authBudget = flowcontrol.NewTokenBucketRateLimiter(0, 1)
		h.authSlots = make(chan struct{}, 32)
	})
	for _, want := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/training/reports", nil))
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
	if calls != 1 {
		t.Fatalf("authentication called %d times", calls)
	}
}

func TestTrainingReceiverLimitsConcurrentAuthentication(t *testing.T) {
	entered := make(chan struct{}, 32)
	release := make(chan struct{})
	finished := make(chan int, 32)
	h := TrainingReceiver{Authenticate: func(*http.Request) (*corev1.Pod, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("invalid token")
	}}
	request := func(i int) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/training/reports", nil)
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := range 32 {
		go func() { finished <- request(i) }()
	}
	for range 32 {
		<-entered
	}
	if code := request(32); code != http.StatusTooManyRequests {
		t.Errorf("overflow status %d", code)
	}
	close(release)
	for range 32 {
		if code := <-finished; code != http.StatusUnauthorized {
			t.Errorf("authentication status %d", code)
		}
	}
	if code := request(32); code != http.StatusUnauthorized {
		t.Fatalf("released slot status %d", code)
	}
}

func TestTrainingReceiverLimitsNoisySender(t *testing.T) {
	calls := 0
	h := TrainingReceiver{Authenticate: func(*http.Request) (*corev1.Pod, error) { calls++; return nil, errors.New("invalid token") }}
	check := func(addr string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: status %d, want %d", addr, w.Code, want)
		}
	}
	for i := range 10 {
		check(fmt.Sprintf("192.0.2.1:%d", 1234+i), http.StatusUnauthorized)
	}
	check("192.0.2.1:9999", http.StatusTooManyRequests)
	check("192.0.2.2:9999", http.StatusUnauthorized)
	if calls != 11 {
		t.Fatalf("authentication calls %d", calls)
	}
}

type statusError int

func (e statusError) Error() string   { return "status" }
func (e statusError) HTTPStatus() int { return int(e) }

func TestTrainingReceiverAnswers503WhenTheTokenCannotBeChecked(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{statusError(http.StatusServiceUnavailable), http.StatusServiceUnavailable},
		{fmt.Errorf("wrapped: %w", statusError(http.StatusServiceUnavailable)), http.StatusServiceUnavailable},
		{statusError(http.StatusForbidden), http.StatusUnauthorized},
		{errors.New("invalid token"), http.StatusUnauthorized},
	} {
		h := TrainingReceiver{Authenticate: func(*http.Request) (*corev1.Pod, error) { return nil, tc.err }}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/training/reports", strings.NewReader(`{"kind":"progress","step":0}`)))
		if rec.Code != tc.want || rec.Body.Len() != 0 {
			t.Errorf("%v: got %d %q, want %d and no body", tc.err, rec.Code, rec.Body.String(), tc.want)
		}
	}
}
