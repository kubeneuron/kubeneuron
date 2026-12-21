// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// A preflight can refuse a later step before the first step runs. A cleanup
// pass can outlive the playbook. In the latter case keep the action name.
func (c *Controller) stepForLog(ctx context.Context, inc *types.Incident, action string) string {
	rc := c.runtimeConfig(ctx)
	if rc == nil || rc.Engine == nil {
		return action
	}
	if book, ok := rc.Engine.Playbook(inc.Playbook); ok {
		for i := range book.Steps {
			s := &book.Steps[i]
			if s.Action == action && s.Name != "" {
				return s.Name
			}
		}
	}
	return action
}

// The stored reason is for readers of the incident. Keep the dependency's
// diagnostic in the controller log with the step that failed. Some cloud
// errors deliberately print only our sentence, even with %v.
func stepLogError(err error) string {
	if err == nil {
		return ""
	}
	outer := err
	var failed cloudMutationError
	var refusal *providerRefusal
	switch {
	case errors.As(err, &failed) && failed.cause != nil:
		err = failed.cause
	case errors.As(err, &refusal) && refusal.cause != nil:
		err = refusal.cause
	}
	if cause := cloudDiagnosticCause(err); cause != nil {
		if text := cause.Error(); text != "" {
			return stepLogText(text)
		}
	}
	// A typed provider failure can have a reason but no wrapped cause.
	if text := err.Error(); text != "" {
		return stepLogText(text)
	}
	return stepLogText(outer.Error())
}

// URLs can contain apostrophes and brackets. Consume the whole token.
// Neither a space nor a bracket reliably ends a labelled value, especially
// in a printed http.Header. Drop the rest of the diagnostic there and at
// a private key marker, which may have no matching end marker.
var (
	stepPrivateKey    = regexp.MustCompile(`(?i)-----BEGIN [^\r\n]*PRIVATE KEY-----(?s:.*)`)
	stepURL           = regexp.MustCompile(`(?i)(?:https?://|[a-z][a-z0-9+.-]*://[^/?#@\s]*@)\S*`)
	stepAuthorization = regexp.MustCompile(`(?i)\b(?:bearer|basic)[\s\x{00A0}]+\S+`)
	stepCredential    = regexp.MustCompile(`(?is)\b[\w.-]*(?:token|password|passwd|pwd|secret|key|authorization|credentials?|sig(?:nature)?|cookie)(?:\\*["'])?\s*(?:[:=]|%3[ad]).*`)
)

func stepLogText(text string) string {
	// Match against the original bytes. Replacing one part first can
	// introduce a delimiter or swallow an escape in an overlapping match.
	var hidden []bool
	for _, pattern := range []*regexp.Regexp{stepPrivateKey, stepURL, stepAuthorization, stepCredential} {
		for _, span := range pattern.FindAllStringIndex(text, -1) {
			if hidden == nil {
				hidden = make([]bool, len(text))
			}
			for i := span[0]; i < span[1]; i++ {
				hidden[i] = true
			}
		}
	}
	if hidden == nil {
		return text
	}
	var out strings.Builder
	for i, hide := range hidden {
		if !hide {
			out.WriteByte(text[i])
		} else if i == 0 || !hidden[i-1] {
			out.WriteString("[redacted]")
		}
	}
	return out.String()
}
