// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type publishingOperator struct {
	*fakeOperator
	digest     string
	at         time.Time
	configured bool
	err        error
}

func (p publishingOperator) PublishedConfig(context.Context) (string, time.Time, bool, error) {
	return p.digest, p.at, p.configured, p.err
}

// /api/v1/runtime-config says what the operator published next to what the
// controller loaded, read when asked; without an operator it says nothing.
func TestRuntimeConfigNamesThePublishedConfiguration(t *testing.T) {
	at := time.Date(2026, 11, 23, 7, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		op   OperatorBackend
		want *PublishedConfigInfo
	}{
		"published":   {publishingOperator{&fakeOperator{}, "newer", at, true, nil}, &PublishedConfigInfo{Digest: "newer", At: at}},
		"unreadable":  {publishingOperator{&fakeOperator{}, "", time.Time{}, true, errors.New("forbidden")}, &PublishedConfigInfo{Error: "published configuration could not be read"}},
		"no operator": {publishingOperator{&fakeOperator{}, "", time.Time{}, false, nil}, nil},
		"no reader":   {&fakeOperator{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(tc.op, "secret")
			s.SetRuntimeConfigInfo(RuntimeConfigInfo{SourceDigest: "loaded", ExecutionMode: "enabled"})
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/runtime-config", "secret", ""))
			var got RuntimeConfigInfo
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
				t.Fatalf("GET = %d %q", rec.Code, rec.Body.String())
			}
			if got.SourceDigest != "loaded" {
				t.Fatalf("source_digest %q, want the loaded one", got.SourceDigest)
			}
			switch {
			case tc.want == nil && got.Published != nil:
				t.Fatalf("published %+v, want none", got.Published)
			case tc.want != nil && (got.Published == nil || *got.Published != *tc.want):
				t.Fatalf("published %+v, want %+v", got.Published, tc.want)
			}
		})
	}
}

type reloadFailingOperator struct {
	*fakeOperator
	since    time.Time
	failing  bool
	pauseSet bool
}

func (p reloadFailingOperator) ConfigReloadFailedAt() (time.Time, bool) { return p.since, p.failing }

func (p reloadFailingOperator) ConfigReloadPauseSetNotWritten() bool { return p.pauseSet }

// /api/v1/runtime-config says since when the changed configuration files do
// not load, and nothing of the error; reload_failure says when the files were
// read but the node pause set could not be written.
func TestRuntimeConfigSaysWhenTheFilesFailedToLoad(t *testing.T) {
	since := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		op       OperatorBackend
		want     string
		pauseSet bool
	}{
		"failing":   {reloadFailingOperator{&fakeOperator{}, since, true, false}, `"reload_failed_at":"2026-12-08T09:30:00Z"`, false},
		"pause set": {reloadFailingOperator{&fakeOperator{}, since, true, true}, `"reload_failed_at":"2026-12-08T09:30:00Z"`, true},
		"loaded":    {reloadFailingOperator{&fakeOperator{}, time.Time{}, false, true}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(&registrationBackend{})
			s.EnableOperatorAPI(tc.op, "secret")
			s.SetRuntimeConfigInfo(RuntimeConfigInfo{SourceDigest: "loaded", ExecutionMode: "enabled"})
			rec := httptest.NewRecorder()
			s.Routes().ServeHTTP(rec, operatorRequest(http.MethodGet, "/api/v1/runtime-config", "secret", ""))
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("GET = %d %q", rec.Code, body)
			}
			if tc.want == "" && strings.Contains(body, "reload_failed_at") || tc.want != "" && !strings.Contains(body, tc.want) {
				t.Fatalf("body %s, want %q", body, tc.want)
			}
			if got := strings.Contains(body, `"reload_failure":"pause_set_not_written"`); got != tc.pauseSet || !tc.pauseSet && strings.Contains(body, "reload_failure") {
				t.Fatalf("body %s, want reload_failure %v", body, tc.pauseSet)
			}
		})
	}
}
