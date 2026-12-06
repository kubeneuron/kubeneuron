// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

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
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

// responseFailure reads an error response. A status the person can act on is
// explained; any other keeps the method, path, status and body.
func (c *client) responseFailure(method, path string, resp *http.Response) error {
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	body := string(detail)
	state := types.IncidentState(resp.Header.Get("X-Incident-Terminal-State"))
	if state.Terminal() && (resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusBadRequest) {
		return &types.TerminalIncidentError{State: state, Err: fmt.Errorf("%s %s: %s", method, path, resp.Status)}
	}
	if explained := explainResponse(resp, body, c.command, c.token != ""); explained != nil {
		return &responseError{resp.StatusCode, explained}
	}
	return &responseError{resp.StatusCode, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(body))}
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
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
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
