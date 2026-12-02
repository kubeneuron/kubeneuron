// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kubeneuron/kubeneuron/web"
)

// The panel's policy allows its own inline script and style, by digest, and
// nothing else inline; every other response allows nothing.
func TestResponsesCarryTheSecurityHeaders(t *testing.T) {
	dist, err := web.Dist()
	if err != nil {
		t.Fatal(err)
	}
	s := New(nil)
	s.SetUI(http.FS(dist))
	routes := s.Routes()

	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	page := get("/")
	if page.Code != http.StatusOK {
		t.Fatalf("GET / = %d", page.Code)
	}
	body, _ := io.ReadAll(page.Body)
	digest := func(re string) string {
		m := regexp.MustCompile(re).FindSubmatch(body)
		if m == nil {
			t.Fatalf("panel has no %s", re)
		}
		sum := sha256.Sum256(m[1])
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	policy := page.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'",
		"script-src " + digest(`(?s)<script>(.*?)</script>`) + ";",
		"style-src " + digest(`(?s)<style>(.*?)</style>`) + ";",
		"connect-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'",
	} {
		if !strings.Contains(policy, want) {
			t.Errorf("panel policy %q lacks %q", policy, want)
		}
	}
	if strings.Count(policy, "unsafe-inline") != 1 || !strings.Contains(policy, "style-src-attr 'unsafe-inline'") ||
		strings.Contains(policy, "unsafe-eval") {
		t.Errorf("panel policy allows more than style attributes inline: %q", policy)
	}
	for name, want := range map[string]string{
		"X-Content-Type-Options": "nosniff", "Referrer-Policy": "no-referrer",
		"Cross-Origin-Opener-Policy": "same-origin", "X-Frame-Options": "DENY",
	} {
		if got := page.Header().Get(name); got != want {
			t.Errorf("panel %s = %q, want %q", name, got, want)
		}
	}
	if got := get("/ui/index.html").Header().Get("Content-Security-Policy"); got != policy {
		t.Errorf("/ui/ policy = %q, want the panel's", got)
	}

	for _, path := range []string{"/healthz", "/api/v1/session", "/api/v1/incidents", "/no-such-route"} {
		rec := get(path)
		if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'; frame-ancestors 'none'" {
			t.Errorf("%s policy = %q", path, got)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s headers = %v", path, rec.Header())
		}
	}
}

// A page without an inline script or style is given a policy that allows
// none, not one that allows any.
func TestPanelPolicyWithoutInlineCodeAllowsNone(t *testing.T) {
	policy := panelPolicyOf(http.FS(fstest.MapFS{"index.html": {Data: []byte("<html><body>x</body></html>")}}))
	if !strings.Contains(policy, "script-src 'none';") || !strings.Contains(policy, "style-src 'none';") {
		t.Fatalf("policy = %q", policy)
	}
	if policy := panelPolicyOf(http.FS(fstest.MapFS{})); !strings.Contains(policy, "script-src 'none';") {
		t.Fatalf("policy without index.html = %q", policy)
	}
}
