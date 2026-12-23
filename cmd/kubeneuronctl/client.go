// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// client is a thin authenticated JSON client for the controller API.
type client struct {
	base    string
	token   string
	command string
	http    *http.Client
}

// newClient resolves the server and token from flags/environment. Token
// sources, in order: --token-file, --token, KUBENEURONCTL_TOKEN (argv is
// visible to other local processes; prefer --token-file or
// KUBENEURONCTL_TOKEN).
func newClient(cmd *cobra.Command) (*client, error) {
	base, _ := cmd.Flags().GetString("server")
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("--server must be an absolute URL")
	}
	token, _ := cmd.Flags().GetString("token")
	if path, _ := cmd.Flags().GetString("token-file"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("token file: %w", err)
		}
		token = string(data)
	} else if env := os.Getenv("KUBENEURONCTL_TOKEN"); token == "" && env != "" {
		token = env
	}
	httpClient := &http.Client{Timeout: 30 * time.Second}
	caFile, _ := cmd.Flags().GetString("ca-file")
	if caFile == "" {
		caFile = os.Getenv("KUBENEURONCTL_CA_FILE")
	}
	if caFile != "" {
		roots, err := rootsWithCAFile(caFile)
		if err != nil {
			return nil, err
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		httpClient.Transport = transport
	}
	return &client{
		base:    strings.TrimRight(base, "/"),
		token:   strings.TrimSpace(token),
		command: cmd.CommandPath(),
		http:    httpClient,
	}, nil
}

// rootsWithCAFile adds the PEM certificates in path to the system roots, so a
// controller serving a private CA's certificate is trusted without trusting
// that CA for the whole machine.
func rootsWithCAFile(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("CA file: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("CA file %s contains no PEM certificate", path)
	}
	return roots, nil
}

type responseError struct {
	code int
	error
	legacyActorRequired bool
}

// Only a resume and a candidate upload can use the query compatibility
// retry. Never infer a controller version from a generic bad request.
func retryWithActorQuery(err error) bool {
	var response *responseError
	return errors.As(err, &response) && response.legacyActorRequired
}

// do performs a request; when out is non-nil the JSON response is decoded
// into it.
func (c *client) do(method, path string, in, out any) error {
	return c.doHeaders(method, path, in, out, nil)
}

// doHeaders is the operation-aware variant of do. Operational mutations carry an
// Idempotency-Key so a terminal retry never creates a second diagnostic,
// simulation, approval or autonomous rollout transition.
func (c *client) doHeaders(method, path string, in, out any, headers map[string]string) error {
	var body io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return explainTransport(c.base, c.command, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return c.responseFailure(method, path, resp)
	}
	// On an audit read the actor is a selector. A server that ignored it
	// would otherwise give the caller an unfiltered page and cursor.
	if method == http.MethodGet && headers[httpapi.AuditActorHeader] != "" && resp.Header.Get(httpapi.ActorFilterHeader) != "applied" {
		return guidanceError("The response did not confirm the actor filter. No events or cursor were printed for this page. Check that --server points to the controller. A controller that does not know the actor filter header does not confirm it: upgrade the controller before you retry. If a proxy is in between, make sure it passes the filter header and its confirmation unchanged.")
	}
	if out == nil {
		return nil
	}
	return decodeAnswer(resp.Body, out)
}

// responseFailure reads an error response. A status the person can act on is
// explained; any other keeps the method, path without its query, status and
// body.
func (c *client) responseFailure(method, path string, resp *http.Response) error {
	detail, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	body := string(detail)
	state := types.IncidentState(resp.Header.Get("X-Incident-Terminal-State"))
	if state.Terminal() && (resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusBadRequest) {
		return &types.TerminalIncidentError{State: state, Err: fmt.Errorf("%s %s: %s", method, withoutQuery(path), resp.Status)}
	}
	// The two earlier releases sent this exact http.Error before the
	// write. A controller that knows the header marks its errors, even
	// when a proxy stripped the actor. Check before trimming the body.
	const missingActor = "actor is required with the static operator token\n"
	legacy := resp.StatusCode == http.StatusBadRequest && readErr == nil && body == missingActor &&
		len(resp.Header.Values("KubeNeuron-Error")) == 0 && resp.Request != nil && resp.Request.Response == nil
	explanation := explainResponse(resp, body, c.command, c.token != "")
	if explanation == nil {
		explanation = fmt.Errorf("%s %s: %s: %s", method, withoutQuery(path), resp.Status, strings.TrimSpace(body))
	}
	return &responseError{code: resp.StatusCode, error: explanation, legacyActorRequired: legacy}
}

func (c *client) doBytes(method, path string, payload []byte, contentType string, out any, headers map[string]string) error {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return explainTransport(c.base, c.command, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return c.responseFailure(method, path, resp)
	}
	if out == nil {
		return nil
	}
	return decodeAnswer(resp.Body, out)
}

// emptyAnswer is a successful answer without a body where one was to be
// decoded. It still reads "EOF", as before, for commands that do not expect
// one object.
type emptyAnswer struct{}

func (emptyAnswer) Error() string { return io.EOF.Error() }

func (emptyAnswer) Unwrap() error { return io.EOF }

// singleAnswer requires one complete JSON value with only whitespace after it.
type singleAnswer struct{ into any }

func decodeAnswer(body io.Reader, out any) error {
	const limit = 16 << 20
	if single, ok := out.(singleAnswer); ok {
		// Read one byte beyond the limit to distinguish a truncated body
		// ending in whitespace from a complete answer.
		data, err := io.ReadAll(io.LimitReader(body, limit+1))
		if err != nil {
			return err
		}
		if len(data) > limit {
			return errors.New("answer exceeds the size limit")
		}
		return json.Unmarshal(data, single.into)
	}
	if err := json.NewDecoder(io.LimitReader(body, limit)).Decode(out); !errors.Is(err, io.EOF) {
		return err
	}
	return emptyAnswer{}
}

// otherServerHint closes each error about an answer that is not a KubeNeuron
// answer: the person checks the address the command was sent to.
const otherServerHint = "; check that --server is the address of the KubeNeuron controller: a proxy or another server may have answered"

// holdsObject checks the outcome of a request whose answer must be one
// object. A controller always sends that object; a proxy or another server at
// the address may answer with no body, null or {} instead. Such an answer is
// refused, so that no zero value is printed as if the controller had sent it.
// holds reports whether the decoded answer has the field that every such
// object carries; it is called only after the answer was decoded. The error
// names the path without its query, which can carry the actor's name.
func holdsObject(err error, method, path, what string, holds func() bool) error {
	if errors.As(err, new(emptyAnswer)) || (err == nil && !holds()) {
		return fmt.Errorf("%s %s: the answer holds no %s"+otherServerHint, method, withoutQuery(path), what)
	}
	return err
}

// holdsShape checks the outcome of a request whose answer has a set shape,
// such as a list. A controller always sends that shape, or null for an empty
// list; a proxy or another server at the address may answer with no body, an
// object where a list belongs, or another value. The decoder's text for such an
// answer names Go types, so the answer is refused with the request and what it
// was to hold instead. An entry or field of the wrong type keeps the decoder's
// text.
func holdsShape(err error, method, path, what string) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, new(emptyAnswer)) || (errors.As(err, &typeErr) && typeErr.Field == "") {
		return fmt.Errorf("%s %s: the answer holds no %s"+otherServerHint, method, withoutQuery(path), what)
	}
	return err
}

// withoutNull is a list answer without its null entries, each of which would
// read as an entry of zero values. A controller sends none; a proxy or another
// server at the address may. A null list stays null.
func withoutNull[T any](list []*T) []T {
	if list == nil {
		return nil
	}
	entries := make([]T, 0, len(list))
	for _, entry := range list {
		if entry != nil {
			entries = append(entries, *entry)
		}
	}
	return entries
}

// withoutQuery is a request path or URL without its query string, which can
// carry the actor's name. Error texts name a request this way; the request
// itself is sent with its query.
func withoutQuery(path string) string {
	path, _, _ = strings.Cut(path, "?")
	return path
}

// holdsString reports whether v, a decoded JSON answer, is an object whose
// key is a non-empty string.
func holdsString(v any, key string) bool {
	object, _ := v.(map[string]any)
	value, _ := object[key].(string)
	return value != ""
}

// rawHoldsString is holdsString for an answer kept as it was sent.
func rawHoldsString(raw json.RawMessage, key string) bool {
	var v any
	return json.Unmarshal(raw, &v) == nil && holdsString(v, key)
}

func actorOrLocalUser(cmd *cobra.Command) string {
	if actor, _ := cmd.Flags().GetString("actor"); strings.TrimSpace(actor) != "" {
		return actor
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "unknown"
}
