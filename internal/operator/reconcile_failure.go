// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"errors"
	"fmt"
)

// failedStep names the step of a reconcile pass that failed, in the
// operator's own words. The cause it wraps can be any text a Kubernetes
// client, an admission webhook or a parser wrote; that text goes to the
// operator log, and the step name to conditions and to Events that fit.
type failedStep struct {
	step  string
	cause error
}

func (e *failedStep) Error() string { return e.step + ": " + e.cause.Error() }
func (e *failedStep) Unwrap() error { return e.cause }

// stepFailed wraps err with the name of the step it ended.
func stepFailed(step string, err error) error {
	return &failedStep{step: step, cause: err}
}

// ownedFailure is a failure the operator found itself and describes in full,
// such as an object it does not control standing where it would write one.
// It wraps nothing, so its text holds only the operator's sentence and the
// names it chose to quote.
type ownedFailure struct{ message string }

func (e *ownedFailure) Error() string { return e.message }

// ownedf formats an ownedFailure. Its arguments must be names and values the
// operator holds, never another error's text.
func ownedf(format string, args ...any) error {
	return &ownedFailure{message: fmt.Sprintf(format, args...)}
}

// configurationInvalidNote is the ConfigurationInvalid Event's note for the
// KubeNeuron object named name.
func configurationInvalidNote(name string) string {
	return fmt.Sprintf("The installation's configuration is not valid. Runtime resources are not updated until the configuration is valid. The ConfigurationValid condition of the KubeNeuron object %s says what is wrong: kubectl describe kubeneuron %s", name, name)
}

// reconcileFailureText names the failed step and, when the operator wrote
// the failure itself, includes its sentence. Any other cause stays in the
// operator log. Ready gets the whole text even when the Event cannot.
func reconcileFailureText(err error) string {
	var detail string
	var owned *ownedFailure
	var rotation *CARotationRequiredError
	switch {
	case errors.As(err, &owned):
		detail = owned.message
	case errors.As(err, &rotation):
		detail = rotation.Error()
	}
	var step *failedStep
	switch {
	case errors.As(err, &step) && detail != "":
		return step.step + ": " + detail
	case errors.As(err, &step):
		return step.step + " failed; the operator log has the cause"
	case detail != "":
		return detail
	default:
		return "reconciliation failed; the operator log has the cause"
	}
}
