// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func stubResponse(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// askingToWait is resp with a Retry-After header, as a proxy in front of the
// controller may send.
func askingToWait(resp *http.Response) *http.Response {
	resp.Header.Set("Retry-After", "30")
	return resp
}

// registrationAnswer answers a request of the agent as a controller that is
// up: both registration capabilities, and 204 to anything else.
func registrationAnswer(req *http.Request) *http.Response {
	if req.Method == http.MethodGet {
		switch req.URL.Path {
		case types.AgentRegistrationV2Path:
			return stubResponse(http.StatusOK, types.AgentRegistrationV2Protocol+"\n")
		case types.AgentRegistrationPath:
			return stubResponse(http.StatusOK, types.AgentRegistrationProtocol+"\n")
		}
	}
	return stubResponse(http.StatusNoContent, "")
}

// refused is how a request to a controller that is down fails. The error
// names the address of the Service, which must not reach the log line.
func refused() error {
	return &net.OpError{
		Op:   "dial",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.IPv4(10, 96, 0, 1), Port: 8443},
		Err:  &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}
}

// logLines returns the JSON log lines with the message msg.
func logLines(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line %q: %v", raw, err)
		}
		if line["msg"] == msg {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestRegistrationRetryDelay(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failed       int
		interval     time.Duration
		lower, upper time.Duration
	}{
		{"first failure", 1, defaultRegistrationInterval, time.Second, 3 * time.Second},
		{"second failure", 2, defaultRegistrationInterval, 2 * time.Second, 6 * time.Second},
		{"third failure reaches the ceiling", 3, defaultRegistrationInterval, 4 * time.Second, 8 * time.Second},
		{"later failures stay at the ceiling", 50, defaultRegistrationInterval, 4 * time.Second, 8 * time.Second},
		{"never longer than a short interval", 3, 5 * time.Second, 2500 * time.Millisecond, 5 * time.Second},
		{"never longer than a tiny interval", 1, 5 * time.Millisecond, 2500 * time.Microsecond, 5 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, draw := range []float64{0, 0.5, 1} {
				want := tc.lower + time.Duration(float64(tc.upper-tc.lower)*draw)
				if got := registrationRetryDelay(tc.failed, tc.interval, draw); got != want {
					t.Errorf("draw %g: got %v, want %v", draw, got, want)
				}
			}
		})
	}
}

// While the controller does not answer, the agent registers again after 2, 4
// and then every 8 seconds, give or take a half but never longer than 8
// seconds, without the v1 probe, and once it is acknowledged it leaves
// registering to the ticks again.
func TestHeartbeatRetriesSoonerWhileTheControllerIsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		a := newTestAgent(t, "http://controller.test", &testClock{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		a.now = time.Now
		a.cfg.RegistrationInterval = defaultRegistrationInterval
		a.cfg.RegistrationStaleAfter = defaultRegistrationStaleAfter
		const failing = 5
		var tries []time.Time
		v1Probes := 0
		a.client.Transport = pollTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && req.URL.Path == types.AgentRegistrationPath {
				v1Probes++
			}
			if req.Method == http.MethodGet && req.URL.Path == types.AgentRegistrationV2Path {
				tries = append(tries, time.Now())
			}
			if n := len(tries); n > 1 && n <= 1+failing {
				return nil, refused()
			}
			return registrationAnswer(req), nil
		})

		if failed, soon := a.heartbeat(t.Context(), 0); failed != 0 || soon != nil {
			t.Fatalf("acknowledged heartbeat = %d, %v; want 0, nil", failed, soon)
		}
		failed, soon := a.heartbeat(t.Context(), 0)
		for soon != nil {
			<-soon
			failed, soon = a.heartbeat(t.Context(), failed)
		}
		if failed != 0 {
			t.Fatalf("failed registrations = %d once acknowledged, want 0", failed)
		}
		if len(tries) != 2+failing {
			t.Fatalf("registration tries = %d, want %d", len(tries), 2+failing)
		}
		for i, bounds := range [][2]time.Duration{
			{time.Second, 3 * time.Second},
			{2 * time.Second, 6 * time.Second},
			{4 * time.Second, 8 * time.Second},
			{4 * time.Second, 8 * time.Second},
			{4 * time.Second, 8 * time.Second},
		} {
			if gap := tries[i+2].Sub(tries[i+1]); gap < bounds[0] || gap > bounds[1] {
				t.Errorf("try %d came %v after the one before, want %v to %v", i+2, gap, bounds[0], bounds[1])
			}
		}
		if v1Probes != 0 {
			t.Errorf("v1 capability probes = %d, want none while the controller does not answer", v1Probes)
		}

		failures := logLines(t, &logs, "controller registration failed, will retry")
		if len(failures) != 1 || failures[0]["reason"] != "the controller refused the connection" {
			t.Errorf("failure lines = %v, want one with the reason; logs: %s", failures, logs.String())
		}
		if got := len(logLines(t, &logs, "controller registration acknowledgment recovered")); got != 1 {
			t.Errorf("recovery lines = %d, want 1; logs: %s", got, logs.String())
		}
		if strings.Contains(logs.String(), "10.96.0.1") || strings.Contains(logs.String(), "controller.test") {
			t.Errorf("logs name the controller's address: %s", logs.String())
		}
	})
}

// Each series of failed registrations logs one line when it starts and one
// when the agent is acknowledged again, however many tries failed.
func TestRegistrationFailuresLogOneLinePerSeries(t *testing.T) {
	var logs bytes.Buffer
	clock := &testClock{now: time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)}
	a := newTestAgent(t, "http://controller.test", clock, slog.New(slog.NewJSONHandler(&logs, nil)))
	status, down := http.StatusNoContent, false
	a.client.Transport = pollTransport(func(req *http.Request) (*http.Response, error) {
		if down {
			return nil, refused()
		}
		if req.Method == http.MethodPost {
			return stubResponse(status, ""), nil
		}
		return registrationAnswer(req), nil
	})
	register := func(tries int, wantErr bool) {
		t.Helper()
		for range tries {
			if err := a.register(context.Background()); (err != nil) != wantErr {
				t.Fatalf("register() error = %v, want an error: %t", err, wantErr)
			}
			clock.Advance(5 * time.Second)
		}
	}

	register(1, false)
	status = http.StatusServiceUnavailable
	register(3, true)
	status = http.StatusNoContent
	register(2, false)
	down = true
	register(2, true)
	down = false
	register(1, false)

	failures := logLines(t, &logs, "controller registration failed, will retry")
	if len(failures) != 2 {
		t.Fatalf("failure lines = %d, want 2; logs: %s", len(failures), logs.String())
	}
	if want := "POST " + types.AgentRegistrationV2Path + ": expected 204, got 503 Service Unavailable"; failures[0]["reason"] != want {
		t.Errorf("first series reason = %v, want %q", failures[0]["reason"], want)
	}
	if want := "the controller refused the connection"; failures[1]["reason"] != want {
		t.Errorf("second series reason = %v, want %q", failures[1]["reason"], want)
	}
	recoveries := logLines(t, &logs, "controller registration acknowledgment recovered")
	if len(recoveries) != 2 {
		t.Fatalf("recovery lines = %d, want 2; logs: %s", len(recoveries), logs.String())
	}
	if want := "2026-11-28T07:00:05Z"; recoveries[0]["failed_since"] != want {
		t.Errorf("first recovery failed_since = %v, want %s", recoveries[0]["failed_since"], want)
	}
	if got := len(logLines(t, &logs, "controller registration acknowledgment lost")); got != 0 {
		t.Errorf("lost lines = %d, want none within the stale bound", got)
	}
}

// Only a controller that does not answer, or answers 5xx, is tried again
// sooner. A refusal of the agent waits for the next tick, so an agent with a
// bad token does not trip the controller's limit on failed authentication,
// and so does an answer that asks the agent to wait with Retry-After.
func TestHeartbeatRetriesSoonerOnlyWhenTheControllerIsUnavailable(t *testing.T) {
	podPending := stubResponse(http.StatusForbidden, "")
	podPending.Header.Set(types.AgentPodPendingHeader, "true")
	for _, tc := range []struct {
		name   string
		answer func(*http.Request) (*http.Response, error)
		sooner bool
	}{
		{"no answer", func(*http.Request) (*http.Response, error) { return nil, refused() }, true},
		{"timeout", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }, true},
		{"unavailable", func(*http.Request) (*http.Response, error) {
			return stubResponse(http.StatusServiceUnavailable, ""), nil
		}, true},
		{"bad gateway", func(*http.Request) (*http.Response, error) { return stubResponse(http.StatusBadGateway, ""), nil }, true},
		{"registration unavailable", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				return stubResponse(http.StatusServiceUnavailable, ""), nil
			}
			return registrationAnswer(req), nil
		}, true},
		{"unavailable with Retry-After", func(*http.Request) (*http.Response, error) {
			return askingToWait(stubResponse(http.StatusServiceUnavailable, "")), nil
		}, false},
		{"registration unavailable with Retry-After", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost {
				return askingToWait(stubResponse(http.StatusServiceUnavailable, "")), nil
			}
			return registrationAnswer(req), nil
		}, false},
		{"unauthorized", func(*http.Request) (*http.Response, error) { return stubResponse(http.StatusUnauthorized, ""), nil }, false},
		{"too many requests", func(*http.Request) (*http.Response, error) { return stubResponse(http.StatusTooManyRequests, ""), nil }, false},
		{"too many requests with Retry-After", func(*http.Request) (*http.Response, error) {
			return askingToWait(stubResponse(http.StatusTooManyRequests, "")), nil
		}, false},
		{"pod pending", func(*http.Request) (*http.Response, error) { return podPending, nil }, false},
		{"incompatible protocol", func(*http.Request) (*http.Response, error) { return stubResponse(http.StatusOK, "v0\n"), nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAgent(t, "http://controller.test", &testClock{now: time.Now()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			a.client.Transport = pollTransport(tc.answer)
			failed, soon := a.heartbeat(context.Background(), 2)
			if failed != 3 {
				t.Errorf("failed registrations = %d, want 3", failed)
			}
			if (soon != nil) != tc.sooner {
				t.Errorf("tries again sooner = %t, want %t", soon != nil, tc.sooner)
			}
		})
	}
}

func TestRegistrationFailureReasonNamesNoAddress(t *testing.T) {
	address := &net.TCPAddr{IP: net.IPv4(10, 96, 0, 1), Port: 8443}
	request := func(err error) error {
		return &url.Error{Op: "Get", URL: "https://controller.test:8443" + types.AgentRegistrationV2Path, Err: err}
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused", request(refused()), "the controller refused the connection"},
		{"timeout", request(context.DeadlineExceeded), "the controller did not answer in time"},
		{"reset", request(&net.OpError{Op: "read", Net: "tcp", Addr: address, Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}}), "the controller closed the connection"},
		{"closed", request(io.EOF), "the controller closed the connection"},
		{"name", request(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "controller.test", Server: "10.96.0.10:53", IsNotFound: true}}), "the controller's name did not resolve"},
		{"certificate", request(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), "the TLS handshake with the controller failed"},
		{"not TLS", request(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), "the TLS handshake with the controller failed"},
		{"other", request(errors.New("proxyconnect tcp: dial tcp 10.96.0.2:3128: no route to host")), "the request to the controller failed"},
		{"status", &statusError{method: http.MethodPost, path: types.AgentRegistrationV2Path, expected: http.StatusNoContent, code: http.StatusServiceUnavailable, status: "503 Service Unavailable"},
			"POST " + types.AgentRegistrationV2Path + ": expected 204, got 503 Service Unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := registrationFailureReason(tc.err)
			if got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "10.96.") || strings.Contains(got, "controller.test") {
				t.Errorf("reason %q names the controller's address", got)
			}
		})
	}
}

// idleListener is a health listener that accepts nothing until it is closed,
// so that the agent can run in a synctest bubble.
type idleListener struct {
	closed chan struct{}
	once   sync.Once
}

func (l *idleListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *idleListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *idleListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// The agent's loop registers on its ticks, and while the controller does not
// answer it leaves registering to the quick tries: no tick registers in
// between them, and once the controller answers only the ticks register.
func TestRunRegistersSoonerUntilTheControllerAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestAgent(t, "http://controller.test", &testClock{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		a.now = time.Now
		a.cfg.RegistrationInterval = defaultRegistrationInterval
		a.cfg.RegistrationStaleAfter = defaultRegistrationStaleAfter
		a.watcher.Path = t.TempDir() + "/no-kmsg"
		listener := &idleListener{closed: make(chan struct{})}
		a.listen = func(_, _ string) (net.Listener, error) { return listener, nil }
		start := time.Now()
		up := start.Add(100 * time.Second)
		var mu sync.Mutex
		var tries []time.Duration
		a.client.Transport = pollTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && req.URL.Path == types.AgentRegistrationV2Path {
				mu.Lock()
				tries = append(tries, time.Since(start))
				mu.Unlock()
			}
			if time.Now().Before(up) {
				return nil, refused()
			}
			return registrationAnswer(req), nil
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		time.Sleep(240 * time.Second)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		// The try at start fails and leaves the next one to the first tick,
		// at a random moment of the first interval.
		if len(tries) < 2 || tries[0] != 0 || tries[1] >= defaultRegistrationInterval {
			t.Fatalf("tries at %v, want one at start and one within the first interval", tries)
		}
		answered := 2
		for answered < len(tries) && tries[answered-1] < 100*time.Second {
			lower, upper := 4*time.Second, 8*time.Second
			switch answered {
			case 2:
				lower, upper = time.Second, 3*time.Second
			case 3:
				lower, upper = 2*time.Second, 6*time.Second
			}
			if gap := tries[answered] - tries[answered-1]; gap < lower || gap > upper {
				t.Errorf("try %d came %v after the one before, want %v to %v; tries at %v", answered, gap, lower, upper, tries)
			}
			answered++
		}
		answered--
		if tries[answered] < 100*time.Second || tries[answered]-100*time.Second > 8*time.Second {
			t.Fatalf("acknowledged try at %v, want within 8s of the controller answering at 100s; tries at %v", tries[answered], tries)
		}
		// After it only the ticks register, one interval, give or take a
		// tenth, apart.
		after := tries[answered+1:]
		if len(after) < 3 {
			t.Fatalf("tries after the acknowledged one at %v, want at least 3; tries at %v", after, tries)
		}
		if after[0]-tries[answered] > 33*time.Second {
			t.Errorf("first tick try %v after the acknowledged one, want at most 33s", after[0]-tries[answered])
		}
		for i := 1; i < len(after); i++ {
			if gap := after[i] - after[i-1]; gap < 27*time.Second || gap > 33*time.Second {
				t.Errorf("tick try %d came %v after the one before, want 27s to 33s; tries at %v", i, gap, tries)
			}
		}
	})
}

// An outage longer than the stale bound logs its warnings with the reason the
// registration failed and not with the request's error, which names the
// controller's address: at start, when the agent was never acknowledged, and
// when an acknowledged agent loses the controller.
func TestLongOutageLogsTheReasonWithoutTheAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		a := newTestAgent(t, "http://controller.test", &testClock{}, slog.New(slog.NewJSONHandler(&logs, nil)))
		a.now = time.Now
		a.cfg.RegistrationInterval = defaultRegistrationInterval
		a.cfg.RegistrationStaleAfter = defaultRegistrationStaleAfter
		a.watcher.Path = t.TempDir() + "/no-kmsg"
		listener := &idleListener{closed: make(chan struct{})}
		a.listen = func(_, _ string) (net.Listener, error) { return listener, nil }
		start := time.Now()
		a.client.Transport = pollTransport(func(req *http.Request) (*http.Response, error) {
			// Down for the first 100 seconds, up for 50, then down again.
			if since := time.Since(start); since < 100*time.Second || since >= 150*time.Second {
				return nil, refused()
			}
			return registrationAnswer(req), nil
		})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		time.Sleep(300 * time.Second)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		synctest.Wait()

		for _, msg := range []string{
			"initial registration failed, will retry",
			"controller registration never acknowledged",
			"controller registration acknowledgment lost",
		} {
			lines := logLines(t, &logs, msg)
			if len(lines) != 1 {
				t.Errorf("%q lines = %d, want 1; logs: %s", msg, len(lines), logs.String())
				continue
			}
			if got, want := lines[0]["reason"], "the controller refused the connection"; got != want {
				t.Errorf("%q reason = %v, want %q", msg, got, want)
			}
			if _, ok := lines[0]["err"]; ok {
				t.Errorf("%q carries the request's error: %v", msg, lines[0])
			}
		}
		if strings.Contains(logs.String(), "10.96.0.1") || strings.Contains(logs.String(), "controller.test") {
			t.Errorf("logs name the controller's address: %s", logs.String())
		}
	})
}
