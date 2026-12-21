// SPDX-License-Identifier: Apache-2.0

// Package mutation records the safe outcome of a failed cloud action.
package mutation

// Failure describes the outcome of a cloud action in the adapter's own
// words. Reason may name the machine or pool but must exclude SDK diagnostics.
type Failure struct {
	Reason string
	Cause  error
	// DeadlineReported means Reason already describes how the step timed out.
	DeadlineReported bool
}

func (e *Failure) Error() string { return e.Reason }
func (e *Failure) Unwrap() error { return e.Cause }

// KubeNeuronText marks Reason as KubeNeuron's own text (owntext.Own); the
// provider's error is Cause.
func (e *Failure) KubeNeuronText() {}
