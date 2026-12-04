// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// publicRouteRecorder records the patterns of the public routes.
type publicRouteRecorder struct{ recordingMux }

func (m *publicRouteRecorder) Handle(pattern string, _ http.Handler) {
	m.patterns = append(m.patterns, pattern)
}

// longBody is a request body that opens a JSON string and never closes it
// within size bytes. It counts the bytes read of it.
type longBody struct {
	prefix string
	left   int
	read   int
}

func (b *longBody) Read(p []byte) (int, error) {
	if b.prefix != "" {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		b.read += n
		return n, nil
	}
	if b.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.left)
	for i := range p[:n] {
		p[i] = 'x'
	}
	b.left -= n
	b.read += n
	return n, nil
}

// Every route that takes a request body stops reading it at the route's
// limit and refuses it, whether the route decodes JSON or reads a candidate
// whole: a client cannot make the controller read, or hold, more than the
// limit of one request. A route that read up to its limit answers 413, so
// the client is told the body was too large rather than malformed.
func TestRequestBodiesAreReadOnlyUpToTheirLimit(t *testing.T) {
	limits := map[string]int{
		"POST /api/v1/login":                   maxLoginBytes,
		"POST /api/v1/session/token":           maxTokenLoginBytes,
		"POST " + types.AgentSignalSourcesPath: 16 << 10,
	}
	const defaultLimit = 1 << 20

	public := New(&registrationBackend{})
	public.SetWebhookToken("hook")
	public.EnableOperatorAPI(&fakeOperator{}, "secret")
	public.SetBasicUsersDir(t.TempDir())
	var publicRoutes publicRouteRecorder
	public.registerPublicRoutes(&publicRoutes)
	var agentRoutes recordingMux
	public.registerAgentRoutes(&agentRoutes)

	operational, closeStore := newOperationalHTTPServer(t)
	defer closeStore()
	type route struct {
		pattern string
		handler http.Handler
		token   string
		headers map[string]string
	}
	var routes []route
	for _, pattern := range publicRoutes.patterns {
		// The operational routes need the store behind them to read a body;
		// the webhooks need their token, and sign-in its users directory.
		switch _, path, _ := strings.Cut(pattern, " "); {
		case strings.HasPrefix(path, "/api/v1/webhooks/"):
			routes = append(routes, route{pattern, public.Routes(), "hook", nil})
		case path == "/api/v1/login":
			routes = append(routes, route{pattern, public.Routes(), "", nil})
		case path == "/api/v1/session/token":
			// The token sign-in reads a body only from the panel's origin.
			routes = append(routes, route{pattern, public.Routes(), "", panelOrigin})
		default:
			routes = append(routes, route{pattern, operational, "secret", nil})
		}
	}
	for _, pattern := range agentRoutes.patterns {
		routes = append(routes, route{pattern, authenticatedAgentRoutes(&acceleratorReportBackend{}), "", nil})
	}
	tested := 0
	for _, r := range routes {
		method, path, _ := strings.Cut(r.pattern, " ")
		if method == http.MethodGet {
			continue
		}
		tested++
		t.Run(r.pattern, func(t *testing.T) {
			limit := defaultLimit
			if l, ok := limits[r.pattern]; ok {
				limit = l
			}
			body := &longBody{prefix: `{"x":"`, left: 8 * defaultLimit}
			// The actor lets a route that names one read the body.
			request := httptest.NewRequest(method, routeWildcard.ReplaceAllLiteralString(path, "x1")+"?actor=alice", body)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Idempotency-Key", "body-limit")
			if r.token != "" {
				request.Header.Set("Authorization", "Bearer "+r.token)
			}
			for k, v := range r.headers {
				request.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			r.handler.ServeHTTP(rec, request)
			if body.read > limit+1 {
				t.Fatalf("read %d bytes of the body, limit %d; answered %d", body.read, limit, rec.Code)
			}
			if body.read > limit && rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("read the body up to its limit %d and answered %d %q", limit, rec.Code, rec.Body.String())
			}
			if body.read > 0 && rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest {
				t.Fatalf("read %d bytes of an over-long body and answered %d %q", body.read, rec.Code, rec.Body.String())
			}
		})
	}
	if tested < 30 {
		t.Fatalf("tested %d routes; the route lists are not being read", tested)
	}
}
