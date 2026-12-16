// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A page whose items or next_cursor is of another type keeps the decoder's
// detail between the field and the closing that says to check the address: a
// KubeNeuron controller does not send such a page.
func TestPageWithAFieldOfAnotherTypeSaysToCheckTheServer(t *testing.T) {
	for page, field := range map[string]string{
		`{"items":{}}`:                 "items",
		`{"items":[],"next_cursor":5}`: "next_cursor",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, page)
		}))
		_, _, err := runCLI(server.URL, "readiness")
		server.Close()
		prefix := "GET /api/v1/readiness: " + field + ": json: cannot unmarshal "
		if err == nil || !strings.HasPrefix(err.Error(), prefix) || !strings.HasSuffix(err.Error(), otherServerHint) {
			t.Errorf("page %s: error %v, want %q…%q", page, err, prefix, otherServerHint)
		}
	}
}
