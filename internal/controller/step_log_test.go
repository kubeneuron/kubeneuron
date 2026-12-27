// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func (logs *jsonLog) requireStepCause(t *testing.T, id, step, want string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatal(err)
		}
		if fields["incident"] != id || fields["step"] != step {
			continue
		}
		for _, key := range []string{"err", "reason", "error"} {
			if value, ok := fields[key].(string); ok && value != "" && strings.Contains(value, want) {
				return
			}
		}
	}
	t.Fatalf("no cause %q for incident %s step %s in log\n%s", want, id, step, logs.String())
}

func TestStepLogRedactsCredentials(t *testing.T) {
	for _, part := range []string{"Bearer PRIVATE", "https://PRIVATE.example/hook?a=b", "api_key=PRIVATE", "authorization: Bearer PRIVATE", `"routing_key":"PRIVATE"`, "-----BEGIN RSA PRIVATE KEY-----\nPRIVATE"} {
		cause := errors.New("dependency refused: " + part)
		for _, err := range []error{cause, cloudMutationError{cause: cause}, &providerRefusal{cause: cause}} {
			got := stepLogError(err)
			if strings.Contains(got, "PRIVATE") || !strings.Contains(got, "dependency refused:") {
				t.Errorf("unexpected diagnostic %q", got)
			}
		}
	}
}

func TestStepLogKeepsOrdinaryReasons(t *testing.T) {
	for _, reason := range []string{
		"the key step did not finish.",
		"the provider refused the request: quota exceeded for zone",
		"node pool marker: conflict, retrying",
	} {
		for _, err := range []error{errors.New(reason), &mutation.Failure{Reason: reason}, cloudMutationError{message: reason, cause: &mutation.Failure{}}, &mutation.Failure{Reason: reason, Cause: errors.New("")}} {
			if got := stepLogError(err); got != reason {
				t.Errorf("got %q, want %q", got, reason)
			}
		}
	}
	if got := stepLogError(nil); got != "" {
		t.Errorf("nil returned %q", got)
	}
}

func TestStepLogsKeepDependencyCause(t *testing.T) {
	endpoint, err := url.ParseRequestURI("https://example.invalid/o'brien?sig=do-not-print")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, value string }{
		{"quoted JSON", fmt.Sprintf("unexpected response %q", `{"password":"do-not-print"}`)},
		{"twice quoted JSON", fmt.Sprintf("wrapped: %q", fmt.Sprintf("inner %q", `{"client_secret":"do-not-print"}`))},
		{"bearer with non-breaking space", "Bearer\u00a0do-not-print"},
		{"basic with non-breaking space", "Basic\u00a0do-not-print"},
		{"shared key", "Authorization: SharedKey account:do-not-print"},
		{"token scheme", "Authorization: Token do-not-print"},
		{"negotiate", "Authorization: Negotiate do-not-print"},
		{"AWS4", "Authorization: AWS4-HMAC-SHA256 Credential=foo, Signature=do-not-print"},
		{"digest", "Proxy-Authorization: Digest username=test, response=\"do-not-print\""},
		{"nested spaced token", `"token" : { "value": "do-not-print" }`},
		{"passwd", "passwd=do-not-print"},
		{"pwd", "pwd=do-not-print"},
		{"credential", "credential=do-not-print"},
		{"sig", "sig=do-not-print"},
		{"AWS signature", "X-Amz-Signature=do-not-print"},
		{"Google signature", "x-goog-signature: do-not-print"},
		{"cookie", "Cookie: session=do-not-print"},
		{"database URL", "postgres://user:do-not-print@example.invalid/db"},
		{"FTP URL", "ftp://user:do-not-print@example.invalid/path"},
		{"WebSocket URL", "wss://user:do-not-print@example.invalid/"},
		{"encoded equals", "access_token%3Ddo-not-print"},
		{"apostrophe in URL", endpoint.String()},
		{"multiple header values", fmt.Sprint(http.Header{"X-Api-Key": {"Bearer old", "do-not-print"}})},
		{"URL in header", fmt.Sprint(http.Header{"X-Api-Key": {"https://[::1]/", "do-not-print"}})},
		{"basic in header", fmt.Sprint(http.Header{"Authorization": {"Basic old", "do-not-print"}})},
		{"bracket in header", fmt.Sprint(http.Header{"X-Api-Key": {"[old]", "do-not-print"}})},
		{"single quoted URL", "token='https://example.invalid/o'brien?sig=do-not-print'"},
		{"password with punctuation", "password=abc;def,do-not-print"},
		{"adjacent labels", `token=old,password="second value do-not-print"`},
		{"unquoted phrase", "password: old value do-not-print"},
		{"endpoint", "Bearer do-not-print https://do-not-print.invalid/hook"},
		{"Go header", fmt.Sprint(http.Header{"Authorization": {"Bearer do-not-print"}})},
		{"spaced header", "Authorization: [Bearer do-not-print]"},
		{"basic header", "Authorization: [Basic do-not-print]"},
		{"labelled PEM", "private_key: -----BEGIN PRIVATE KEY-----\ndo-not-print\n-----END PRIVATE KEY-----"},
		{"escaped after bearer", `password="Bearer x\" value do-not-print"`},
		{"escaped after URL", `password="https://example.invalid/\" value do-not-print"`},
		{"escaped double quote", `password="test\" value do-not-print"`},
		{"escaped single quote", `password='test\' value do-not-print'`},
		{"truncated", `password="test\" value do-not-print\`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "dependency-diagnostic " + tc.value
			c, st, _ := walkFixture(t, false)
			logs := &jsonLog{}
			c.log = logs.logger()
			c.actuator = &actuator.Chain{Actuators: []actuator.Actuator{poisonedActuator{text: text}}}
			c.platform = &poisonedPlatform{text: text}
			id := openIncidentFor(t, c, types.ClassECCDBE)
			drive(t, c, st, id, types.StateNeedsHuman)
			seen := false
			for _, e := range trail(t, st, id) {
				if strings.HasPrefix(e.Result, types.FailedStepPrefix) {
					logs.requireStepCause(t, id, e.Action, "dependency-diagnostic")
					seen = true
				}
				if strings.Contains(e.Result, "do-not-print") || strings.Contains(fmt.Sprint(e.Params), "do-not-print") {
					t.Errorf("credential in audit entry for %s", e.Action)
				}
			}
			if !seen || strings.Contains(logs.String(), "do-not-print") {
				t.Fatalf("missing step failures or unsafe log: %s", logs.String())
			}
		})
	}
}

type failedStepAppendError struct{ store.Store }

func (s failedStepAppendError) AppendAudit(ctx context.Context, e *types.AuditEntry) error {
	if strings.HasPrefix(e.Result, types.FailedStepPrefix) {
		return errors.New("append: " + successorLogSecret)
	}
	return s.Store.AppendAudit(ctx, e)
}

func TestStepLogFailedAppend(t *testing.T) {
	step := playbook.Step{Name: "replace", Action: "platform.replace_node"}
	book := &playbook.Playbook{Name: "replace", Target: "node", Steps: []playbook.Step{step}}
	c, st, inc := protectionFixture(t, book, nil, &recyclePlatform{configured: true, replaceErr: errors.New("provider unavailable")}, nil)
	engine, err := playbook.NewEngine(map[string]*playbook.Playbook{book.Name: book}, []playbook.Policy{{Class: inc.Class, Playbook: book.Name, ReplacementStrategy: recoverymode.RemoveFirst}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.InstallRuntimeConfig(RuntimeConfig{Engine: engine}); err != nil {
		t.Fatal(err)
	}
	inc.CloudIdentity = recycleTestPin()
	inc.CloudIdentity.Node = inc.Target.Node
	inc.State = types.StateExecuting
	if err := st.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	logs := &jsonLog{}
	c.log = logs.logger()
	c.store = failedStepAppendError{st}
	c.runStep(t.Context(), engine, inc, &step)
	logs.requireStepCause(t, inc.ID, step.Name, "append: [redacted]")
	if strings.Contains(logs.String(), "PRIVATE") {
		t.Error("credential in audit error")
	}
}

func TestStepLogRecycleCheck(t *testing.T) {
	c := recycleController(t, &recyclePlatform{configured: true, checkErr: errors.New("transient: " + successorLogSecret)})
	logs := &jsonLog{}
	c.log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	inc := &types.Incident{ID: "inc", Target: types.Target{Node: "node-a"}}
	step := &playbook.Step{Name: "recycle", Action: "platform.recycle_node"}
	ctx := context.WithValue(t.Context(), pinnedSimulateKey{}, false)
	if stop, err := c.refuseUnrecyclableNode(ctx, inc, step); stop || err != nil {
		t.Fatal("transient failure stopped recycle")
	}
	logs.requireStepCause(t, inc.ID, step.Name, "transient: [redacted]")
	if strings.Contains(logs.String(), "PRIVATE") {
		t.Error("credential in viability error")
	}
}
