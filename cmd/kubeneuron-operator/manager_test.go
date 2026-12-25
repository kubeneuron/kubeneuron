// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

// leaseServer is an API server with Leases only, and the Collector of the
// operator. It keeps the order of what it saw.
type leaseServer struct {
	mu     sync.Mutex
	lease  *coordinationv1.Lease
	events []string
}

func (s *leaseServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

func (s *leaseServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, err := io.ReadAll(req.Body)
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case strings.HasPrefix(req.URL.Path, "/v1/metrics"):
		s.events = append(s.events, "push")
		return
	case !strings.Contains(req.URL.Path, "/leases"):
		// Events of the election, which nothing here waits for.
		http.NotFound(w, req)
		return
	case req.Method != http.MethodGet:
		lease := &coordinationv1.Lease{}
		if err := json.Unmarshal(body, lease); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		event := "take"
		if s := lease.Spec.LeaseDurationSeconds; s != nil && *s == int32(leaderexport.HandOver/time.Second) {
			event = "release"
		}
		if n := len(s.events); n == 0 || s.events[n-1] != event {
			s.events = append(s.events, event)
		}
		s.lease = lease
	case s.lease == nil:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.lease)
}

// The manager that main runs leads through the Lease, and its export is tied
// to it: the last values go out while the Lease is held. Without leader
// election there is no Lease and nothing holds the export back.
func TestManagerTiesTheExportToTheElection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		elects bool
		want   []string
	}{
		{"with leader election", true, []string{"take", "push", "release"}},
		{"without leader election", false, []string{"push"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &leaseServer{}
			server := httptest.NewServer(api)
			defer server.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)
			t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", hourly)
			options := leaderElection(tc.elects, "kube-neuron")
			options.Metrics = metricsserver.Options{BindAddress: "0"}
			options.HealthProbeBindAddress = "0"
			ctx, stop := context.WithCancelCause(context.Background())
			defer stop(nil)
			exited := make(chan int, 1)
			mgr, export, err := newManager(ctx, stop, &rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}}, options, func(code int) { exited <- code })
			if err != nil {
				t.Fatal(err)
			}
			if (export != nil) != tc.elects {
				t.Fatalf("the export is tied to an election: %v, want %v", export != nil, tc.elects)
			}
			registry := prometheus.NewRegistry()
			registry.MustRegister(prometheus.NewCounter(prometheus.CounterOpts{Name: "test_total", Help: "test"}))
			ended := make(chan error, 1)
			go func() {
				ended <- start(ctx, stop, mgr, export, telemetry.Options{ServiceName: "kubeneuron-operator", Gatherer: registry, Registerer: registry})
			}()
			select {
			case <-mgr.Elected():
			case <-time.After(30 * time.Second):
				t.Fatal("the operator does not lead")
			}
			stop(nil)
			select {
			case err := <-ended:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the operator did not stop")
			}
			if len(exited) != 0 {
				t.Error("the process was ended at once, while the manager stopped by itself")
			}
			if got := api.seen(); !slices.Equal(got, tc.want) {
				t.Fatalf("events = %v, want %v", got, tc.want)
			}
		})
	}
}

// The error of a manager that cannot be made says which part failed.
func TestManagerReportsTheFailedPart(t *testing.T) {
	for want, change := range map[string]func(*ctrl.Options){
		"creating manager: ":           func(o *ctrl.Options) { o.HealthProbeBindAddress = "no address" },
		"setting up leader election: ": func(o *ctrl.Options) { o.LeaderElectionID = "" },
	} {
		options := leaderElection(true, "kube-neuron")
		options.Metrics = metricsserver.Options{BindAddress: "0"}
		options.HealthProbeBindAddress = "0"
		change(&options)
		if _, _, err := newManager(t.Context(), func(error) {}, &rest.Config{Host: "http://127.0.0.1:1"}, options, func(int) {}); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("newManager returned %v, want an error that begins with %q", err, want)
		}
	}
}

// The times of the election decide how long the installations are without a
// leader, and the export takes its margin from them.
func TestOperatorElectionTimes(t *testing.T) {
	o := leaderElection(true, "kube-neuron")
	if *o.LeaseDuration != 15*time.Second || *o.RenewDeadline != 10*time.Second || !o.LeaderElectionReleaseOnCancel {
		t.Fatalf("Lease %v, renewal within %v, release %v; want 15 s, 10 s and true", *o.LeaseDuration, *o.RenewDeadline, o.LeaderElectionReleaseOnCancel)
	}
}
