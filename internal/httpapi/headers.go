// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
)

// The panel is one page with one inline script and one inline style. Its
// Content-Security-Policy allows exactly those two, by their digests, so a
// script that reaches the page any other way (an inline handler, a
// javascript: URL, an injected <script>) is not run by a browser that
// enforces the policy. API responses are data, never a page: their policy
// allows nothing.

const apiContentSecurityPolicy = "default-src 'none'; frame-ancestors 'none'"

// panelContentSecurityPolicy is the policy of the panel whose inline script
// and style have the given bodies. A page without one of them gets a policy
// that allows none: the browser then runs and styles nothing inline.
func panelContentSecurityPolicy(script, style string) string {
	return "default-src 'none'" +
		"; script-src " + sourceDigest(script) +
		"; style-src " + sourceDigest(style) +
		// The panel sets style attributes in its markup; an attribute holds
		// CSS only, never script.
		"; style-src-attr 'unsafe-inline'" +
		"; connect-src 'self'" +
		// The logo is a data: URL in the stylesheet.
		"; img-src 'self' data:" +
		"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
}

func sourceDigest(body string) string {
	if body == "" {
		return "'none'"
	}
	sum := sha256.Sum256([]byte(body))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// inlineBody returns the text between the first <tag> and the </tag> after
// it, or "" when page has no such element.
func inlineBody(page, tag string) string {
	open, end := "<"+tag+">", "</"+tag+">"
	i := strings.Index(page, open)
	if i < 0 {
		return ""
	}
	page = page[i+len(open):]
	j := strings.Index(page, end)
	if j < 0 {
		return ""
	}
	return page[:j]
}

// panelPolicyOf reads the panel's index.html from files and returns its
// policy.
func panelPolicyOf(files http.FileSystem) string {
	f, err := files.Open("index.html")
	if err != nil {
		return panelContentSecurityPolicy("", "")
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(f)
	if err != nil {
		return panelContentSecurityPolicy("", "")
	}
	page := string(raw)
	return panelContentSecurityPolicy(inlineBody(page, "script"), inlineBody(page, "style"))
}

// isPanelPath reports whether path is served by the panel routes.
func isPanelPath(path string) bool { return path == "/" || strings.HasPrefix(path, "/ui/") }

// securityHeaders sets the response headers every public response carries,
// before next writes it.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if s.ui != nil && isPanelPath(r.URL.Path) {
			h.Set("Content-Security-Policy", s.panelPolicy)
			h.Set("Cross-Origin-Opener-Policy", "same-origin")
			h.Set("X-Frame-Options", "DENY")
		} else {
			h.Set("Content-Security-Policy", apiContentSecurityPolicy)
		}
		next.ServeHTTP(w, r)
	})
}
