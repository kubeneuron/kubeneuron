// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// backupFunc is a BackupStore whose snapshot each test scripts.
type backupFunc func(ctx context.Context, path string) error

func (f backupFunc) BackupTo(ctx context.Context, path string) error { return f(ctx, path) }

func (backupFunc) AppendOperationalAudit(context.Context, *types.OperationalAuditEvent) error {
	return nil
}

// backupContent is what a scripted snapshot holds: a pattern long enough to
// show any byte out of place.
func backupContent(size int) []byte {
	return bytes.Repeat([]byte("kubeneuron-snapshot\n"), size/20+1)[:size]
}

func writeSnapshot(path string, size int) error {
	return os.WriteFile(path, backupContent(size), 0o600)
}

// heldSnapshot is a BackupStore whose first snapshot writes part of a copy,
// says it started and runs until its context ends, as VACUUM INTO does, or
// until Finish; the snapshots after it write a small copy at once.
type heldSnapshot struct {
	calls    atomic.Int32
	started  chan struct{}
	ended    chan error
	finish   chan struct{}
	finished sync.Once
}

func (h *heldSnapshot) BackupTo(ctx context.Context, path string) error {
	if h.calls.Add(1) > 1 {
		return writeSnapshot(path, 1024)
	}
	if err := writeSnapshot(path, 1<<20); err != nil {
		return err
	}
	h.started <- struct{}{}
	select {
	case <-ctx.Done():
		h.ended <- ctx.Err()
		return ctx.Err()
	case <-h.finish:
		return nil
	}
}

func (*heldSnapshot) AppendOperationalAudit(context.Context, *types.OperationalAuditEvent) error {
	return nil
}

// Finish lets the held snapshot complete.
func (h *heldSnapshot) Finish() { h.finished.Do(func() { close(h.finish) }) }

// heldBackupServer serves a held snapshot. The test's end finishes the
// snapshot before the server's Close waits for it, so a snapshot whose
// context does not end fails the test instead of hanging it.
func heldBackupServer(t *testing.T, stop context.Context, h2 bool) (*heldSnapshot, *Server, *httptest.Server, string) {
	t.Helper()
	h := &heldSnapshot{started: make(chan struct{}, 1), ended: make(chan error, 1), finish: make(chan struct{})}
	s, srv, dir := backupServer(t, stop, h, h2, 100*time.Millisecond)
	// Cleanups run last registered first: this one before the server's Close.
	t.Cleanup(h.Finish)
	return h, s, srv, dir
}

// within receives from ch, or fails the test with what after d.
func within[T any](t *testing.T, ch <-chan T, d time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(d):
		t.Fatalf("%s (waited %v)", what, d)
		panic("unreachable")
	}
}

// backupServer serves s on a real listener with the given write timeout,
// over HTTP/2 with TLS when h2 is set.
func backupServer(t *testing.T, stop context.Context, store BackupStore, h2 bool, writeTimeout time.Duration) (*Server, *httptest.Server, string) {
	t.Helper()
	return wrappedBackupServer(t, stop, store, h2, writeTimeout, func(routes http.Handler) http.Handler { return routes })
}

// wrappedBackupServer is backupServer with wrap around s's routes, where a
// middleware would be.
func wrappedBackupServer(t *testing.T, stop context.Context, store BackupStore, h2 bool, writeTimeout time.Duration, wrap func(http.Handler) http.Handler) (*Server, *httptest.Server, string) {
	t.Helper()
	s := New(&registrationBackend{})
	s.EnableOperatorAPI(&fakeOperator{}, "secret")
	dir := t.TempDir()
	s.SetBackupStore(stop, store, dir)
	srv := httptest.NewUnstartedServer(wrap(s.Routes()))
	srv.Config.WriteTimeout = writeTimeout
	srv.Config.ReadTimeout = writeTimeout
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if h2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return s, srv, dir
}

func backupRequest(t *testing.T, ctx context.Context, srv *httptest.Server) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/backup", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	return req
}

func protocolName(h2 bool) string {
	if h2 {
		return "HTTP/2"
	}
	return "HTTP/1.1"
}

// waitBackupEnded waits until the backup in progress has given up its slot
// and removed its temporary copy.
func waitBackupEnded(t *testing.T, s *Server, dir string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.backupSlot) == 0 && len(entries) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %v: backup slot held %d, %d file(s) left in the backup directory", timeout, len(s.backupSlot), len(entries))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// One backup after another goes through at once.
func assertNextBackupSucceeds(t *testing.T, srv *httptest.Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := srv.Client().Do(backupRequest(t, ctx, srv))
	if err != nil {
		t.Fatalf("the next backup: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || !bytes.Equal(body, backupContent(len(body))) || len(body) == 0 {
		t.Fatalf("the next backup: status %d, %d bytes", resp.StatusCode, len(body))
	}
}

// A snapshot and a download that each take longer than the server's write
// timeout still deliver the whole copy, over either protocol.
func TestBackupOutlastsTheServerWriteTimeout(t *testing.T) {
	const size = 4 << 20
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName(h2), func(t *testing.T) {
			snapshot := backupFunc(func(ctx context.Context, path string) error {
				select {
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
				return writeSnapshot(path, size)
			})
			s, srv, dir := backupServer(t, context.Background(), snapshot, h2, 100*time.Millisecond)
			resp, err := srv.Client().Do(backupRequest(t, context.Background(), srv))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK || resp.ProtoMajor != map[bool]int{false: 1, true: 2}[h2] {
				t.Fatalf("status %d over %s", resp.StatusCode, resp.Proto)
			}
			// Read slowly: the download takes several write timeouts.
			var got bytes.Buffer
			chunk := make([]byte, 64<<10)
			for {
				n, err := resp.Body.Read(chunk)
				got.Write(chunk[:n])
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("after %d bytes: %v", got.Len(), err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if resp.ContentLength != size || !bytes.Equal(got.Bytes(), backupContent(size)) {
				t.Fatalf("Content-Length %d, received %d bytes, want %d", resp.ContentLength, got.Len(), size)
			}
			waitBackupEnded(t, s, dir, 5*time.Second)
		})
	}
}

// A client that stops reading is cut off once a chunk makes no progress
// within the idle limit, and the copy is removed. The snapshot is larger
// than what the client's buffers and an HTTP/2 stream window take in.
func TestBackupEndsADownloadThatStopsProgressing(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName(h2), func(t *testing.T) {
			snapshot := backupFunc(func(_ context.Context, path string) error { return writeSnapshot(path, 64<<20) })
			s, srv, dir := backupServer(t, context.Background(), snapshot, h2, 100*time.Millisecond)
			s.backupIdle = 300 * time.Millisecond
			resp, err := srv.Client().Do(backupRequest(t, context.Background(), srv))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			waitBackupEnded(t, s, dir, 10*time.Second)
			assertNextBackupSucceeds(t, srv)
		})
	}
}

// A client that goes away during the snapshot, before it has received
// anything, interrupts the snapshot: the copy is removed and the next backup
// can start at once.
func TestBackupStopsWhenTheClientLeavesDuringTheSnapshot(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName(h2), func(t *testing.T) {
			snapshot, s, srv, dir := heldBackupServer(t, context.Background(), h2)
			ctx, leave := context.WithCancel(context.Background())
			req := backupRequest(t, ctx, srv)
			done := make(chan error, 1)
			go func() {
				resp, err := srv.Client().Do(req)
				if err == nil {
					_ = resp.Body.Close()
					err = fmt.Errorf("status %d", resp.StatusCode)
				}
				done <- err
			}()
			within(t, snapshot.started, 10*time.Second, "the snapshot did not start")
			leave()
			if err := within(t, done, 5*time.Second, "the request did not return"); !errors.Is(err, context.Canceled) {
				t.Fatalf("client request = %v, want it cancelled", err)
			}
			if err := within(t, snapshot.ended, 5*time.Second, "the snapshot went on after the client left"); !errors.Is(err, context.Canceled) {
				t.Fatalf("snapshot context ended with %v", err)
			}
			waitBackupEnded(t, s, dir, 5*time.Second)
			assertNextBackupSucceeds(t, srv)
		})
	}
}

// The controller stopping, or losing its leadership, interrupts a snapshot
// in progress: the copy is removed, WaitBackup returns, and no backup starts
// afterwards.
func TestBackupStopsWithTheController(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName(h2), func(t *testing.T) {
			stop, stopController := context.WithCancel(context.Background())
			snapshot, s, srv, dir := heldBackupServer(t, stop, h2)
			req := backupRequest(t, context.Background(), srv)
			done := make(chan int, 1)
			go func() {
				resp, err := srv.Client().Do(req)
				if err != nil {
					done <- 0
					return
				}
				_ = resp.Body.Close()
				done <- resp.StatusCode
			}()
			within(t, snapshot.started, 10*time.Second, "the snapshot did not start")
			stopController()
			if err := within(t, snapshot.ended, 5*time.Second, "the snapshot went on after the controller stopped"); !errors.Is(err, context.Canceled) {
				t.Fatalf("snapshot context ended with %v", err)
			}
			if code := within(t, done, 5*time.Second, "the interrupted backup did not answer"); code != http.StatusInternalServerError {
				t.Fatalf("the interrupted backup answered %d, want 500", code)
			}
			if !s.WaitBackup(5 * time.Second) {
				t.Fatal("WaitBackup: the backup did not end")
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("%d file(s) left in the backup directory", len(entries))
			}
			resp, err := srv.Client().Do(backupRequest(t, context.Background(), srv))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("a backup after WaitBackup: status %d, want 503", resp.StatusCode)
			}
		})
	}
}

// A panic during the snapshot still frees the slot and removes the copy.
func TestBackupFreesItsSlotAfterAPanic(t *testing.T) {
	var calls atomic.Int32
	snapshot := backupFunc(func(_ context.Context, path string) error {
		if err := writeSnapshot(path, 1024); err != nil {
			return err
		}
		if calls.Add(1) == 1 {
			panic("snapshot")
		}
		return nil
	})
	s, srv, dir := backupServer(t, context.Background(), snapshot, false, 100*time.Millisecond)
	if resp, err := srv.Client().Do(backupRequest(t, context.Background(), srv)); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("the panicking backup answered %d", resp.StatusCode)
	}
	waitBackupEnded(t, s, dir, 5*time.Second)
	assertNextBackupSucceeds(t, srv)
}

// A second backup while one is in progress is told when to retry, which
// curl --retry honours; the first is not disturbed.
func TestBackupAnswersASecondRequestWithRetryAfter(t *testing.T) {
	snapshot, s, srv, dir := heldBackupServer(t, context.Background(), false)
	req := backupRequest(t, context.Background(), srv)
	first := make(chan int, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err != nil {
			first <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		first <- resp.StatusCode
	}()
	within(t, snapshot.started, 10*time.Second, "the first snapshot did not start")
	resp, err := srv.Client().Do(backupRequest(t, context.Background(), srv))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" ||
		!strings.Contains(string(body), "another backup is in progress") {
		t.Fatalf("second backup: %d, Retry-After %q, %q", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	snapshot.Finish()
	if code := within(t, first, 5*time.Second, "the first backup did not answer"); code != http.StatusOK {
		t.Fatalf("first backup: status %d", code)
	}
	waitBackupEnded(t, s, dir, 5*time.Second)
	assertNextBackupSucceeds(t, srv)
}

// A copy left by a controller that was killed during a snapshot is removed
// by the next backup, with the rollback journal SQLite left beside it.
func TestBackupRemovesACopyLeftByAKilledController(t *testing.T) {
	s, srv, dir := backupServer(t, context.Background(), backupFunc(func(_ context.Context, path string) error {
		return writeSnapshot(path, 1024)
	}), false, time.Second)
	for _, name := range []string{".backup-20260101T000000Z-1.db", ".backup-20260101T000000Z-1.db-journal"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	assertNextBackupSucceeds(t, srv)
	waitBackupEnded(t, s, dir, 5*time.Second)
}

// lockedBuffer collects what the server's goroutines log.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog collects what the server logs until the test ends.
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	logged := &lockedBuffer{}
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(saved) })
	return logged
}

const hiddenDeadlineWarning = "setting the backup write deadline failed"

// hideDeadlines wraps each writer as a middleware does that has no Unwrap:
// the writer's deadlines are out of reach.
func hideDeadlines(routes http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routes.ServeHTTP(struct{ http.ResponseWriter }{w}, r)
	})
}

// A writer that hides its deadlines is logged once per backup, however many
// chunks the download sends; the writer the server hands over is not, nor
// a writer outside a server, which has no deadlines.
func TestBackupWarnsOnceAboutAWriterThatHidesItsDeadlines(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, hidden := range []bool{false, true} {
			name := protocolName(h2) + map[bool]string{false: ", the server's writer", true: ", a wrapper without Unwrap"}[hidden]
			t.Run(name, func(t *testing.T) {
				logged := captureLog(t)
				wrap := func(routes http.Handler) http.Handler { return routes }
				if hidden {
					wrap = hideDeadlines
				}
				snapshot := backupFunc(func(_ context.Context, path string) error { return writeSnapshot(path, 4*backupChunk) })
				s, srv, dir := wrappedBackupServer(t, context.Background(), snapshot, h2, 0, wrap)
				assertNextBackupSucceeds(t, srv)
				waitBackupEnded(t, s, dir, 5*time.Second)
				want := map[bool]int{false: 0, true: 1}[hidden]
				if got := strings.Count(logged.String(), hiddenDeadlineWarning); got != want {
					t.Fatalf("%d warning(s), want %d; log:\n%s", got, want, logged.String())
				}
			})
		}
	}
	t.Run("a recorder", func(t *testing.T) {
		logged := captureLog(t)
		s := New(&registrationBackend{})
		s.EnableOperatorAPI(&fakeOperator{}, "secret")
		s.SetBackupStore(context.Background(), backupFunc(func(_ context.Context, path string) error {
			return writeSnapshot(path, 4*backupChunk)
		}), t.TempDir())
		rec := httptest.NewRecorder()
		s.Routes().ServeHTTP(rec, operatorRequest("GET", "/api/v1/backup", "secret", ""))
		if rec.Code != http.StatusOK || rec.Body.Len() != 4*backupChunk || strings.Contains(logged.String(), hiddenDeadlineWarning) {
			t.Fatalf("status %d, %d bytes; log:\n%s", rec.Code, rec.Body.Len(), logged.String())
		}
	})
}
