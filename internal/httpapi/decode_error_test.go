// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

// What is wrong with the JSON is answered; an error reading the body is
// logged, and the answer is a fixed sentence.
func TestWriteJSONDecodeErrorAnswersOnlyJSONFeedback(t *testing.T) {
	const marker = "dependency-marker-7f3a"
	decode := func(body string, reader func(string) *json.Decoder) error {
		dec := reader(body)
		dec.DisallowUnknownFields()
		var v struct {
			Name string `json:"name"`
		}
		if err := dec.Decode(&v); err != nil {
			return err
		}
		return ensureJSONEOF(dec)
	}
	plain := func(body string) *json.Decoder { return json.NewDecoder(strings.NewReader(body)) }
	failing := func(string) *json.Decoder {
		return json.NewDecoder(iotest.ErrReader(errors.New("connection reset " + marker)))
	}
	tooLarge := func(body string) *json.Decoder {
		return json.NewDecoder(http.MaxBytesReader(httptest.NewRecorder(), nopCloser{strings.NewReader(body)}, 4))
	}
	for _, tc := range []struct {
		name       string
		err        error
		status     int
		body       string
		logsMarker bool
	}{
		{"syntax", decode(`{"name":`, plain), http.StatusBadRequest, "bad request: incomplete JSON body", false},
		{"unknown field", decode(`{"other":1}`, plain), http.StatusBadRequest, `bad request: unknown field in JSON body`, false},
		{"wrong type", decode(`{"name":1}`, plain), http.StatusBadRequest, "bad request: a JSON value has the wrong type", false},
		{"second value", decode(`{} {}`, plain), http.StatusBadRequest, "bad request: multiple JSON values", false},
		{"too large", decode(`{"name":"long"}`, tooLarge), http.StatusRequestEntityTooLarge, "bad request: request body too large", false},
		{"bad syntax", decode(`{"name":]}`, plain), http.StatusBadRequest, "bad request: invalid JSON body", false},
		{"forged unknown field", errors.New("json: unknown field " + marker), http.StatusBadRequest, "bad request: unknown field in JSON body", false},
		{"wrapped limit", fmt.Errorf("%s: %w", marker, &http.MaxBytesError{Limit: 4}), http.StatusRequestEntityTooLarge, "bad request: request body too large", false},
		{"body read", decode("", failing), http.StatusBadRequest, "bad request: the request body could not be read", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			saved := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(saved) })
			recorder := httptest.NewRecorder()
			writeJSONDecodeError(recorder, "bad request", tc.err)
			got := recorder.Body.String()
			if recorder.Code != tc.status || got != tc.body+"\n" || strings.Contains(got, marker) {
				t.Fatalf("answer = %d %q, want %d %q", recorder.Code, got, tc.status, tc.body)
			}
			if strings.Contains(logged.String(), marker) != tc.logsMarker {
				t.Fatalf("log = %q, want the read error logged: %v", logged.String(), tc.logsMarker)
			}
		})
	}
}

type nopCloser struct{ *strings.Reader }

func (nopCloser) Close() error { return nil }
