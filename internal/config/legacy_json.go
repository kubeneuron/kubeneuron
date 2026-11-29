// SPDX-License-Identifier: Apache-2.0

package config

import "github.com/kubeneuron/kubeneuron/internal/legacykeys"

// The runtime profile and the policy types had no JSON keys until their
// JSON keys became their YAML names, so encoding/json wrote their Go field
// names, and candidates stored then hold those. Each type reads both: an old
// key is read as its current one, and an object with both is read by the
// current key.

var (
	profileKeys      = legacykeys.GoFieldNames[AcceleratorRuntimeProfile]()
	actionPolicyKeys = legacykeys.GoFieldNames[AcceleratorActionPolicy]()
	policyKeys       = legacykeys.GoFieldNames[Policy]()
	matchKeys        = legacykeys.GoFieldNames[Match]()
	replacementKeys  = legacykeys.GoFieldNames[Replacement]()
	recycleKeys      = legacykeys.GoFieldNames[Recycle]()
	interruptionKeys = legacykeys.GoFieldNames[Interruption]()
)

// UnmarshalJSON reads a profile in its JSON keys or its Go field names.
func (p *AcceleratorRuntimeProfile) UnmarshalJSON(data []byte) error {
	type current AcceleratorRuntimeProfile
	return legacykeys.Decode(data, (*current)(p), profileKeys)
}

// UnmarshalJSON reads an action policy in its JSON keys or its Go field
// names.
func (a *AcceleratorActionPolicy) UnmarshalJSON(data []byte) error {
	type current AcceleratorActionPolicy
	return legacykeys.Decode(data, (*current)(a), actionPolicyKeys)
}

// UnmarshalJSON reads a policy in its JSON keys or its Go field names.
func (p *Policy) UnmarshalJSON(data []byte) error {
	type current Policy
	return legacykeys.Decode(data, (*current)(p), policyKeys)
}

// UnmarshalJSON reads a match in its JSON keys or its Go field names.
func (m *Match) UnmarshalJSON(data []byte) error {
	type current Match
	return legacykeys.Decode(data, (*current)(m), matchKeys)
}

// UnmarshalJSON reads a replacement in its JSON keys or its Go field names.
func (r *Replacement) UnmarshalJSON(data []byte) error {
	type current Replacement
	return legacykeys.Decode(data, (*current)(r), replacementKeys)
}

// UnmarshalJSON reads a recycle in its JSON keys or its Go field names.
func (r *Recycle) UnmarshalJSON(data []byte) error {
	type current Recycle
	return legacykeys.Decode(data, (*current)(r), recycleKeys)
}

// UnmarshalJSON reads an interruption in its JSON keys or its Go field
// names.
func (i *Interruption) UnmarshalJSON(data []byte) error {
	type current Interruption
	return legacykeys.Decode(data, (*current)(i), interruptionKeys)
}
