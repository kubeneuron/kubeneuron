// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"fmt"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// Configuration conditions can name the object, field and validation rule.
// A parser or dependency can echo arbitrary input, so keep its error separate
// for the operator log. These diagnostics are for the configuration's own
// conditions only. They are not safe to copy into namespace Events.
type configurationFailure struct {
	text  string
	cause error
}

func (e *configurationFailure) Error() string {
	if e.cause == nil {
		return e.text
	}
	return e.text + ": " + e.cause.Error()
}

func (e *configurationFailure) Unwrap() error { return e.cause }

// invalidConfigf describes a rule the operator checked itself. Do not pass
// another error as a format argument. Use configAt for errors from a call.
func invalidConfigf(format string, args ...any) error {
	return &configurationFailure{text: fmt.Sprintf(format, args...)}
}

func configAt(cause error, format string, args ...any) error {
	return &configurationFailure{text: fmt.Sprintf(format, args...), cause: cause}
}

// configurationRule marks guidance from a KubeNeuron validator. Use only
// for rules that return our own sentences on every branch, including when
// they reject a value that a parser could not read.
func configurationRule(err error) error {
	if err == nil {
		return nil
	}
	return &configurationFailure{text: err.Error()}
}

func configuredClass(value string) error {
	return configurationRule(types.ProblemClass(value).Validate())
}

func compileFailureText(err error) string {
	const unknown = "Configuration validation failed. Check the operator log for details."
	issue, ok := err.(*configurationFailure)
	if !ok {
		return unknown
	}
	if issue.cause == nil {
		return issue.text
	}
	if _, ok := issue.cause.(*configurationFailure); ok {
		return issue.text + ": " + compileFailureText(issue.cause)
	}
	return issue.text + " could not be validated. Check the operator log for details."
}
