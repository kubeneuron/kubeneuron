// SPDX-License-Identifier: Apache-2.0

package types

// ProviderHoldLine is one kind of hold incidents wait in because their cloud
// provider does not let KubeNeuron take the node out of service: the line
// kubeneuronctl status and the panel show, with how many incidents wait,
// why, and what to do, and the incidents and reason codes it counts.
type ProviderHoldLine struct {
	Codes     []string `json:"codes,omitempty"`
	Incidents []string `json:"incidents"`
	Line      string   `json:"line"`
}
