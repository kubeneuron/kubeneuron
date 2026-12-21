// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// While the controller starts, liveness is answered and every other request
// is refused with why: first the store migration, then the rest of the
// start. Once the routes serve, they answer everything, /healthz too.
func TestStartingHandlerAnswersLivenessUntilTheRoutesServe(t *testing.T) {
	h := newStartingHandler(storeMigrationInProgress)
	ask := func(method, path string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec.Code, rec.Body.String()
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if code, _ := ask(method, "/healthz"); code != http.StatusOK {
			t.Fatalf("%s /healthz during the migration = %d, want 200", method, code)
		}
	}
	for _, path := range []string{"/readyz", "/api/v1/incidents", "/metrics"} {
		if code, body := ask(http.MethodGet, path); code != http.StatusServiceUnavailable || body != "store migration in progress\n" {
			t.Fatalf("GET %s during the migration = %d %q, want 503 and why", path, code, body)
		}
	}
	if code, _ := ask(http.MethodPost, "/healthz"); code != http.StatusServiceUnavailable {
		t.Fatalf("POST /healthz = %d, want 503", code)
	}

	h.starting(controllerStarting)
	if code, _ := ask(http.MethodGet, "/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz after the store opened = %d, want 200", code)
	}
	if code, body := ask(http.MethodGet, "/readyz"); code != http.StatusServiceUnavailable || body != "controller is starting\n" {
		t.Fatalf("/readyz after the store opened = %d %q, want 503 and why", code, body)
	}

	routes := http.NewServeMux()
	routes.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ready") })
	routes.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h.serve(routes)
	if code, body := ask(http.MethodGet, "/readyz"); code != http.StatusOK || body != "ready" {
		t.Fatalf("/readyz once serving = %d %q, want the routes' answer", code, body)
	}
	if code, _ := ask(http.MethodGet, "/healthz"); code != http.StatusTeapot {
		t.Fatalf("/healthz once serving = %d, want the routes' answer", code)
	}
}

// The public listener serves from the moment listenPublic returns, with TLS
// when a certificate is given. A certificate it cannot read and an address
// it cannot bind are errors at once, not after the store has opened.
func TestListenPublicServesBeforeItReturns(t *testing.T) {
	h := newStartingHandler(storeMigrationInProgress)

	t.Run("http", func(t *testing.T) {
		server, done, err := listenPublic("127.0.0.1:0", "", "", h, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get("http://" + server.Addr + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/healthz = %d, want 200", resp.StatusCode)
		}
		if _, _, err := listenPublic(server.Addr, "", "", h, slog.New(slog.DiscardHandler)); err == nil {
			t.Fatal("a second listener on the same address must fail at once")
		}
		if err := server.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("a listener shut down ends with %v, want nil", err)
		}
	})

	t.Run("https", func(t *testing.T) {
		certFile, keyFile, pool := selfSignedCertificate(t)
		server, done, err := listenPublic("127.0.0.1:0", certFile, keyFile, h, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
		resp, err := client.Get("https://" + server.Addr + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 {
			t.Fatalf("/healthz = %d over %+v, want 200 over TLS 1.3", resp.StatusCode, resp.TLS)
		}
		_ = server.Close()
		if err := <-done; err != nil {
			t.Fatalf("a listener closed ends with %v, want nil", err)
		}
	})

	t.Run("failed handshake", func(t *testing.T) {
		certFile, keyFile, _ := selfSignedCertificate(t)
		lines := make(chan string, 1)
		log := slog.New(slog.NewJSONHandler(lineWriter(lines), nil))
		server, _, err := listenPublic("127.0.0.1:0", certFile, keyFile, h, log)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = server.Close() }()
		conn, err := net.Dial("tcp", server.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.Write([]byte("not a TLS client hello\n")); err != nil {
			t.Fatal(err)
		}
		select {
		case line := <-lines:
			if !strings.Contains(line, "TLS handshake error") || strings.Contains(line, "127.0.0.1") {
				t.Fatalf("logged %s, want the handshake error without the client's address", line)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the failed handshake was not logged")
		}
	})

	t.Run("certificate missing", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "tls.crt")
		if _, _, err := listenPublic("127.0.0.1:0", missing, missing, h, slog.New(slog.DiscardHandler)); err == nil {
			t.Fatal("a certificate that cannot be read must fail at once")
		}
	})
}

func selfSignedCertificate(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "kubeneuron-controller"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

type lineWriter chan string

func (w lineWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}
