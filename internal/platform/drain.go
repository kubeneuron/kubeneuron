// SPDX-License-Identifier: Apache-2.0

package platform

import "fmt"

// DrainStopped is a drain that its time limit or a cancellation ended. Result
// and Detail are KubeNeuron's own words for what it was waiting for: Detail
// names the pods and is for the readers of diagnostics only, Result has their
// number.
type DrainStopped struct {
	Result, Detail string
	Cause          error // of the context
}

// Error is for the log.
func (e *DrainStopped) Error() string { return fmt.Sprintf("drain stopped: %s: %v", e.Detail, e.Cause) }

func (e *DrainStopped) Unwrap() error { return e.Cause }

// EvictionFailed is a drain that ended because the API refused the eviction of
// a pod for a reason that waiting does not change.
type EvictionFailed struct {
	Pod   string // namespace/name
	Cause error  // the API's error, with its text
}

// Error is for the log: it has the text of the API.
func (e *EvictionFailed) Error() string { return fmt.Sprintf("evicting %s: %v", e.Pod, e.Cause) }

func (e *EvictionFailed) Unwrap() error { return e.Cause }
