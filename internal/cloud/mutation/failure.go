// SPDX-License-Identifier: Apache-2.0

// Package mutation records the safe outcome of a failed cloud action.
package mutation

// Failure describes the outcome of a cloud action in the adapter's own
// words. Reason may name the machine or pool but must exclude SDK diagnostics.
type Failure struct {
	Reason string
	Cause  error
}

func (e *Failure) Error() string { return e.Reason }
func (e *Failure) Unwrap() error { return e.Cause }
