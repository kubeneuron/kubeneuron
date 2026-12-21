// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/serverlog"
)

// Why the public listener refuses a request while the controller starts.
const (
	storeMigrationInProgress = "store migration in progress"
	controllerStarting       = "controller is starting"
)

// startingHandler serves the public listener from before the store opens
// until the controller's routes take over. Liveness asks /healthz, which
// answers at once: a store migration takes as long as the store is large, and
// a restart during one rolls it back and begins it again the next time. Every
// other request is refused with why, so readiness waits and a client is told.
type startingHandler struct {
	routes atomic.Pointer[http.Handler]
	reason atomic.Pointer[string]
}

func newStartingHandler(reason string) *startingHandler {
	h := &startingHandler{}
	h.starting(reason)
	return h
}

// starting sets why requests are refused until serve.
func (h *startingHandler) starting(reason string) { h.reason.Store(&reason) }

// serve hands every later request to routes.
func (h *startingHandler) serve(routes http.Handler) { h.routes.Store(&routes) }

func (h *startingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if routes := h.routes.Load(); routes != nil {
		(*routes).ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	}
	http.Error(w, *h.reason.Load(), http.StatusServiceUnavailable)
}

// listenPublic starts the public listener on handler, with TLS when a
// certificate is given. The address is bound and the certificate read before
// it returns, so that neither fails unseen while the store opens; the channel
// receives what ends the listener.
func listenPublic(addr, certFile, keyFile string, handler http.Handler, log *slog.Logger) (*http.Server, <-chan error, error) {
	server := &http.Server{
		ErrorLog:          serverlog.New(log),
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaders,
	}
	if certFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, nil, fmt.Errorf("public TLS: %w", err)
		}
		server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("public listener: %w", err)
	}
	server.Addr = listener.Addr().String()
	done := make(chan error, 1)
	go func() {
		if certFile != "" {
			done <- serve("public HTTPS", server.ServeTLS(listener, "", ""))
		} else {
			done <- serve("public HTTP", server.Serve(listener))
		}
	}()
	return server, done, nil
}
